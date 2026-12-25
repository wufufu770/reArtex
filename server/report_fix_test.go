package server

// 报告链审计修复的定向回归（独立隔离库 artex_test_fix_a3）：
// 模板清空回退 / 同名 POST 覆盖 / 非法 JSON 400 / DB 错 500 /
// 产物原子性与补偿清理 / 元数据按 ID 查询 / 设置防 lost update 与孤儿清理 /
// 模板渲染单次扫描。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func fixDo(t *testing.T, h http.HandlerFunc, method, path, body string, pathID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if pathID != "" {
		req.SetPathValue("id", pathID)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func fixCountReports(t *testing.T, s *Server, title string) int {
	t.Helper()
	var n int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM reports WHERE title=$1`, title).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestReportTemplateClearFallbackAndSameNamePOST 钉「显式空值清空元数据回退单例」
// 与「同名 POST 覆盖重置元数据」；另测非法 locale 枚举与不存在 ID 的 404。
func TestReportTemplateClearFallbackAndSameNamePOST(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE report_settings SET company_name='', company_name_en='', logo_path='', personnel_json='[]', cvss_version='3.1' WHERE id=1`)
	})
	if _, err := pg.Exec(`UPDATE report_settings SET company_name='单例公司', cvss_version='3.1' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	task, err := pg.CreateTask("模板清空回退夹具", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })

	const tplName = "清空回退测试模板"
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM report_templates WHERE name=$1`, tplName) })
	rec := fixDo(t, s.reportTemplatesCreate, http.MethodPost, "/api/report-templates",
		`{"name":"`+tplName+`","description":"初始","body":"# {{title}}\n\n{{findings}}","company_name":"模板公司","cvss_version":"4.0","locale":"zh-TW"}`, "")
	if rec.Code != 200 {
		t.Fatalf("创建模板应 200: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID <= 0 {
		t.Fatalf("创建响应异常: %s %v", rec.Body.String(), err)
	}
	tid := strconv.FormatInt(created.ID, 10)

	tpl, err := getReportTemplateFull(pg, created.ID)
	if err != nil || tpl == nil || tpl.CompanyName == nil || *tpl.CompanyName != "模板公司" || tpl.Locale == nil || *tpl.Locale != "zh-TW" {
		t.Fatalf("模板元数据未落库: %+v %v", tpl, err)
	}

	// 显式发送空串清空 company_name / cvss_version / locale ⇒ 应写 NULL 而非「不改」。
	rec = fixDo(t, s.reportTemplatesUpdate, http.MethodPut, "/api/report-templates/"+tid,
		`{"company_name":"","cvss_version":"","locale":""}`, tid)
	if rec.Code != 200 {
		t.Fatalf("清空模板覆盖应 200: %d %s", rec.Code, rec.Body.String())
	}
	tpl, err = getReportTemplateFull(pg, created.ID)
	if err != nil || tpl == nil {
		t.Fatalf("读取模板失败: %v", err)
	}
	if tpl.CompanyName != nil || tpl.CVSSVersion != nil || tpl.Locale != nil {
		t.Fatalf("显式空值未清空为 NULL（回退单例不可达）: company=%v cvss=%v locale=%v",
			tpl.CompanyName, tpl.CVSSVersion, tpl.Locale)
	}

	// 生成时验证清空后确实回退单例语言 zh-CN（之前模板 locale=zh-TW）。
	gen := func() map[string]any {
		t.Helper()
		body := fmt.Sprintf(`{"task_id":%d,"template_id":%d}`, task.ID, created.ID)
		out := fixDo(t, s.reportGenerate, http.MethodPost, "/api/reports/generate", body, "")
		if out.Code != 200 {
			t.Fatalf("生成应 200: %d %s", out.Code, out.Body.String())
		}
		var m map[string]any
		if err := json.Unmarshal(out.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, int64(m["report_id"].(float64))) })
		return m
	}
	if got := gen()["locale"]; got != "zh-CN" {
		t.Fatalf("清空模板 locale 后应回退单例 zh-CN，实际 %v", got)
	}

	// 同名 POST 覆盖：虽然请求未带元数据，也应把旧元数据全部重置为 NULL。
	rec = fixDo(t, s.reportTemplatesUpdate, http.MethodPut, "/api/report-templates/"+tid,
		`{"company_name":"旧公司","locale":"en-US"}`, tid)
	if rec.Code != 200 {
		t.Fatalf("重设元数据应 200: %d %s", rec.Code, rec.Body.String())
	}
	rec = fixDo(t, s.reportTemplatesCreate, http.MethodPost, "/api/report-templates",
		`{"name":"`+tplName+`","description":"同名覆盖","body":"# 新正文"}`, "")
	if rec.Code != 200 {
		t.Fatalf("同名 POST 应 200: %d %s", rec.Code, rec.Body.String())
	}
	tpl, err = getReportTemplateFull(pg, created.ID)
	if err != nil || tpl == nil {
		t.Fatalf("读取覆盖后模板失败: %v", err)
	}
	if tpl.CompanyName != nil || tpl.Locale != nil || tpl.Description != "同名覆盖" {
		t.Fatalf("同名 POST 未重置元数据: %+v", tpl)
	}

	// 非法 locale 原值必须 400（不能被静默归一为 zh-CN）。
	rec = fixDo(t, s.reportTemplatesCreate, http.MethodPost, "/api/report-templates",
		`{"name":"非法语言模板","body":"# x","locale":"fr-FR"}`, "")
	if rec.Code != 400 {
		t.Fatalf("非法 locale 应 400: %d %s", rec.Code, rec.Body.String())
	}
	// 不存在的 ID → 由最终 RowsAffected 判 404。
	rec = fixDo(t, s.reportTemplatesUpdate, http.MethodPut, "/api/report-templates/999999999",
		`{"company_name":"x"}`, "999999999")
	if rec.Code != 404 {
		t.Fatalf("不存在模板 PUT 应 404: %d %s", rec.Code, rec.Body.String())
	}
}

// TestReportGenerateDecodeAndDBError 钉非法 JSON 400 与任务查询 DB 错 500（不伪装 404）。
func TestReportGenerateDecodeAndDBError(t *testing.T) {
	s, pg := taskHallTestServer(t)
	cases := []string{
		`{bad json`,
		`{"task_id":1,"finding_ids":["not-an-int"]}`,
		`{"task_id":1,"confirmed_only":"yes"}`,
		`{"task_id":1,"pad":"` + strings.Repeat("x", 9<<20) + `"}`, // 超过 8MiB decode 上限
	}
	for _, body := range cases {
		rec := fixDo(t, s.reportGenerate, http.MethodPost, "/api/reports/generate", body, "")
		if rec.Code != 400 {
			t.Errorf("非法请求应 400（len=%d）: %d %s", len(body), rec.Code, rec.Body.String())
		}
	}

	if _, err := pg.Exec(`ALTER TABLE tasks RENAME TO tasks_reportfix_hidden`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pg.Exec(`ALTER TABLE tasks_reportfix_hidden RENAME TO tasks`) }()
	rec := fixDo(t, s.reportGenerate, http.MethodPost, "/api/reports/generate", `{"task_id":1}`, "")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "读取生成任务失败") {
		t.Fatalf("任务表不可读应 500 且可见错误，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestReportGenerateArtifactAtomicityAndCleanup 覆盖产物原子落库、失败不留临时文件、
// 以及提交后 rename 失败的补偿 DELETE。
func TestReportGenerateArtifactAtomicityAndCleanup(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task, err := pg.CreateTask("产物原子性夹具", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	const title = "产物原子性夹具报告"
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE title=$1`, title) })

	gen := func(format string) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"task_id":%d,"title":%q,"format":%q}`, task.ID, title, format)
		return fixDo(t, s.reportGenerate, http.MethodPost, "/api/reports/generate", body, "")
	}
	checkNoTemps := func() {
		t.Helper()
		matches, err := filepath.Glob(filepath.Join(s.m.dir, reportArtifactDirRel, ".report-artifact-*.tmp"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) > 0 {
			t.Fatalf("残留临时产物: %v", matches)
		}
	}

	before := fixCountReports(t, s, title)

	// 1) 正常生成：单条 INSERT 带齐产物元数据，原子 rename 后产物可读且 SHA 匹配。
	rec := gen("md")
	if rec.Code != 200 {
		t.Fatalf("生成应 200: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ReportID       int64  `json:"report_id"`
		ArtifactSHA256 string `json:"artifact_sha256"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ReportID <= 0 {
		t.Fatalf("生成响应异常: %s %v", rec.Body.String(), err)
	}
	var gotFormat, gotLocale, gotRel, gotSHA string
	var gotSize int64
	if err := pg.QueryRow(`SELECT format, locale, artifact_path, artifact_size, artifact_sha256 FROM reports WHERE id=$1`, out.ReportID).
		Scan(&gotFormat, &gotLocale, &gotRel, &gotSize, &gotSHA); err != nil {
		t.Fatal(err)
	}
	if gotFormat != "md" || gotLocale != "zh-CN" || gotRel == "" || gotSize <= 0 || gotSHA != out.ArtifactSHA256 {
		t.Fatalf("产物元数据未随报告行一次落库: %q %q %q %d %q", gotFormat, gotLocale, gotRel, gotSize, gotSHA)
	}
	wantName, ok := reportSafeFilename(out.ReportID, "md", "zh-CN")
	if !ok || gotRel != reportArtifactDirRel+"/"+wantName {
		t.Fatalf("产物路径不合规: %q", gotRel)
	}
	data, err := os.ReadFile(filepath.Join(s.m.dir, gotRel))
	if err != nil {
		t.Fatalf("产物文件缺失: %v", err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != gotSHA || int64(len(data)) != gotSize {
		t.Fatal("产物字节与落库元数据不一致")
	}
	checkNoTemps()

	// 2) 提交前写盘失败（artifact 目录被普通文件占位）：不留报告行、不留临时产物。
	if err := os.MkdirAll(filepath.Join(s.m.dir, reportArtifactDirRel), 0o750); err != nil {
		t.Fatal(err)
	}
	// 把 artifacts 目录换成普通文件，触发 MkdirAll 失败（提交前失败路径）。
	artifactDir := filepath.Join(s.m.dir, reportArtifactDirRel)
	backupDir := artifactDir + ".backup"
	if err := os.Rename(artifactDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifactDir, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = gen("md")
	if rec.Code != 500 {
		t.Fatalf("产物目录不可用应 500: %d %s", rec.Code, rec.Body.String())
	}
	if got := fixCountReports(t, s, title); got != before+1 { // 仅保留第 1 次成功生成那一行
		t.Fatalf("失败生成残留报告行: %d -> %d", before+1, got)
	}
	_ = os.Remove(artifactDir)
	if err := os.Rename(backupDir, artifactDir); err != nil {
		t.Fatal(err)
	}
	checkNoTemps()

	// 3) 提交后 rename 失败（目标路径预先被目录占用）：显式删临时文件 + 补偿 DELETE。
	var seqLast int64
	var seqCalled bool
	if err := pg.QueryRow(`SELECT last_value, is_called FROM reports_id_seq`).Scan(&seqLast, &seqCalled); err != nil {
		t.Fatal(err)
	}
	nextID := seqLast
	if seqCalled {
		nextID++
	}
	wantName, ok = reportSafeFilename(nextID, "md", "zh-CN")
	if !ok {
		t.Fatal("产物文件名不合法")
	}
	occupied := filepath.Join(artifactDir, wantName)
	if err := os.Mkdir(occupied, 0o750); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(occupied) }()
	rec = gen("md")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "原子替换报告产物失败") {
		t.Fatalf("rename 失败应 500 且可见: %d %s", rec.Code, rec.Body.String())
	}
	if got := fixCountReports(t, s, title); got != before+1 { // 仅第 1 次成功生成那一行
		t.Fatalf("补偿 DELETE 未生效，残留报告行: %d", got)
	}
	checkNoTemps()
}

// TestReportArtifactMetasScopedToReturnedIDs 钉列表元数据按返回行 ID 查询，
// 不再受「全表最新 200 行」截断影响。
func TestReportArtifactMetasScopedToReturnedIDs(t *testing.T) {
	s, pg := taskHallTestServer(t)
	const oldTitle = "存储器旧行元数据夹具-唯一标题"
	ids := []int64{}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM reports WHERE id = ANY($1::bigint[])`, ids)
	})
	need := 201
	stmt := `INSERT INTO reports (title, content, created_by) VALUES ($1, 'x', 'test') RETURNING id`
	var oldID int64
	for i := 0; i < need; i++ {
		title := fmt.Sprintf("元数据夹具-%03d", i)
		var id int64
		if err := pg.QueryRow(stmt, title).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if i == 0 {
			oldID = id
		}
	}
	// 把最老的一行再往前推时间，并给它非默认产物元数据 ⇒ 落在最新 200 行之外。
	if _, err := pg.Exec(`UPDATE reports SET updated_at='2000-01-01', title=$2,
format='docx', locale='en-US', artifact_path='reports/artifacts/old.docx', artifact_size=123, artifact_sha256='deadbeef'
WHERE id=$1`, oldID, oldTitle); err != nil {
		t.Fatal(err)
	}
	metas, err := loadReportArtifactMetas(pg, []int64{oldID})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := metas[oldID]
	if !ok || m.Format != "docx" || m.Locale != "en-US" || m.ArtifactSize != 123 || m.ArtifactSHA256 != "deadbeef" {
		t.Fatalf("按 ID 查询未命中旧行元数据: %+v %v", metas, ok)
	}
	// 通过 HTTP 列表过滤集同样应拿到该行的真实元数据。
	rec := fixDo(t, s.reportsList, http.MethodGet, "/api/reports?q="+oldTitle, "", "")
	if rec.Code != 200 {
		t.Fatalf("列表应 200: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Reports []reportMetaRow `json:"reports"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Reports) != 1 || list.Reports[0].ID != oldID ||
		list.Reports[0].Format != "docx" || list.Reports[0].Locale != "en-US" {
		t.Fatalf("列表过滤集元数据不一致: %+v", list.Reports)
	}
	if empty, err := loadReportArtifactMetas(pg, nil); err != nil || len(empty) != 0 {
		t.Fatalf("空 ID 集应返回空映射: %v %v", empty, err)
	}
}

// TestReportSettingsLostUpdateAndOrphanLogo 钉公司名长度上限、单条 CASE WHEN UPDATE
// 防 lost update、以及 Logo 写盘成功但 DB 更新失败时的孤儿文件清理。
func TestReportSettingsLostUpdateAndOrphanLogo(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE report_settings SET company_name='', company_name_en='', logo_path='', personnel_json='[]', cvss_version='3.1' WHERE id=1`)
	})
	// 公司名 ≤256 rune。
	longName := strings.Repeat("中", 257)
	if rec := fixDo(t, s.reportSettingsPut, http.MethodPut, "/api/report-settings",
		`{"company_name":"`+longName+`"}`, ""); rec.Code != 400 {
		t.Fatalf("超长公司名应 400: %d %s", rec.Code, rec.Body.String())
	}
	// 两次局部 PUT 不应互相覆盖未提供的列。
	if rec := fixDo(t, s.reportSettingsPut, http.MethodPut, "/api/report-settings",
		`{"company_name":"局部公司"}`, ""); rec.Code != 200 {
		t.Fatalf("局部 PUT 应 200: %d %s", rec.Code, rec.Body.String())
	}
	if rec := fixDo(t, s.reportSettingsPut, http.MethodPut, "/api/report-settings",
		`{"cvss_version":"4.0"}`, ""); rec.Code != 200 {
		t.Fatalf("第二次局部 PUT 应 200: %d %s", rec.Code, rec.Body.String())
	}
	rs, err := loadReportSettings(pg)
	if err != nil || rs.CompanyName != "局部公司" || rs.CVSSVersion != "4.0" {
		t.Fatalf("局部更新互相覆盖（lost update）: %+v %v", rs, err)
	}

	// Logo 上传：DB 不可写时清理刚落盘的孤儿文件。
	payload := []byte("orphan-logo-png-bytes")
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	fw, err := mw.CreateFormFile("file", "orphan.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()
	sum := sha256.Sum256(payload)
	rel := reportLogoDirRel + "/logo-" + hex.EncodeToString(sum[:8]) + ".png"
	abs := filepath.Join(s.m.dir, rel)

	if _, err := pg.Exec(`ALTER TABLE report_settings RENAME TO report_settings_fix_hidden`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pg.Exec(`ALTER TABLE report_settings_fix_hidden RENAME TO report_settings`) }()
	req := httptest.NewRequest(http.MethodPost, "/api/report-settings/logo", bytes.NewReader(form.Bytes()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.reportSettingsLogoUpload(rec, req)
	if rec.Code != 500 {
		t.Fatalf("DB 不可写时上传应 500: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatalf("DB 更新失败后孤儿 Logo 未清理: %s (stat err=%v)", abs, err)
	}
}

// TestRenderReportTemplateSinglePass 钉单次扫描替换：替换值不会被二次展开，
// 结果不受 map 迭代顺序影响。
func TestRenderReportTemplateSinglePass(t *testing.T) {
	vars := map[string]string{"a": "{{b}}", "b": "X", "c": "{{a}}"}
	want := renderReportTemplate("{{a}} {{b}} {{c}}", vars)
	for i := 0; i < 40; i++ {
		if got := renderReportTemplate("{{a}} {{b}} {{c}}", vars); got != want {
			t.Fatalf("模板替换结果不确定: %q vs %q", got, want)
		}
	}
	if want != "{{b}} X {{a}}" {
		t.Fatalf("替换值被二次替换: %q", want)
	}
}
