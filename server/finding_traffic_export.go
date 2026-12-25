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
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	"github.com/Autumn-27/artex/report"
)

// exportZipModified 是导出 ZIP 成员的固定合法 DOS 时间戳（1980-01-01 00:00 UTC）：
// 与 zip.Writer.Create 默认行为一致且逐字节确定；不可用 time.Time{}（会编码出
// 非法 DOS 0x0000/0x0000 = 1980-00-00，导致 Python zipfile 解析抛 ValueError）。
var exportZipModified = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

const evidenceReplayDeclaration = "# 仅授权环境人工重放：本模板由已绑定流量的 request.http 确定性脱敏生成，平台不会自动执行任何请求。\n" +
	"# 占位符 {{VAR}}：敏感请求头（含认证/Cookie/Token/Key/Secret 类）、敏感查询参数与凭据形状已脱敏；" +
	"原始取证报文仍见同目录 request.http（未脱敏，仅供离线核对）。\n" +
	"# 请在取得明确书面授权的测试环境中由人工填入占位值；禁止对未授权资产使用，重放前再次核对授权范围与窗口。\n\n"

var evidenceReplayHeaderCanon = map[string]string{
	"host":          "Host",
	"cookie":        "Cookie",
	"authorization": "Authorization",
	"x-csrf-token":  "X-CSRF-Token",
}

// marker 收敛为敏感词族；key 仅在分隔符后作为尾缀命中（如 Sec-WebSocket-Key），
// 不再把 Monkey / Key-Id 这类普通含 key 头误判为敏感头。
var (
	replaySensitiveHeaderRe     = regexp.MustCompile(`(?i)(?:^|[-_])(?:[a-z0-9]*(?:api[-_]?key|secret|auth|token|cookie|xsrf|session|signature|host)[a-z0-9]*)(?:$|[-_])`)
	replaySensitiveHeaderKeyEnd = regexp.MustCompile(`(?i)(?:^|[-_])key$`)
)

// replaySensitiveHeader 以确定性形状判定请求头是否需脱敏，返回占位符规范名。
func replaySensitiveHeader(name string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if canon, ok := evidenceReplayHeaderCanon[lower]; ok {
		return canon, true
	}
	if !replaySensitiveHeaderRe.MatchString(lower) && !replaySensitiveHeaderKeyEnd.MatchString(lower) {
		return "", false
	}
	canonical := strings.TrimSpace(name)
	if canonical == "" {
		return "", false
	}
	return canonical, true
}

var evidenceReplayQueryParams = []string{
	"access_token", "refresh_token", "api_key", "apikey", "sessionid", "session_id",
	"token", "key", "sig", "signature", "session", "password", "passwd", "secret", "auth",
}

// 解析失败兜底：不 fail-open 返回原 target，改按确定性字面正则替换敏感参数值。
var replayQuerySecretParamRe = regexp.MustCompile(`(?i)(^|[&;])(access[_-]?token|refresh[_-]?token|api[_-]?key|apikey|session[_-]?id|token|key|sig|signature|session|password|passwd|secret|auth)=[^&#;]*`)

func redactReplayQueryLiteral(rawQuery string) string {
	return replayQuerySecretParamRe.ReplaceAllStringFunc(rawQuery, func(m string) string {
		eq := strings.IndexByte(m, '=')
		sep, name := m[:1], strings.TrimLeft(m[:eq], "&;")
		return sep + name + "={{" + name + "}}"
	})
}

func isReplaySensitiveQueryParam(k string) bool {
	lower := strings.ToLower(k)
	for _, sensitive := range evidenceReplayQueryParams {
		if lower == sensitive {
			return true
		}
	}
	return false
}

// redactReplayQuery 对请求行查询串中的敏感参数值做确定性占位。
func redactReplayQuery(target string) string {
	idx := strings.IndexByte(target, '?')
	if idx < 0 {
		// 矩阵参数（/api;token=SECRET）同样可能带凭据，且不含 '?'。
		if strings.Contains(target, ";") {
			return redactReplayQueryLiteral(target)
		}
		return target
	}
	base, rawQuery := target[:idx], target[idx+1:]
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return base + "?" + redactReplayQueryLiteral(rawQuery)
	}
	changed := false
	for k, vals := range q {
		if !isReplaySensitiveQueryParam(k) {
			continue
		}
		for i := range vals {
			if vals[i] != "" {
				vals[i] = "{{" + k + "}}"
				changed = true
			}
		}
		q[k] = vals
	}
	if !changed {
		return target
	}
	encoded := q.Encode()
	// url.Values.Encode 会把花括号百分号编码，还原 {{VAR}} 声明形态。
	for k := range q {
		encoded = strings.ReplaceAll(encoded, url.QueryEscape("{{"+k+"}}"), "{{"+k+"}}")
	}
	return base + "?" + encoded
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
	// now 入参保留兼容；导出时间由 findings 最大 CreatedAt 派生，不引入墙钟时间。
	now = report.ExportGeneratedAt(findings)
	store := evidence.New(nil, nil, stage) // private export copy; not subject to GC
	// 所有 ZIP 成员修改时间置零，保证同批 findings 两次打包字节一致。
	createEntry := func(name string) (io.Writer, error) {
		return zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: exportZipModified})
	}
	used := map[string]int{}
	for _, f := range findings {
		base := report.FindingFilename(f)
		name := base
		if n := used[base]; n > 0 {
			name = fmt.Sprintf("%s-%d.md", strings.TrimSuffix(base, ".md"), n+1)
		}
		used[base]++
		w, err := createEntry(name)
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
			w, err := createEntry(prefix + "manifest.json")
			if err != nil {
				return err
			}
			if err = json.NewEncoder(w).Encode(manifest); err != nil {
				return err
			}
			for _, m := range members {
				w, err := createEntry(m.name)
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
// 头部声明 + 敏感请求头（含 obs-fold 续行）/绝对请求行 authority/敏感查询参数/请求体凭据形状
// 确定性占位脱敏；其余请求体逐字保留。纯函数：零 IO、零 HTTP client、零命令执行。
func buildEvidenceReplayTemplate(raw []byte) []byte {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > 0 {
		lines[0] = redactReplayQuery(redactReplayRequestTarget(lines[0]))
	}
	bodyStart := len(lines)
	prevSensitive := false
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			bodyStart = i
			break
		}
		if lines[i][0] == ' ' || lines[i][0] == '\t' {
			// obs-fold 续行继承上一头的敏感判定；非敏感头续行仍过凭据形状脱敏。
			if prevSensitive {
				lines[i] = "\t[已脱敏凭据]"
			} else {
				lines[i] = redactReplayBodyCredential(lines[i])
			}
			continue
		}
		name, _, ok := strings.Cut(lines[i], ":")
		if !ok {
			prevSensitive = false
			lines[i] = redactReplayBodyCredential(lines[i])
			continue
		}
		if canon, sensitive := replaySensitiveHeader(name); sensitive {
			lines[i] = canon + ": {{" + canon + "}}"
			prevSensitive = true
		} else {
			prevSensitive = false
			lines[i] = redactReplayBodyCredential(lines[i])
		}
	}
	// 整个请求体一次性过凭据形状脱敏：跨行 PEM 私钥块与 multipart 字段名+独占值行
	// 依赖多行上下文，逐行脱敏会让后续 base64/机密值行残留明文。
	if bodyStart < len(lines) {
		body := strings.Join(lines[bodyStart:], "\n")
		lines = append(lines[:bodyStart], strings.Split(redactReplayBodyCredential(body), "\n")...)
	}
	return []byte(evidenceReplayDeclaration + strings.Join(lines, "\n") + "\n")
}

// redactReplayBodyCredential 仅对请求体做确定性凭据形状脱敏（不改写非凭据正文）。
func redactReplayBodyCredential(body string) string {
	safe, _ := credentialRedact(body)
	return safe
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
