package server

// findings 导出 ZIP（md-zip）：每条 finding 一份 .md + 每个绑定的证据目录
// evidence/<finding_id>/<binding_id>/{manifest.json,request.http,request.bin,
// response.http,response.bin,replay.http}。
//
// RC-4：.md 含步骤号与 .http 相对路径；TF-6：为每个绑定从已落 request.http
// 确定性脱敏出纯文本 replay.http 模板（仅授权环境人工重放）。
// 纪律：handler 内零 os/exec、零 HTTP client、零新增出网路径；与 WebFuzz 重放
// 工作台完全解耦。每个成员逐字节现算 SHA-256 写入 manifest.json，落盘后
// CRC + SHA-256 全量重读校验。

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	"github.com/Autumn-27/artex/report"
)

const evidenceReplayDeclaration = "# 仅授权环境人工重放：本模板由已绑定流量的 request.http 确定性脱敏生成，平台不会自动执行任何请求。\n" +
	"# 占位符 {{VAR}}：Host / Cookie / Authorization / X-CSRF-Token 已替换为命名占位，请在取得明确书面授权的测试环境中由人工填入。\n" +
	"# 禁止对未授权资产使用；重放前请再次核对目标范围与授权窗口。\n\n"

// evidenceReplaySensitiveHeaders 需要脱敏的请求头（小写 → 占位符规范名）。
var evidenceReplaySensitiveHeaders = map[string]string{
	"host":          "Host",
	"cookie":        "Cookie",
	"authorization": "Authorization",
	"x-csrf-token":  "X-CSRF-Token",
}

// findingEvidenceManifest 保留 db.FindingTrafficBinding 的全部既有 JSON 字段，
// 另附逐成员 SHA-256（键为证据目录内相对文件名，manifest.json 不自列）。
type findingEvidenceManifest struct {
	db.FindingTrafficBinding
	SHA256 map[string]string `json:"sha256,omitempty"`
}

type findingZipMember struct {
	name string
	data []byte
}

func writeFindingsEvidenceZip(out io.Writer, findings []*db.DBFinding, stage string, now time.Time) error {
	zw := zip.NewWriter(out)
	if err := writeFindingsZipEntries(zw, findings, stage, now); err != nil {
		zw.Close()
		return err
	}
	return zw.Close()
}

func writeFindingsZipEntries(zw *zip.Writer, findings []*db.DBFinding, stage string, now time.Time) error {
	store := evidence.New(nil, nil, stage) // private export copy; not subject to GC
	used := map[string]int{}
	for _, f := range findings {
		base := report.FindingFilename(f)
		name := base
		if n := used[base]; n > 0 {
			name = fmt.Sprintf("%s-%d.md", strings.TrimSuffix(base, ".md"), n+1)
		}
		used[base]++
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		if _, err = io.WriteString(w, report.SingleFindingMarkdown(f, now)); err != nil {
			return err
		}
		for _, b := range f.TrafficBindings {
			prefix := fmt.Sprintf("evidence/%d/%d/", f.ID, b.ID)
			var members []findingZipMember
			var requestRaw []byte
			for _, side := range []string{"request", "response"} {
				body, _, err := store.OpenBody(b.Snapshot, side)
				if err != nil {
					return err
				}
				bodyBytes, readErr := io.ReadAll(body)
				closeErr := body.Close()
				if err := errors.Join(readErr, closeErr); err != nil {
					return err
				}
				head := b.Snapshot.ReqHead
				if side == "response" {
					head = b.Snapshot.RespHead
				}
				var httpBytes bytes.Buffer
				httpBytes.WriteString(strings.TrimRight(head, "\r\n") + "\n\n")
				httpBytes.Write(bodyBytes)
				raw := httpBytes.Bytes()
				members = append(members,
					findingZipMember{name: prefix + side + ".http", data: raw},
					findingZipMember{name: prefix + side + ".bin", data: bodyBytes},
				)
				if side == "request" {
					requestRaw = raw
				}
			}
			// TF-6：replay.http 从本绑定刚生成的 request.http 字节脱敏而来，单一真值源。
			members = append(members, findingZipMember{
				name: prefix + "replay.http",
				data: buildEvidenceReplayTemplate(requestRaw),
			})
			hashes := make(map[string]string, len(members))
			for _, m := range members {
				hashes[strings.TrimPrefix(m.name, prefix)] = sha256Hex(m.data)
			}
			manifest := findingEvidenceManifest{FindingTrafficBinding: b, SHA256: hashes}
			w, err := zw.Create(prefix + "manifest.json")
			if err != nil {
				return err
			}
			if err = json.NewEncoder(w).Encode(manifest); err != nil {
				return err
			}
			for _, m := range members {
				w, err := zw.Create(m.name)
				if err != nil {
					return err
				}
				if _, err = w.Write(m.data); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// buildEvidenceReplayTemplate 从已落 request.http 原文生成纯文本人工重放模板：
// 头部加「仅授权环境人工重放」声明，Host/Cookie/Authorization/X-CSRF-Token
// 请求头（以及绝对形态请求行中的主机）替换为 {{VAR}} 命名占位，请求体逐字保留。
// 纯函数：零 IO、零 HTTP client、零命令执行。
func buildEvidenceReplayTemplate(raw []byte) []byte {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > 0 {
		lines[0] = redactReplayRequestTarget(lines[0])
	}
	inHead := true
	for i := 1; i < len(lines); i++ {
		if !inHead {
			break
		}
		if strings.TrimSpace(lines[i]) == "" {
			inHead = false
			continue
		}
		name, _, ok := strings.Cut(lines[i], ":")
		if !ok {
			continue
		}
		if canon, sensitive := evidenceReplaySensitiveHeaders[strings.ToLower(strings.TrimSpace(name))]; sensitive {
			lines[i] = canon + ": {{" + canon + "}}"
		}
	}
	return []byte(evidenceReplayDeclaration + strings.Join(lines, "\n") + "\n")
}

// redactReplayRequestTarget 仅处理绝对形态请求行（METHOD scheme://host/path HTTP/x.y），
// 把 authority（含 userinfo）替换为 {{Host}}，相对形态请求行原样保留。
func redactReplayRequestTarget(requestLine string) string {
	fields := strings.Fields(requestLine)
	if len(fields) < 2 {
		return requestLine
	}
	schemeEnd := strings.Index(fields[1], "://")
	if schemeEnd < 0 {
		return requestLine
	}
	start := schemeEnd + 3
	rest := fields[1][start:]
	end := strings.IndexAny(rest, "/?")
	if end < 0 {
		end = len(rest)
	}
	fields[1] = fields[1][:start] + "{{Host}}" + rest[end:]
	return strings.Join(fields, " ")
}

func buildFindingsEvidenceZip(path string, findings []*db.DBFinding, stage string, now time.Time) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writeErr := writeFindingsEvidenceZip(f, findings, stage, now)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	// Re-read every compressed entry to validate the finished ZIP, including CRCs
	// and manifest SHA-256 digests, before the caller starts an HTTP download response.
	archive, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer archive.Close()
	manifests := map[string]map[string]string{}
	for _, entry := range archive.File {
		r, err := entry.Open()
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(r)
		if err := errors.Join(readErr, r.Close()); err != nil {
			return err
		}
		if strings.HasSuffix(entry.Name, "/manifest.json") {
			var m findingEvidenceManifest
			if err := json.Unmarshal(data, &m); err != nil {
				return fmt.Errorf("解析 %s 失败: %w", entry.Name, err)
			}
			manifests[strings.TrimSuffix(entry.Name, "manifest.json")] = m.SHA256
			continue
		}
		slash := strings.LastIndex(entry.Name, "/")
		if slash < 0 {
			continue
		}
		prefix := entry.Name[:slash+1]
		if want, ok := manifests[prefix][strings.TrimPrefix(entry.Name, prefix)]; ok {
			if got := sha256Hex(data); got != want {
				return fmt.Errorf("ZIP 成员 SHA-256 校验失败: %s", entry.Name)
			}
		}
	}
	return nil
}
