package server

// RC-2 / RC-3 定向单测：三语标签与页脚字段、同 fixture 字节可复现且零 LLM、
// SHA-256 可重算、旧 .md 下载不变、Logo 路径逃逸拒绝、模板 > 单例元数据优先级。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/report"
)

// TestDocxBuilderTrilingualFooterAndDeterminism 钉三语标签、PAGE+NUMPAGES 页脚
// 与同 fixture 字节可复现（纯标准库、零子进程、零 LLM）。
func TestDocxBuilderTrilingualFooterAndDeterminism(t *testing.T) {
	cases := []struct {
		locale, toc, sev, tableSev, footerBefore, footerBetween string
	}{
		{"zh-CN", "目录", "严重", "严重度", "第 ", " 页 / 共 "},
		{"zh-TW", "目錄", "嚴重", "嚴重性", "第 ", " 頁 / 共 "},
		{"en-US", "Table of Contents", "Critical", "Severity", "Page ", " of "},
	}
	build := func(locale string) []byte {
		t.Helper()
		b := newDocxBuilder().withLocale(locale)
		b.headerFooter("Test Header")
		b.cover("Fixture Report", [][2]string{{"Company", "ACME"}}, map[string]int{"critical": 2})
		b.toc()
		b.heading(1, report.DocxLabel(locale, "chapter.findings"), "")
		b.table([]string{report.DocxLabel(locale, "table.severity"), report.DocxLabel(locale, "table.count")},
			[][]string{{report.DocxSeverity(locale, "critical"), "2"}})
		out, err := b.build()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tc := range cases {
		first := build(tc.locale)
		second := build(tc.locale)
		if !bytes.Equal(first, second) {
			t.Fatalf("%s 同 fixture 输出不稳定", tc.locale)
		}
		parts := openDocx(t, first)
		doc := parts["word/document.xml"]
		for _, want := range []string{">" + tc.toc + "<", ">" + tc.sev + "<", ">" + tc.tableSev + "<"} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s document.xml 缺 %q", tc.locale, want)
			}
		}
		ftr := parts["word/footer1.xml"]
		for _, want := range []string{
			`<w:instrText xml:space="preserve"> PAGE </w:instrText>`,
			`<w:instrText xml:space="preserve"> NUMPAGES </w:instrText>`,
			tc.footerBefore, tc.footerBetween,
		} {
			if !strings.Contains(ftr, want) {
				t.Errorf("%s footer1.xml 缺 %q: %s", tc.locale, want, ftr)
			}
		}
	}
	// 未知语言回退简体（与字典测试同口径）。
	if got := report.DocxLabel("fr-FR", "chapter.toc"); got != "目录" {
		t.Fatalf("未知语言应回退简体: %q", got)
	}
	if got := docxSeverityCN("critical"); got != "严重" {
		t.Fatalf("旧兼容函数应保持简体: %q", got)
	}
}

// TestReportSettingsSingletonAndLogoEscape 覆盖单例读写、Logo 上传/展示/清除与
// 路径逃逸拒绝（含 .. / 绝对路径 / 符号链接指向控制面秘密文件）。
func TestReportSettingsSingletonAndLogoEscape(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE report_settings SET company_name='', company_name_en='', logo_path='', personnel_json='[]', cvss_version='3.1' WHERE id=1`)
	})

	// 单例 GET/PUT。
	rec := httptest.NewRecorder()
	s.reportSettingsGet(rec, httptest.NewRequest(http.MethodGet, "/api/report-settings", nil))
	if rec.Code != 200 {
		t.Fatalf("settings GET 应 200: %d %s", rec.Code, rec.Body.String())
	}
	var initial reportSettings
	if err := json.Unmarshal(rec.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.CVSSVersion != "3.1" {
		t.Fatalf("默认 CVSS 版本应 3.1: %+v", initial)
	}
	body := `{"company_name":"示例安全公司","company_name_en":"Example Security","cvss_version":"4.0","personnel":[{"name":"张三","role":"工程师"}]}`
	rec = httptest.NewRecorder()
	s.reportSettingsPut(rec, httptest.NewRequest(http.MethodPut, "/api/report-settings", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("settings PUT 应 200: %d %s", rec.Code, rec.Body.String())
	}
	rs, err := loadReportSettings(pg)
	if err != nil || rs.CompanyName != "示例安全公司" || rs.CompanyNameEN != "Example Security" || rs.CVSSVersion != "4.0" {
		t.Fatalf("设置未落库: %+v %v", rs, err)
	}

	// 合法 PNG 上传 + 展示。
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()
	upload := func(filename string, data []byte) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/report-settings/logo", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		s.reportSettingsLogoUpload(rec, req)
		return rec
	}
	rec = upload("../../evil.png", pngBytes) // filepath.Base 清洗后合法
	if rec.Code != 200 {
		t.Fatalf("Logo 上传应 200: %d %s", rec.Code, rec.Body.String())
	}
	var up struct {
		LogoPath string `json:"logo_path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(up.LogoPath, reportLogoDirRel+"/logo-") || !strings.HasSuffix(up.LogoPath, ".png") {
		t.Fatalf("Logo 应落在受控目录且按内容命名: %q", up.LogoPath)
	}
	rec = httptest.NewRecorder()
	s.reportSettingsLogoShow(rec, httptest.NewRequest(http.MethodGet, "/api/report-settings/logo", nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("Logo 展示应 200 image/png nosniff: %d %v", rec.Code, rec.Header())
	}
	if !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatal("Logo 展示字节与上传不一致")
	}

	// 白名单拒绝：.php 扩展名。
	rec = upload("../../shell.php", []byte("<?php"))
	if rec.Code != 400 {
		t.Fatalf("非法扩展名应 400: %d", rec.Code)
	}

	// 拒绝路径逃逸（相对 .. / 绝对路径 / 控制面秘密路径 / 符号链接）。
	logoDir := filepath.Join(s.m.dir, reportLogoDirRel)
	secret := filepath.Join(s.m.dir, ".env")
	if err := os.WriteFile(secret, []byte("SECRET=do-not-leak"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(secret) })
	link := filepath.Join(logoDir, "escape.png")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })

	escapeCases := []string{
		"../../.env",
		"/etc/passwd",
		".env",
		reportLogoDirRel + "/../../.env",
		reportLogoDirRel + "/escape.png", // 符号链接指向 .env
	}
	for _, bad := range escapeCases {
		if _, _, ok := s.resolveReportControlledPath(bad, reportLogoDirRel); ok {
			t.Errorf("逃逸路径未被拒绝: %q", bad)
		}
		if _, err := pg.Exec(`UPDATE report_settings SET logo_path=$1 WHERE id=1`, bad); err != nil {
			t.Fatal(err)
		}
		rec = httptest.NewRecorder()
		s.reportSettingsLogoShow(rec, httptest.NewRequest(http.MethodGet, "/api/report-settings/logo", nil))
		if rec.Code != 403 {
			t.Errorf("恶意 logo_path %q 展示应 403，得到 %d", bad, rec.Code)
		}
	}
	// 清除 Logo：DB 引用清空。
	rec = httptest.NewRecorder()
	s.reportSettingsLogoClear(rec, httptest.NewRequest(http.MethodDelete, "/api/report-settings/logo", nil))
	if rec.Code != 200 {
		t.Fatalf("清除 Logo 应 200: %d", rec.Code)
	}
	rs, err = loadReportSettings(pg)
	if err != nil || rs.LogoPath != "" {
		t.Fatalf("Logo 引用未清除: %+v %v", rs, err)
	}
}

// TestReportGenerateDocxReproducibleAndDownloads 覆盖：模板 > 单例元数据优先级、
// 选模板自动预填 locale、docx 字节可复现/SHA-256 可重算、正确 MIME、旧 .md 下载不变。
func TestReportGenerateDocxReproducibleAndDownloads(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE report_settings SET company_name='', company_name_en='', logo_path='', personnel_json='[]', cvss_version='3.1' WHERE id=1`)
	})
	if _, err := pg.Exec(`UPDATE report_settings SET company_name='单例公司', company_name_en='Singleton Ltd', cvss_version='3.1' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	task, err := pg.CreateTask("docx 确定性夹具", "测试目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	var fid int64
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, status, summary, report, evidence, worker)
VALUES ($1,'sqli','注入','critical','confirmed','中文原始摘要不机翻','# 中文报告正文保留原文','证据','work#1') RETURNING id`,
		task.ID).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, fid) })

	tplID, err := pg.CreateReportTemplate("繁体预设模板", "RC-2 模板", "# {{title}}\n\n{{findings}}", "operator")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM report_templates WHERE id=$1`, tplID) })
	if _, err := pg.Exec(`UPDATE report_templates SET company_name='模板公司', company_name_en='Template Ltd', cvss_version='4.0', locale='zh-TW' WHERE id=$1`, tplID); err != nil {
		t.Fatal(err)
	}

	// 模板 CRUD 读回新元数据与 locale。
	rec := httptest.NewRecorder()
	s.reportTemplatesList(rec, httptest.NewRequest(http.MethodGet, "/api/report-templates", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"locale":"zh-TW"`) {
		t.Fatalf("模板列表应含语言与元数据: %d %s", rec.Code, rec.Body.String())
	}

	gen := func(format string, templateID int64, locale string) map[string]any {
		t.Helper()
		payload := map[string]any{"task_id": task.ID, "format": format, "confirmed_only": true}
		if templateID > 0 {
			payload["template_id"] = templateID
		}
		if locale != "" {
			payload["locale"] = locale
		}
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		s.reportGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/reports/generate", bytes.NewReader(b)))
		if rec.Code != 200 {
			t.Fatalf("generate(%s) 应 200: %d %s", format, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, int64(out["report_id"].(float64))) })
		return out
	}
	download := func(id int64) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/reports/"+strconv.FormatInt(id, 10)+"/download", nil)
		req.SetPathValue("id", strconv.FormatInt(id, 10))
		rec := httptest.NewRecorder()
		s.reportsDownload(rec, req)
		return rec
	}

	// 选模板自动预填 locale=zh-TW，元数据优先模板公司（覆盖单例）。
	out1 := gen("docx", tplID, "")
	if out1["locale"] != "zh-TW" || out1["format"] != "docx" {
		t.Fatalf("模板 locale 未预填: %v", out1)
	}
	out2 := gen("docx", tplID, "")
	sha1, sha2 := out1["artifact_sha256"].(string), out2["artifact_sha256"].(string)
	if sha1 == "" || sha1 != sha2 {
		t.Fatalf("同 fixture docx 输出应逐字节一致: %s vs %s", sha1, sha2)
	}
	id1, id2 := int64(out1["report_id"].(float64)), int64(out2["report_id"].(float64))
	d1, d2 := download(id1), download(id2)
	if d1.Code != 200 || d2.Code != 200 || !bytes.Equal(d1.Body.Bytes(), d2.Body.Bytes()) {
		t.Fatalf("docx 下载字节不一致: %d/%d", d1.Code, d2.Code)
	}
	wantMIME := "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	if d1.Header().Get("Content-Type") != wantMIME {
		t.Fatalf("docx MIME 错误: %q", d1.Header().Get("Content-Type"))
	}
	if _, params, err := mime.ParseMediaType(d1.Header().Get("Content-Disposition")); err != nil || !strings.HasSuffix(params["filename"], ".docx") {
		t.Fatalf("docx 附件名错误: %q", d1.Header().Get("Content-Disposition"))
	}
	sum := sha256.Sum256(d1.Body.Bytes())
	if hex.EncodeToString(sum[:]) != sha1 || d1.Header().Get("X-Report-SHA256") != sha1 {
		t.Fatal("SHA-256 与下载字节不符")
	}
	parts := openDocx(t, d1.Body.Bytes())
	doc := parts["word/document.xml"]
	// meta 行以「标签 + 分隔符 + 值」写在同一个 <w:t> 内，故按子串断言。
	for _, want := range []string{
		">目錄<", ">嚴重<", ">嚴重性<", "模板公司", "CVSS 版本", "4.0",
		"中文原始摘要不机翻", // 中文事实正文不机翻
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docx 缺 %q", want)
		}
	}
	if !strings.Contains(parts["word/footer1.xml"], `<w:instrText xml:space="preserve"> NUMPAGES </w:instrText>`) {
		t.Fatal("页脚缺 NUMPAGES 域")
	}

	// 英文 docx：确定性标签英文，中文正文仍不机翻。
	enOut := gen("docx", tplID, "en-US")
	enDoc := openDocx(t, download(int64(enOut["report_id"].(float64))).Body.Bytes())["word/document.xml"]
	for _, want := range []string{">Table of Contents<", ">Critical<", ">Severity<", "Template Ltd", "中文原始摘要不机翻"} {
		if !strings.Contains(enDoc, want) {
			t.Errorf("英文 docx 缺 %q", want)
		}
	}

	// 新 md 产物：下载字节 == 库内正文，MIME 不变。
	mdOut := gen("md", 0, "")
	mdID := int64(mdOut["report_id"].(float64))
	rp, err := pg.GetReport(mdID)
	if err != nil || rp == nil {
		t.Fatal(err)
	}
	mdResp := download(mdID)
	if mdResp.Code != 200 || mdResp.Header().Get("Content-Type") != "text/markdown; charset=utf-8" ||
		mdResp.Body.String() != rp.Content {
		t.Fatalf("新 .md 下载与正文不符: %d %q", mdResp.Code, mdResp.Header().Get("Content-Type"))
	}

	// 旧行（无产物记录）：.md 下载逐字节不变。
	legacyID, err := pg.CreateReport("旧版报告", "# 旧正文内容\n", "operator", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, legacyID) })
	oldResp := download(legacyID)
	if oldResp.Code != 200 || oldResp.Header().Get("Content-Type") != "text/markdown; charset=utf-8" ||
		oldResp.Body.String() != "# 旧正文内容\n" {
		t.Fatalf("旧 .md 下载回归: %d %q %q", oldResp.Code, oldResp.Header().Get("Content-Type"), oldResp.Body.String())
	}
	if _, params, err := mime.ParseMediaType(oldResp.Header().Get("Content-Disposition")); err != nil || params["filename"] != "旧版报告.md" {
		t.Fatalf("旧 .md 附件名回归: %q", oldResp.Header().Get("Content-Disposition"))
	}
}

// TestReportArtifactFilenameWhitelist 钉受控文件名只由数字 ID + 白名单格式/语言构成。
func TestReportArtifactFilenameWhitelist(t *testing.T) {
	for _, tc := range []struct {
		format, locale, want string
	}{
		{"md", "zh-CN", "report-42-md-zh-CN.md"},
		{"docx", "zh-TW", "report-42-docx-zh-TW.docx"},
		{"docx", "en-US", "report-42-docx-en-US.docx"},
		{"docx", "../../etc/passwd", "report-42-docx-zh-CN.docx"},
	} {
		got, ok := reportSafeFilename(42, tc.format, tc.locale)
		if !ok || got != tc.want {
			t.Errorf("reportSafeFilename(%q,%q) = %q,%v, want %q", tc.format, tc.locale, got, ok, tc.want)
		}
	}
	if _, ok := reportSafeFilename(42, "../../evil", "zh-CN"); ok {
		t.Fatal("非法格式应拒绝")
	}
}
