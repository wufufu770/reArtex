package server

// REPRO-REPORT-1 / RC-4 + REPRO-EXPORT-REPLAY-1 / TF-6 纯函数单测（零 DB）：
// 覆盖 docx 复现步骤直通、按 step_index 插图与空图注派生、replay.http 占位脱敏、
// ZIP 目录结构/manifest SHA-256/CRC 重读，以及导出处理器零 os/exec、零 HTTP client。

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

const reproDocxFixture = `{
	"entry_point": "POST /api/order/42",
	"prerequisites": ["已登录普通用户 A"],
	"steps": [
		{
			"request": "GET /api/order/42 HTTP/1.1\r\nHost: target.local\r\nCookie: session=SECRET-A\r\n\r\n",
			"response": "HTTP/1.1 200 OK\r\n\r\n{\"owner\":\"B\"}",
			"expected": "返回订单 42",
			"proves": "A 可读 B 的订单"
		},
		{
			"request": "PUT /api/order/42 HTTP/1.1\r\nHost: target.local\r\nAuthorization: Bearer SECRET-B\r\n\r\n{\"owner\":\"A\"}",
			"response": "HTTP/1.1 200 OK\r\n\r\n{\"updated\":true}",
			"expected": "修改成功",
			"proves": "A 可改写 B 的订单"
		}
	]
}`

func reproDocxFinding(manualReport string) *db.DBFinding {
	return &db.DBFinding{
		ID: 7, VulnClass: "idor", Name: "订单越权", Severity: "high", Status: "confirmed",
		Summary: "A 号会话可读写 B 号订单", Report: manualReport,
		Reproduction:    json.RawMessage(reproDocxFixture),
		EvidenceVersion: 3, ReportEvidenceVersion: 2,
		TrafficBindings: []db.FindingTrafficBinding{
			{ID: 11, StepIndex: 1, Role: "proof", SnapshotID: "snap-1"},
			{ID: 12, StepIndex: 2, Role: "verification", SnapshotID: "snap-2"},
		},
	}
}

func TestDocxReproductionStepsAndManualReport(t *testing.T) {
	// report 为空但 reproduction 非空：docx 仍含完整步骤与逐字报文。
	f := reproDocxFinding("")
	b := newDocxBuilder()
	writeDocxReproduction(b, f, f.TrafficBindings, nil, nil, 1)
	body, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	doc := openDocx(t, body)["word/document.xml"]
	for _, want := range []string{
		">复现过程<", ">步骤 1<", ">步骤 2<",
		">入口点<", "POST /api/order/42", "已登录普通用户 A",
		"预期", "返回订单 42", "证明", "A 可读 B 的订单", "A 可改写 B 的订单",
		"GET /api/order/42 HTTP/1.1", "Cookie: session=SECRET-A", `{&quot;owner&quot;:&quot;B&quot;}`,
		"PUT /api/order/42 HTTP/1.1", "Authorization: Bearer SECRET-B", `{&quot;owner&quot;:&quot;A&quot;}`,
		"evidence/7/11/request.http", "evidence/7/12/replay.http",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("复现直通 docx 缺少 %q", want)
		}
	}
	if strings.Contains(doc, ">详细报告<") {
		t.Fatal("手工报告为空时不应凭空产出详细报告节")
	}

	// 已有手工 report：reproduction 段与详细报告段并列，手工原文不丢。
	manual := "## 手工结论\n\n参数化查询可修复；证据 #11 已人工核对。"
	f = reproDocxFinding(manual)
	b = newDocxBuilder()
	b.heading(1, "详细报告", "")
	b.md(f.Report)
	writeDocxReproduction(b, f, f.TrafficBindings, nil, nil, 3)
	body, err = b.build()
	if err != nil {
		t.Fatal(err)
	}
	doc = openDocx(t, body)["word/document.xml"]
	if !strings.Contains(doc, "参数化查询可修复；证据 #11 已人工核对。") || !strings.Contains(doc, ">复现过程<") || !strings.Contains(doc, "A 可改写 B 的订单") {
		t.Fatal("手工 report 与 reproduction 应并列保留")
	}
	if !strings.Contains(doc, `<w:pStyle w:val="Heading3"/>`) {
		t.Fatal("合并章的复现过程应使用三级标题")
	}
}

func TestDocxImagesOrderedByStepAndDerivedCaption(t *testing.T) {
	f := reproDocxFinding("")
	stepBySnapshot := docxStepBySnapshot(f.TrafficBindings)
	images := []db.RenderImage{
		{ID: 100, Kind: db.RenderImageAnnotation, SnapshotID: "snap-2", Summary: "人工步骤二图"},
		{ID: 101, Kind: db.RenderImageAnnotation, SnapshotID: "snap-1", Summary: ""}, // 空图注 → deriveStepCaption
		{ID: 102, Kind: db.RenderImageAnnotation, SnapshotID: "", Summary: "未映射图"},
		{ID: 103, Kind: db.RenderImageAttachmentPage, SnapshotID: "", Summary: "步骤1：附件首行\n细节"},
	}
	if got := docxImageStep(images[0], stepBySnapshot); got != 2 {
		t.Fatalf("快照步骤映射错误: %d", got)
	}
	if got := docxImageStep(images[3], stepBySnapshot); got != 1 {
		t.Fatalf("图注前缀步骤映射错误: %d", got)
	}
	if caption := docxImageCaption(f.Reproduction, images[1], stepBySnapshot, "兜底"); caption != "步骤1：A 可读 B 的订单 · 快照 snap-1" {
		t.Fatalf("空图注未复用 deriveStepCaption: %q", caption)
	}
	ordered := sortDocxImagesByStep(images, stepBySnapshot)
	if ordered[0].ID != 101 || ordered[1].ID != 103 || ordered[2].ID != 100 || ordered[3].ID != 102 {
		t.Fatalf("按 step_index 稳定排序不符: %+v", ordered)
	}
	png := png1x1(t)
	b := newDocxBuilder()
	used := writeDocxReproduction(b, f, f.TrafficBindings, images,
		func(db.RenderImage) ([]byte, error) { return png, nil }, 1)
	if len(used) != 3 || !used[101] || !used[103] || !used[100] || used[102] {
		t.Fatalf("按步插图集合不符: %v", used)
	}
	body, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	doc := openDocx(t, body)["word/document.xml"]
	i1, i2 := strings.Index(doc, "步骤1：A 可读 B 的订单 · 快照 snap-1"), strings.Index(doc, "人工步骤二图 · 快照 snap-2")
	if i1 < 0 || i2 < 0 || i1 > i2 {
		t.Fatalf("标注图/附件图应按 step_index 顺序插入: %d %d", i1, i2)
	}
	if !strings.Contains(doc, "步骤1：附件首行") {
		t.Fatal("附件页图按步骤号插入后人工图注丢失")
	}
	// 空图注的附件页图复用 deriveStepCaption。
	blank := db.RenderImage{ID: 104, Kind: db.RenderImageAttachmentPage, SnapshotID: "snap-1", Summary: ""}
	if caption := docxImageCaption(f.Reproduction, blank, stepBySnapshot, "兜底"); caption != "步骤1：A 可读 B 的订单 · 快照 snap-1" {
		t.Fatalf("附件空图注未复用 deriveStepCaption: %q", caption)
	}
}

func TestEvidenceReplayTemplateRedaction(t *testing.T) {
	raw := "POST http://target.local:8080/api/order/42?a=1 HTTP/1.1\r\n" +
		"Host: target.local:8080\r\n" +
		"Cookie: session=SECRET-A; csrf=SECRET-C\r\n" +
		"Authorization: Bearer SECRET-B\r\n" +
		"X-CSRF-Token: SECRET-D\r\n" +
		"Content-Type: application/json\r\n\r\n" +
		"{\"note\":\"plain body line\",\"password\":\"SecretLineOne\"}\n" +
		`{"owner":"B","csrf":"SecretLineTwo"}`
	replay := string(buildEvidenceReplayTemplate([]byte(raw)))
	for _, want := range []string{
		"仅授权环境人工重放", "{{VAR}}",
		"{{Host}}", "{{Cookie}}", "{{Authorization}}", "{{X-CSRF-Token}}",
		"POST http://{{Host}}/api/order/42?a=1 HTTP/1.1",
		"Host: {{Host}}", "Cookie: {{Cookie}}", "Authorization: {{Authorization}}", "X-CSRF-Token: {{X-CSRF-Token}}",
		"Content-Type: application/json", `{"note":"plain body line"`, `{"owner":"B"`,
	} {
		if !strings.Contains(replay, want) {
			t.Fatalf("replay.http 模板缺少 %q:\n%s", want, replay)
		}
	}
	headSection, bodySection, ok := strings.Cut(replay, "\n\n")
	if !ok {
		t.Fatalf("replay.http 缺少头/体分隔:\n%s", replay)
	}
	for _, secret := range []string{"target.local", "SECRET-A", "SECRET-B", "SECRET-C", "SECRET-D"} {
		if strings.Contains(headSection, secret) {
			t.Fatalf("replay.http 请求头泄露 %q:\n%s", secret, headSection)
		}
	}
	if !strings.Contains(bodySection, `{"note":"plain body line"`) {
		t.Fatalf("非凭据请求体应逐字保留:\n%s", bodySection)
	}
	// P0：多行请求体非末行凭据同样脱敏，末行凭据也不外泄。
	for _, secret := range []string{"SecretLineOne", "SecretLineTwo", "SECRET-A"} {
		if strings.Contains(bodySection, secret) {
			t.Fatalf("多行请求体泄露 %q:\n%s", secret, bodySection)
		}
	}
	if strings.Count(bodySection, credentialRedactionPlaceholder) < 2 {
		t.Fatalf("多行凭据应逐行占位脱敏:\n%s", bodySection)
	}
	// 相对形态请求行与无敏感头时原样保留（仅附声明与规范化尾换行）。
	plain := "GET /health HTTP/1.1\nHost: {{Host}}\n\n"
	if got := string(buildEvidenceReplayTemplate([]byte(plain))); !strings.Contains(got, "GET /health HTTP/1.1\nHost: {{Host}}\n") {
		t.Fatalf("普通请求模板不符:\n%s", got)
	}
}

func TestFindingsEvidenceZipReplayAndManifest(t *testing.T) {
	stage := t.TempDir()
	reqBody := []byte(`{"owner":"B"}`)
	respBody := []byte(`{"updated":true}`)
	writeBlob := func(data []byte) (string, int64) {
		sum := sha256.Sum256(data)
		h := hex.EncodeToString(sum[:])
		dir := filepath.Join(stage, "blobs", h[:2])
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, h+".bin"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return h, int64(len(data))
	}
	reqHash, reqLen := writeBlob(reqBody)
	respHash, respLen := writeBlob(respBody)
	f := reproDocxFinding("")
	f.TrafficBindings = f.TrafficBindings[:1] // 仅导出一个有落盘正文的绑定
	f.TrafficBindings[0].Snapshot = db.TrafficEvidenceSnapshot{
		ID: "snap-1", Method: "GET", URL: "http://target.local/api/order/42", Status: 200,
		ReqHead:  "GET /api/order/42 HTTP/1.1\r\nHost: target.local\r\nCookie: session=SECRET-A\r\n",
		RespHead: "HTTP/1.1 200 OK\r\nContent-Type: application/json",
		ReqHash:  reqHash, ReqLen: reqLen, RespHash: respHash, RespLen: respLen,
	}
	zipPath := filepath.Join(t.TempDir(), "findings.zip")
	if err := buildFindingsEvidenceZip(zipPath, []*db.DBFinding{f}, stage, time.Unix(0, 0).UTC()); err != nil {
		t.Fatalf("ZIP 落盘/CRC+SHA 重读失败: %v", err)
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	data := map[string][]byte{}
	for _, entry := range zr.File {
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, err = buf.ReadFrom(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		data[entry.Name] = buf.Bytes()
	}
	prefix := "evidence/7/11/"
	for _, name := range []string{
		"manifest.json", "request.http", "request.bin", "response.http", "response.bin", "replay.http",
	} {
		if _, ok := data[prefix+name]; !ok {
			t.Fatalf("ZIP 缺少 %s（现有 %v）", prefix+name, keysOfFindingZip(data))
		}
	}
	var manifest findingEvidenceManifest
	if err := json.Unmarshal(data[prefix+"manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.ID != 11 || manifest.StepIndex != 1 || manifest.Role != "proof" || manifest.SnapshotID != "snap-1" {
		t.Fatalf("manifest 原有绑定字段丢失: %+v", manifest)
	}
	if len(manifest.SHA256) != 5 {
		t.Fatalf("manifest 应含 5 个成员 SHA-256（manifest 不自列），实际 %+v", manifest.SHA256)
	}
	for _, name := range []string{"request.http", "request.bin", "response.http", "response.bin", "replay.http"} {
		if _, ok := manifest.SHA256[name]; !ok {
			t.Fatalf("manifest 缺少成员 %s 的 SHA-256", name)
		}
	}
	for name, want := range manifest.SHA256 {
		got := sha256Hex(data[prefix+name])
		if got != want {
			t.Fatalf("SHA-256 不匹配: %s (%s vs %s)", name, got, want)
		}
	}
	// .md 带步骤号与 .http 相对路径，且 reproduction 直通。
	var md string
	for name, body := range data {
		if strings.HasSuffix(name, ".md") {
			md = string(body)
			break
		}
	}
	if md == "" {
		t.Fatal("ZIP 缺少 finding .md")
	}
	for _, want := range []string{"## 复现过程", "### 步骤 1", "evidence/7/11/request.http", "Cookie: session=SECRET-A"} {
		if !strings.Contains(md, want) {
			t.Fatalf("ZIP 内 .md 缺少 %q:\n%s", want, md)
		}
	}
	// replay.http 从已落 request.http 脱敏而来，正文逐字保留。
	replay := string(data[prefix+"replay.http"])
	for _, want := range []string{"仅授权环境人工重放", "Host: {{Host}}", "Cookie: {{Cookie}}", `{"owner":"B"}`} {
		if !strings.Contains(replay, want) {
			t.Fatalf("ZIP 内 replay.http 缺少 %q:\n%s", want, replay)
		}
	}
	if strings.Contains(replay, "SECRET-A") || strings.Contains(replay, "target.local") {
		t.Fatalf("replay.http 泄露敏感头:\n%s", replay)
	}
}

func TestFindingTrafficExportNoExecNoHTTPClient(t *testing.T) {
	raw, err := os.ReadFile("finding_traffic_export.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, forbidden := range []string{`"os/exec"`, `"net/http"`, "exec.Command", "http.Client", "http.NewRequest", "http.Get", "http.Post"} {
		if strings.Contains(src, forbidden) {
			t.Fatalf("导出处理器禁止引入 %s", forbidden)
		}
	}
	if !strings.Contains(src, "仅授权环境人工重放") || !strings.Contains(src, "buildEvidenceReplayTemplate") {
		t.Fatal("缺少重放模板声明/生成入口")
	}
}

// P0：非敏感头值、非敏感头 obs-fold 续行与敏感头续行均脱敏；
// P1：key 尾缀收敛（Sec-WebSocket-Key 脱敏，Monkey / Key-Id 不误伤）。
func TestEvidenceReplayHeaderRedactionAndMarkerConvergence(t *testing.T) {
	raw := "GET /api/x HTTP/1.1\r\n" +
		"Host: target.local\r\n" +
		"Monkey: value\r\n" +
		"Key-Id: 12345\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"X-Trace: token=PlainHeaderSecret99\r\n" +
		"Content-Type: text/plain\r\n" +
		"\tpassword=ContinuationSecret\r\n" +
		"X-CSRF-Token: SECRET-D\r\n" +
		"\tSECRET-CONT\r\n\r\n"
	out := string(buildEvidenceReplayTemplate([]byte(raw)))
	for _, want := range []string{
		"Monkey: value", "Key-Id: 12345", "Sec-WebSocket-Key: {{Sec-WebSocket-Key}}",
		"X-Trace: [已脱敏凭据]", "\t[已脱敏凭据]", "X-CSRF-Token: {{X-CSRF-Token}}",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("replay.http 头块缺少 %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"PlainHeaderSecret99", "ContinuationSecret", "SECRET-CONT", "dGhlIHNhbXBsZSBub25jZQ=="} {
		if strings.Contains(out, secret) {
			t.Fatalf("replay.http 头块泄露 %q:\n%s", secret, out)
		}
	}
	if _, ok := replaySensitiveHeader("Monkey"); ok {
		t.Fatal("Monkey 不是敏感头")
	}
	if _, ok := replaySensitiveHeader("Key-Id"); ok {
		t.Fatal("Key-Id 不是敏感头")
	}
	if _, ok := replaySensitiveHeader("Sec-WebSocket-Key"); !ok {
		t.Fatal("Sec-WebSocket-Key 应脱敏")
	}
}

// P1：url.ParseQuery 失败不得 fail-open 残留 token=SECRET。
func TestRedactReplayQueryParseFailureNotFailOpen(t *testing.T) {
	cases := []struct {
		target string
		secret string
	}{
		{"GET /api?token=SECRET%ZZ&page=1 HTTP/1.1", "SECRET"},
		{"GET /api?a=1&access_token=RAWSECRET%GG&b=2 HTTP/1.1", "RAWSECRET"},
		{"GET /api?api_key=KEYSECRET;bad HTTP/1.1", "KEYSECRET"},
		{"GET /api?a=1;token=SECRET HTTP/1.1", "SECRET"},
		{"GET /api;token=SECRET HTTP/1.1", "SECRET"},
	}
	for _, tc := range cases {
		got := redactReplayQuery(tc.target)
		if strings.Contains(got, tc.secret) {
			t.Fatalf("解析失败 fail-open 泄露 %q: %s", tc.secret, got)
		}
		if !strings.Contains(got, "{{") {
			t.Fatalf("解析失败未生成占位符: %s", got)
		}
	}
	if got := redactReplayQuery("GET /api?a=1&page=2 HTTP/1.1"); got != "GET /api?a=1&page=2 HTTP/1.1" {
		t.Fatalf("无敏感参数的查询串应原样保留: %s", got)
	}
}

func keysOfFindingZip(data map[string][]byte) []string {
	out := make([]string, 0, len(data))
	for k := range data {
		out = append(out, fmt.Sprint(k))
	}
	return out
}

// 三轮审计 P0-R1：跨行 PEM 私钥块与 multipart 字段名+独占值行必须在同一个
// buildEvidenceReplayTemplate 调用内整体脱敏，逐行脱敏会让后续机密值行残留。
func TestEvidenceReplayTemplateCrossLineSecrets(t *testing.T) {
	cases := []struct {
		name, raw, secret string
	}{
		{"multipart_password_value", "POST /upload HTTP/1.1\r\nHost: target\r\nContent-Type: multipart/form-data; boundary=bnd\r\n\r\n" +
			"--bnd\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\nMultiPartSecret123\r\n--bnd--\r\n", "MultiPartSecret123"},
		{"pem_private_key_body", "POST /key HTTP/1.1\r\nHost: target\r\n\r\n" +
			"-----BEGIN RSA PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nABCDefgh+/123=\n-----END RSA PRIVATE KEY-----\n", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(buildEvidenceReplayTemplate([]byte(tc.raw)))
			if strings.Contains(got, tc.secret) {
				t.Fatalf("跨行凭据原文泄露: %s", got)
			}
		})
	}
	// 成功路径占位符不得被百分号编码。
	q := redactReplayQuery("GET /api?token=SECRET&page=1 HTTP/1.1")
	if strings.Contains(q, "%7B%7B") || !strings.Contains(q, "{{token}}") {
		t.Fatalf("占位符应保持 {{VAR}} 形态: %s", q)
	}
	if got := redactReplayQuery("GET /api?author=alice&keyword=foo HTTP/1.1"); got != "GET /api?author=alice&keyword=foo HTTP/1.1" {
		t.Fatalf("普通查询参数不应过度脱敏: %s", got)
	}
}
