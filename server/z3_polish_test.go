package server

// 0.18.247 用户路径走查 P2 定向回归：同名模板 409、Logo PNG 限制/缓存/引用保护、
// 合并 ZIP 复用单份产物、三语 DOCX 交付说明与分隔符/括号、UpdateReport 不存在哨兵错误。

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/report"
)

func z3PngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestZ3TemplateConflictRequiresExplicitOverwrite(t *testing.T) {
	s, pg := taskHallTestServer(t)
	name := "z3-同名冲突模板-" + strconv.FormatInt(sha256SumInt64(t.Name()), 10)
	create := func(body string, overwrite bool) *httptest.ResponseRecorder {
		t.Helper()
		payload := map[string]any{"name": name, "body": body}
		if overwrite {
			payload["overwrite"] = true
		}
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/report-templates", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		s.reportTemplatesCreate(rec, req)
		return rec
	}

	rec := create("# 初版正文", false)
	if rec.Code != 200 {
		t.Fatalf("首次新建应 200: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID <= 0 {
		t.Fatalf("新建响应异常: %s %v", rec.Body.String(), err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM report_templates WHERE id=$1`, out.ID) })
	if _, err := pg.Exec(`UPDATE report_templates SET company_name='初版公司', locale='zh-TW' WHERE id=$1`, out.ID); err != nil {
		t.Fatal(err)
	}

	// 默认 POST 同名冲突 → 409 且不抹掉已有正文/元数据。
	rec = create("# 恶意覆盖正文", false)
	if rec.Code != http.StatusConflict {
		t.Fatalf("同名新建应 409: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "PUT") || !strings.Contains(rec.Body.String(), "overwrite=true") {
		t.Fatalf("409 应提示改用 PUT 或 overwrite=true: %s", rec.Body.String())
	}
	tpl, err := getReportTemplateFull(pg, out.ID)
	if err != nil || tpl == nil || tpl.Body != "# 初版正文" ||
		tpl.CompanyName == nil || *tpl.CompanyName != "初版公司" ||
		tpl.Locale == nil || *tpl.Locale != "zh-TW" {
		t.Fatalf("409 后模板被改动: %+v %v", tpl, err)
	}

	// PUT 仍是正常更新路径。
	req := httptest.NewRequest(http.MethodPut, "/api/report-templates/"+strconv.FormatInt(out.ID, 10),
		strings.NewReader(`{"body":"# PUT 更新正文"}`))
	req.SetPathValue("id", strconv.FormatInt(out.ID, 10))
	rec = httptest.NewRecorder()
	s.reportTemplatesUpdate(rec, req)
	if rec.Code != 200 {
		t.Fatalf("PUT 更新应 200: %d %s", rec.Code, rec.Body.String())
	}
	tpl, _ = getReportTemplateFull(pg, out.ID)
	if tpl.Body != "# PUT 更新正文" {
		t.Fatalf("PUT 未生效: %q", tpl.Body)
	}

	// 显式 overwrite=true 才允许覆盖（同时重置缺席元数据）。
	rec = create("# 显式覆盖正文", true)
	if rec.Code != 200 {
		t.Fatalf("overwrite=true 应 200: %d %s", rec.Code, rec.Body.String())
	}
	var overwritten struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overwritten); err != nil || overwritten.ID != out.ID {
		t.Fatalf("覆盖应复用原模板 id: %s", rec.Body.String())
	}
	tpl, _ = getReportTemplateFull(pg, out.ID)
	if tpl.Body != "# 显式覆盖正文" || tpl.CompanyName != nil {
		t.Fatalf("显式覆盖未重置正文/元数据: %+v", tpl)
	}
}

func sha256SumInt64(s string) int64 {
	sum := sha256.Sum256([]byte(s))
	return int64(uint64(sum[0])<<56 | uint64(sum[1])<<48 | uint64(sum[2])<<40 | uint64(sum[3])<<32 |
		uint64(sum[4])<<24 | uint64(sum[5])<<16 | uint64(sum[6])<<8 | uint64(sum[7]))
}

func TestZ3LogoPNGLimitCacheControlAndTemplateRef(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE report_settings SET logo_path='' WHERE id=1`)
	})
	pngData := z3PngBytes(t)
	upload := func(filename string, data []byte) *httptest.ResponseRecorder {
		t.Helper()
		var form bytes.Buffer
		mw := multipart.NewWriter(&form)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/report-settings/logo", &form)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		s.reportSettingsLogoUpload(rec, req)
		return rec
	}

	// 非 PNG：明确 400 提示（避免上传成功却静默不嵌 DOCX）。
	for _, bad := range []struct{ name, body string }{
		{"logo.svg", `<svg xmlns="http://www.w3.org/2000/svg"></svg>`},
		{"logo.jpg", "fake-jpeg"},
	} {
		rec := upload(bad.name, []byte(bad.body))
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "PNG") {
			t.Fatalf("非 PNG 应 400 且提示 PNG: %s -> %d %s", bad.name, rec.Code, rec.Body.String())
		}
	}
	rs, err := loadReportSettings(pg)
	if err != nil || strings.TrimSpace(rs.LogoPath) != "" {
		t.Fatalf("非 PNG 不应改写单例: %+v %v", rs, err)
	}

	// PNG 上传 + 展示：no-store 保证刷新可见新图。
	rec := upload("../../z3.png", pngData)
	if rec.Code != 200 {
		t.Fatalf("PNG 上传应 200: %d %s", rec.Code, rec.Body.String())
	}
	var up struct {
		LogoPath string `json:"logo_path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	abs, _, ok := s.resolveReportControlledPath(up.LogoPath, reportLogoDirRel)
	if !ok {
		t.Fatalf("上传路径不在受控目录: %q", up.LogoPath)
	}
	rec = httptest.NewRecorder()
	s.reportSettingsLogoShow(rec, httptest.NewRequest(http.MethodGet, "/api/report-settings/logo", nil))
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(rec.Body.Bytes(), pngData) {
		t.Fatalf("Logo 展示应 200/no-store/字节一致: %d %v", rec.Code, rec.Header())
	}

	// 模板引用同一 Logo：清除单例引用但保留共享物理文件。
	tplID, err := pg.CreateReportTemplate("z3-Logo引用模板", "", "# {{title}}", "operator")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM report_templates WHERE id=$1`, tplID)
		_ = os.Remove(abs)
	})
	if _, err := pg.Exec(`UPDATE report_templates SET logo_path=$1 WHERE id=$2`, up.LogoPath, tplID); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	s.reportSettingsLogoClear(rec, httptest.NewRequest(http.MethodDelete, "/api/report-settings/logo", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"shared_with_templates":true`) {
		t.Fatalf("共享 Logo 清除应 200 且标注共享: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("模板仍引用的共享 Logo 不得删除: %v", err)
	}
	tpl, err := getReportTemplateFull(pg, tplID)
	if err != nil || tpl == nil || tpl.LogoPath == nil || *tpl.LogoPath != up.LogoPath {
		t.Fatalf("模板 logo_path 不应被清除影响: %+v %v", tpl, err)
	}

	// 模板解除引用后重新上传相同内容，再清除 → 物理文件可删。
	if _, err := pg.Exec(`UPDATE report_templates SET logo_path=NULL WHERE id=$1`, tplID); err != nil {
		t.Fatal(err)
	}
	rec = upload("z3.png", pngData)
	if rec.Code != 200 {
		t.Fatalf("再次上传应 200: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.reportSettingsLogoClear(rec, httptest.NewRequest(http.MethodDelete, "/api/report-settings/logo", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"file_deleted":true`) {
		t.Fatalf("无引用清除应删物理文件: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatalf("无引用 Logo 文件应已删除: %v", err)
	}
}

func TestZ3CombineZipReusesReportArtifact(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task, err := pg.CreateTask("z3-合并复用夹具", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })

	gen := func(locale string) int64 {
		t.Helper()
		body := `{"task_id":` + strconv.FormatInt(task.ID, 10) + `,"format":"docx","locale":"` + locale + `"}`
		rec := httptest.NewRecorder()
		s.reportGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/reports/generate", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("generate(%s) 应 200: %d %s", locale, rec.Code, rec.Body.String())
		}
		var out struct {
			ReportID       int64  `json:"report_id"`
			ArtifactSHA256 string `json:"artifact_sha256"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ReportID <= 0 || out.ArtifactSHA256 == "" {
			t.Fatalf("generate 响应异常: %s", rec.Body.String())
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, out.ReportID) })
		return out.ReportID
	}
	download := func(id int64) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/reports/"+strconv.FormatInt(id, 10)+"/download", nil)
		req.SetPathValue("id", strconv.FormatInt(id, 10))
		rec := httptest.NewRecorder()
		s.reportsDownload(rec, req)
		if rec.Code != 200 {
			t.Fatalf("单份下载应 200: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	id1, id2 := gen("zh-CN"), gen("en-US")
	want1, want2 := download(id1), download(id2)

	combine := func(ids []int64) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"ids": ids, "mode": "zip", "format": "docx"})
		rec := httptest.NewRecorder()
		s.reportsCombine(rec, httptest.NewRequest(http.MethodPost, "/api/reports/combine", bytes.NewReader(b)))
		return rec
	}
	zipMember := func(t *testing.T, body []byte, name string) []byte {
		t.Helper()
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range zr.File {
			if f.Name == name {
				rc, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				_, _ = buf.ReadFrom(rc)
				_ = rc.Close()
				return buf.Bytes()
			}
		}
		t.Fatalf("ZIP 缺少成员 %s", name)
		return nil
	}

	rec := combine([]int64{id1, id2})
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("合并 ZIP 应 200/no-store: %d %v", rec.Code, rec.Header())
	}
	got1 := zipMember(t, rec.Body.Bytes(), "report-"+strconv.FormatInt(id1, 10)+".docx")
	got2 := zipMember(t, rec.Body.Bytes(), "report-"+strconv.FormatInt(id2, 10)+".docx")
	if !bytes.Equal(got1, want1) || !bytes.Equal(got2, want2) {
		t.Fatal("合并 ZIP docx 成员与单份下载产物身份不一致（应逐字节复用）")
	}
	manifest := zipMember(t, rec.Body.Bytes(), "manifest.json")
	sum1 := sha256.Sum256(want1)
	if !strings.Contains(string(manifest), hex.EncodeToString(sum1[:])) {
		t.Fatalf("manifest 未记录复用产物 SHA-256: %s", string(manifest))
	}

	// SHA-256 校验失败 → 回退渲染，绝不把损坏产物塞进 ZIP。
	if _, err := pg.Exec(`UPDATE reports SET artifact_sha256='deadbeef' WHERE id=$1`, id2); err != nil {
		t.Fatal(err)
	}
	rp2, err := pg.GetReport(id2)
	if err != nil || rp2 == nil {
		t.Fatalf("读取报告 %d 失败: %v", id2, err)
	}
	wantFallback, err := renderDocx(rp2.Content)
	if err != nil {
		t.Fatal(err)
	}
	rec = combine([]int64{id1, id2})
	if rec.Code != 200 {
		t.Fatalf("校验失败回退应仍 200: %d %s", rec.Code, rec.Body.String())
	}
	got2 = zipMember(t, rec.Body.Bytes(), "report-"+strconv.FormatInt(id2, 10)+".docx")
	if !bytes.Equal(got2, wantFallback) || bytes.Equal(got2, want2) {
		t.Fatal("产物 SHA-256 校验失败时应回退朴素渲染")
	}

	// 无 artifact_path 的旧报告同样回退渲染。
	legacy, err := pg.CreateReport("z3-无产物报告", "# 无产物正文\n", "operator", nil, "", db.ReportSystemTag)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, legacy) })
	rec = combine([]int64{id1, legacy})
	if rec.Code != 200 {
		t.Fatalf("无产物回退应 200: %d %s", rec.Code, rec.Body.String())
	}
	wantLegacy, err := renderDocx("# 无产物正文\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := zipMember(t, rec.Body.Bytes(), "report-"+strconv.FormatInt(legacy, 10)+".docx"); !bytes.Equal(got, wantLegacy) {
		t.Fatal("无产物报告应回退朴素渲染")
	}
}

func TestZ3TrilingualDocxDeliveryLabels(t *testing.T) {
	// 辞典键与三语取值。
	if got := report.DocxLabel("zh-CN", "note.repro_boundary"); got != "复现步骤以 findings.reproduction 结构化字段为准；模型只补描述/影响/修复，不重建复现。" {
		t.Fatalf("简体交付说明回归: %q", got)
	}
	if got := report.DocxLabel("zh-TW", "meta.separator"); got != "：" || report.DocxLabel("en-US", "meta.separator") != ": " {
		t.Fatal("分隔符未按 locale 取值")
	}
	if got := report.DocxLabel("zh-CN", "format.personnel_role"); got != "（%s）" {
		t.Fatalf("简体职务括号: %q", got)
	}
	if got := report.DocxLabel("en-US", "format.personnel_role"); got != " (%s)" {
		t.Fatalf("英文职务括号: %q", got)
	}
	if got := reproDocxHeading("en-US"); got != "Reproduction Steps (Structured Fields)" ||
		reproDocxHeading("zh-TW") != "重現步驟（結構化欄位）" || reproDocxHeading("zh-CN") != "复现步骤（结构化字段）" {
		t.Fatal("复现章节标题未按 locale 取值")
	}

	// 端到端 buildReportDocx 标签：英文/繁体不应出现简体交付说明或全角括号。
	s, _ := taskHallTestServer(t)
	cases := []struct {
		locale, note, heading, personnel, sepKey string
		forbidden                                []string
	}{
		{
			"zh-CN", "复现步骤以 findings.reproduction 结构化字段为准；模型只补描述/影响/修复，不重建复现。",
			"复现步骤（结构化字段）", "Alice（Engineer）", "目标：", nil,
		},
		{
			"zh-TW", "重現步驟以 findings.reproduction 結構化欄位為準；模型只補描述/影響/修復，不重建重現。",
			"重現步驟（結構化欄位）", "Alice（Engineer）", "目標：", []string{"交付说明", "复现步骤以"},
		},
		{
			"en-US", "Reproduction steps follow the structured findings.reproduction fields; the model only supplies description/impact/remediation and never reconstructs steps.",
			"Reproduction Steps (Structured Fields)", "Alice (Engineer)", "Objective: ", []string{"交付说明", "复现步骤以", "Alice（Engineer）"},
		},
	}
	for _, tc := range cases {
		body, err := buildReportDocx(s, reportDocxInput{
			Locale:            tc.locale,
			Title:             "Fixture",
			GeneratedAt:       "2026-12-25 00:00",
			TaskID:            7,
			TaskStatus:        "done",
			Goal:              "goal",
			Meta:              reportIssuerMeta{PersonnelJSON: `[{"name":"Alice","role":"Engineer"}]`},
			ReproductionLines: []string{"step 1"},
		})
		if err != nil {
			t.Fatalf("buildReportDocx(%s): %v", tc.locale, err)
		}
		doc := openDocx(t, body)["word/document.xml"]
		for _, want := range []string{tc.note, tc.heading, tc.personnel, tc.sepKey, report.DocxLabel(tc.locale, "chapter.editorial_note")} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s document.xml 缺 %q", tc.locale, want)
			}
		}
		for _, bad := range tc.forbidden {
			if strings.Contains(doc, bad) {
				t.Errorf("%s document.xml 不应含简体 %q", tc.locale, bad)
			}
		}
	}
}

func TestZ3UpdateReportNotFoundSentinel(t *testing.T) {
	_, pg := taskHallTestServer(t)
	_, err := pg.UpdateReport(999999999, nil, nil, nil)
	if !errors.Is(err, db.ErrReportNotFound) {
		t.Fatalf("不存在 ID 应返回 ErrReportNotFound: %v", err)
	}
}
