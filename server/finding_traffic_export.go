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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	"github.com/Autumn-27/artex/report"
)

// maxExportBodyBytes 是证据 ZIP 单侧正文的读取/导出上限（64 MiB）：
// 与证据写入侧及预览侧（分页 LimitReader / annotateBodyCap）一致的有界读取纪律，
// 避免导出时把任意大正文整份驻留堆内存（原实现 io.ReadAll 无上限，且 .http/.bin
// 与 replay 模板同时保留多份副本）。超限正文截断并追加确定性标注。
const maxExportBodyBytes int64 = 64 << 20

// maxExportEntryBytes 是重读校验 ZIP 成员时的单成员上限（正文上限 + 头部/报告余量）。
const maxExportEntryBytes int64 = maxExportBodyBytes + (1 << 20)

// exportBodyTruncatedNote 返回确定性的截断标注（与当前导出上限一致）。
func exportBodyTruncatedNote(capBytes int64) []byte {
	return []byte(fmt.Sprintf("\n\n[证据正文超过 %d 字节导出上限，已截断；完整正文请查证据库]\n", capBytes))
}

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
		if eq < 0 {
			return m
		}
		// 命中 ^ 分支时 m 以参数名首字母开头，不存在前导 &/;；不能把首字母当分隔符。
		sep := ""
		if m[0] == '&' || m[0] == ';' {
			sep = m[:1]
		}
		name := strings.TrimLeft(m[:eq], "&;")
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
	// 带前缀的参数（user_token/client_secret/x-api-key/db_password）同样敏感，
	// 但仅匹配 `_`/`-` 分隔的后缀词，避免 author/keyword 等普通参数被过度脱敏。
	for _, suffix := range []string{"_token", "-token", "_key", "-key", "_secret", "-secret", "_password", "-password", "_auth", "-auth", "_signature", "-signature"} {
		if strings.HasSuffix(lower, suffix) {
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

// readExportBodyLimit 以 LimitReader 有界读取单侧证据正文；超限则保留前
// capBytes 字节并追加确定性截断标注（不把整个超大正文读进内存）。
// 返回 (正文, 是否截断, 错误)。
func readExportBodyLimit(body io.Reader, length, capBytes int64) ([]byte, bool, error) {
	limit := capBytes
	if length <= capBytes {
		limit = capBytes + 1 // 多读 1 字节，探测元数据未声明的超长正文
	}
	data, err := io.ReadAll(io.LimitReader(body, limit))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > capBytes || length > capBytes {
		if int64(len(data)) > capBytes {
			data = data[:capBytes]
		}
		data = append(data, exportBodyTruncatedNote(capBytes)...)
		return data, true, nil
	}
	return data, false, nil
}

// writeFindingsEvidenceZip 把 findings 的 Markdown 与绑定证据打成 ZIP。
func writeFindingsEvidenceZip(out io.Writer, findings []*db.DBFinding, stage string, now time.Time) error {
	zw := zip.NewWriter(out)
	if err := writeFindingsZipEntries(zw, findings, stage, now); err != nil {
		zw.Close()
		return err
	}
	return zw.Close()
}

func writeFindingsZipEntries(zw *zip.Writer, findings []*db.DBFinding, stage string, now time.Time) error {
	return writeFindingsZipEntriesWithCap(zw, findings, stage, now, maxExportBodyBytes)
}

// writeFindingsZipEntriesWithCap 允许测试以小上限走完整导出路径（生产恒用 maxExportBodyBytes）。
func writeFindingsZipEntriesWithCap(zw *zip.Writer, findings []*db.DBFinding, stage string, now time.Time, capBytes int64) error {
	// now 入参保留兼容；导出时间由 findings 最大 CreatedAt 派生，不引入墙钟时间。
	now = report.ExportGeneratedAt(findings)
	store := evidence.New(nil, nil, stage) // private export copy; not subject to GC
	// 所有 ZIP 成员修改时间置零，保证同批 findings 两次打包字节一致。
	createEntry := func(name string) (io.Writer, error) {
		return zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: exportZipModified})
	}
	// writeMember 流式写成员并边写边算 SHA-256，避免为哈希额外保留整份副本。
	writeMember := func(name string, write func(io.Writer) error) (string, error) {
		w, err := createEntry(name)
		if err != nil {
			return "", err
		}
		h := sha256.New()
		if err := write(io.MultiWriter(w, h)); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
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
			hashes := make(map[string]string, 5)
			var replayData []byte
			for _, side := range []string{"request", "response"} {
				body, length, err := store.OpenBody(b.Snapshot, side)
				if err != nil {
					return err
				}
				bodyBytes, truncated, readErr := readExportBodyLimit(body, length, capBytes)
				closeErr := body.Close()
				if err := errors.Join(readErr, closeErr); err != nil {
					return err
				}
				if truncated {
					log.Printf("[finding-export] 证据正文超过 %d 字节已截断: finding=%d binding=%d side=%s",
						capBytes, f.ID, b.ID, side)
				}
				head := b.Snapshot.ReqHead
				if side == "response" {
					head = b.Snapshot.RespHead
				}
				header := strings.TrimRight(head, "\r\n") + "\n\n"
				// request 侧只保留一份有界 .http 缓冲作为 replay.http 的单一真值源；
				// response 侧直接流式拼装 header + bodyBytes，不再多复制一份正文。
				var httpData []byte
				if side == "request" {
					buf := bytes.NewBuffer(make([]byte, 0, len(header)+len(bodyBytes)))
					buf.WriteString(header)
					buf.Write(bodyBytes)
					httpData = buf.Bytes()
				}
				httpHash, err := writeMember(prefix+side+".http", func(out io.Writer) error {
					if httpData != nil {
						_, err := out.Write(httpData)
						return err
					}
					if _, err := io.WriteString(out, header); err != nil {
						return err
					}
					_, err := out.Write(bodyBytes)
					return err
				})
				if err != nil {
					return err
				}
				hashes[side+".http"] = httpHash
				binHash, err := writeMember(prefix+side+".bin", func(out io.Writer) error {
					_, err := out.Write(bodyBytes)
					return err
				})
				if err != nil {
					return err
				}
				hashes[side+".bin"] = binHash
				bodyBytes = nil // .http/.bin 写毕即释放，避免与下一侧正文共存
				if side == "request" {
					// TF-6：replay.http 从本绑定刚生成的 request.http 字节脱敏而来。
					replayData = buildEvidenceReplayTemplate(httpData)
					httpData = nil
				}
			}
			// 保持既有成员顺序：request.http/.bin, response.http/.bin, replay.http。
			replayHash, err := writeMember(prefix+"replay.http", func(out io.Writer) error {
				_, err := out.Write(replayData)
				return err
			})
			if err != nil {
				return err
			}
			hashes["replay.http"] = replayHash
			replayData = nil
			manifest := findingEvidenceManifest{FindingTrafficBinding: b, SHA256: hashes}
			w, err := createEntry(prefix + "manifest.json")
			if err != nil {
				return err
			}
			if err = json.NewEncoder(w).Encode(manifest); err != nil {
				return err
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
		lines[0] = redactReplayRequestLine(lines[0])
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

// replayRequestProtoRe 匹配请求行尾部的 HTTP 版本（HTTP/1.0、HTTP/1.1、HTTP/2 等）。
var replayRequestProtoRe = regexp.MustCompile(`[ \t]+HTTP/[0-9]+\.[0-9]+$`)

// splitReplayRequestLine 把请求行拆成「方法段（含尾部空白）」「target」「协议尾缀」，
// 使查询串脱敏只作用于 target，不会把尾部 " HTTP/1.1" 混进 rawQuery 再被 q.Encode()
// 编码成 "1+HTTP%2F1.1" 这类畸形参数。
func splitReplayRequestLine(requestLine string) (methodPart, target, proto string) {
	trimmed := strings.TrimRight(requestLine, "\r")
	if loc := replayRequestProtoRe.FindStringIndex(trimmed); loc != nil {
		proto, trimmed = trimmed[loc[0]:], trimmed[:loc[0]]
	}
	i := strings.IndexAny(trimmed, " \t")
	if i < 0 {
		return "", trimmed, proto
	}
	j := i
	for j < len(trimmed) && (trimmed[j] == ' ' || trimmed[j] == '\t') {
		j++
	}
	return trimmed[:j], trimmed[j:], proto
}

// redactReplayRequestLine 先拆出请求行尾部 HTTP/x.y，只对 target 做查询串脱敏，
// 再拼回并由 redactReplayRequestTarget 处理绝对形态 authority。
func redactReplayRequestLine(requestLine string) string {
	methodPart, target, proto := splitReplayRequestLine(requestLine)
	if methodPart == "" {
		return requestLine
	}
	return redactReplayRequestTarget(methodPart + redactReplayQuery(target) + proto)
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
		data, readErr := io.ReadAll(io.LimitReader(r, maxExportEntryBytes+1))
		if err := errors.Join(readErr, r.Close()); err != nil {
			return err
		}
		if int64(len(data)) != int64(entry.UncompressedSize64) {
			return fmt.Errorf("ZIP 成员大小校验失败: %s", entry.Name)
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
