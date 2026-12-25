package server

// 报告链审计修复的定向回归（独立隔离库 artex_test_fix_a3）：
// 模板清空回退 / 同名 POST 覆盖 / 非法 JSON 400 / DB 错 500 /
// 产物原子性与补偿清理 / 元数据按 ID 查询 / 设置防 lost update 与孤儿清理 /
// 模板渲染单次扫描。

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/testdb"
	"github.com/Autumn-27/artex/report"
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
	// 同名 POST 默认拒绝静默覆盖（409），显式 overwrite=true 才允许。
	rec = fixDo(t, s.reportTemplatesCreate, http.MethodPost, "/api/report-templates",
		`{"name":"`+tplName+`","description":"同名覆盖","body":"# 新正文"}`, "")
	if rec.Code != 409 {
		t.Fatalf("同名 POST 默认应 409: %d %s", rec.Code, rec.Body.String())
	}
	rec = fixDo(t, s.reportTemplatesCreate, http.MethodPost, "/api/report-templates",
		`{"name":"`+tplName+`","description":"同名覆盖","body":"# 新正文","overwrite":true}`, "")
	if rec.Code != 200 {
		t.Fatalf("显式 overwrite 同名 POST 应 200: %d %s", rec.Code, rec.Body.String())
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

// 独立派生库 artex_test_fix_p0a：只给本文件的 P0 导入/导出用例使用，
// 不污染 server 包共享派生库 artex_test_server，也不与并行 agent 冲突。
// db.DSN() 每进程缓存首个连接串，故全进程只初始化一次Manager，每个用例
// 再各自装配独立工作目录的 Server（测试结束只取消自己的 ctx）。
var (
	fixP0DBOnce sync.Once
	fixP0Mgr    *Manager
	fixP0DB     *db.DB
	fixP0DBErr  error
)

func fixP0IsolatedServer(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	fixP0DBOnce.Do(func() {
		dsn, _, err := testdb.Setup("fix_p0a")
		if err != nil {
			fixP0DBErr = err
			return
		}
		if err := os.Setenv("ARTEX_PG_DSN", dsn); err != nil {
			fixP0DBErr = err
			return
		}
		m, err := NewManager(t.TempDir(), "")
		if err != nil {
			fixP0DBErr = err
			return
		}
		fixP0Mgr, fixP0DB = m, m.pg
	})
	if fixP0DBErr != nil {
		t.Skipf("postgres unavailable (%v) — skipping", fixP0DBErr)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return New(ctx, fixP0Mgr, t.TempDir(), t.TempDir(), t.TempDir()), fixP0DB
}

// P0 #3：reportsImport fd 级 O_NOFOLLOW + 有界读 + fd 控制面复验。
func TestReportsImportTOCTOUAndBoundedRead(t *testing.T) {
	s, pg := fixP0IsolatedServer(t)
	ws := s.m.dir
	if err := os.MkdirAll(filepath.Join(ws, "notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "secrets"), 0o750); err != nil {
		t.Fatal(err)
	}
	// 控制面秘密文件（真实存在但与合法报告同在工作区内）。
	secretFile := filepath.Join(ws, "secrets", "jwt.key")
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET-KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	normal := filepath.Join(ws, "notes", "ok.md")
	if err := os.WriteFile(normal, []byte("# 导入正文"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(ws, "swap.md")
	if err := os.Symlink("notes/ok.md", link); err != nil {
		t.Fatal(err)
	}

	// 1) 普通符号链接（指向工作区内合法报告）仍可导入。
	rec := fixDo(t, s.reportsImport, http.MethodPost, "/api/reports/import", `{"path":"swap.md"}`, "")
	if rec.Code != 200 {
		t.Fatalf("合法导入应 200: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID <= 0 {
		t.Fatalf("导入响应异常: %s %v", rec.Body.String(), err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, created.ID) })

	// 2) EvalSymlinks 后换成指向控制面秘密的符号链接：fd 级 O_NOFOLLOW/实路径复验必须拒绝。
	realAbs, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("secrets/jwt.key", link); err != nil {
		t.Fatal(err)
	}
	rec = fixDo(t, s.reportsImport, http.MethodPost, "/api/reports/import", `{"path":"swap.md"}`, "")
	if rec.Code != 403 && rec.Code != 400 {
		t.Fatalf("换链后不得读取秘密内容: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "TOP-SECRET-KEY") {
		t.Fatal("响应泄露秘密内容")
	}
	// 直接指向秘密链接的导入明确 403。
	rec = fixDo(t, s.reportsImport, http.MethodPost, "/api/reports/import", `{"path":"swap.md"}`, "")
	if rec.Code != 403 {
		t.Fatalf("控制面秘密应 403: %d %s", rec.Code, rec.Body.String())
	}

	// 3) 超过 20MB 的报告在打开 fd 时即拒（有界读，不整文件读入内存）。
	big := filepath.Join(ws, "notes", "big.md")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(20<<20 + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	rec = fixDo(t, s.reportsImport, http.MethodPost, "/api/reports/import", `{"path":"notes/big.md"}`, "")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "20MB") {
		t.Fatalf("超 20MB 应 400: %d %s", rec.Code, rec.Body.String())
	}

	// 4) openReportControlledFile 对符号链接直接失败（O_NOFOLLOW）。
	if _, err := openReportControlledFile(link, 1<<20); err == nil {
		t.Fatal("O_NOFOLLOW 应拒绝符号链接")
	}
	fd, err := openReportControlledFile(realAbs, 1<<20)
	if err != nil {
		t.Fatalf("常规文件应成功打开: %v", err)
	}
	defer fd.Close()
	data, err := io.ReadAll(io.LimitReader(fd, 1<<20+1))
	if err != nil || string(data) != "# 导入正文" {
		t.Fatalf("fd 读内容异常: %q %v", data, err)
	}
}

// P0 #4：导出墙钟 / 随机 map 序消除后，同批输入两次导出逐字节一致。
func TestDeterministicExportsNoWallClock(t *testing.T) {
	at := time.Date(2026, 12, 24, 8, 30, 0, 0, time.UTC)
	rps := []*db.Report{
		{ID: 3, Title: "甲报告", Content: "# 甲\n\n内容甲", CreatedAt: at, UpdatedAt: at},
		{ID: 7, Title: "乙报告", Content: "# 乙\n\n内容乙", CreatedAt: at.Add(-time.Hour), UpdatedAt: at},
	}
	got := reportsCombineDerivedTime(rps)
	if !got.Equal(at) {
		t.Fatalf("合并时间应由输入报告派生: %v vs %v", got, at)
	}
	if !reportsCombineDerivedTime(nil).IsZero() || reportsCombineStamp(time.Time{}) != "00010101-000000" {
		t.Fatal("空事实应返回固定零值")
	}
	if a, b := mergeReportsMarkdown(rps, got), mergeReportsMarkdown(rps, got); a != b {
		t.Fatal("Markdown 合并逐字节不确定")
	}
	docx1, err := mergeReportsDocx(rps, got)
	if err != nil || len(docx1) == 0 {
		t.Fatalf("Docx 合并失败: %v", err)
	}
	docx2, err := mergeReportsDocx(rps, got)
	if err != nil || !bytes.Equal(docx1, docx2) {
		t.Fatalf("Docx 合并逐字节不确定: %v", err)
	}
	// ZIP 成员 Modified 置零、两次导出逐字节一致。
	zipOnce := func() []byte {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/reports/combine", nil)
		(&Server{}).reportsCombineZip(rec, req, rps, reportsCombineReq{}, got)
		return rec.Body.Bytes()
	}
	b1, b2 := zipOnce(), zipOnce()
	if !bytes.Equal(b1, b2) {
		t.Fatal("合并 ZIP 两次导出字节不等")
	}
	assertZipLegalModified(t, b1)
	zr, err := zip.NewReader(bytes.NewReader(b1), int64(len(b1)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range zr.File {
		if !entry.Modified.UTC().Equal(exportZipModified) {
			t.Fatalf("ZIP 成员 %s Modified 非固定合法值: %v", entry.Name, entry.Modified)
		}
	}
	// report.Markdown 无墙钟：由事实节点派生时间，两次渲染字节一致。
	nodes := []*db.Node{{ID: 1, CreatedAt: at}, nil, {ID: 2, CreatedAt: at.Add(2 * time.Hour)}}
	if gotNode := report.GeneratedAtForNodes(nodes); !gotNode.Equal(at.Add(2 * time.Hour)) {
		t.Fatalf("节点派生时间错误: %v", gotNode)
	}
	in := report.Input{Title: "T", Findings: nodes}
	if a, b := report.Markdown(in), report.Markdown(in); a != b || !strings.Contains(a, at.Add(2*time.Hour).Format("2006-01-02 15:04:05")) {
		t.Fatalf("report.Markdown 未由事实派生确定性时间: %q", a)
	}
	// biz_openapi info.version / 文件名日期由输入事实派生。
	g := &db.BizGraphData{Nodes: []*db.BizNode{{ID: 1, UpdatedAt: at}}}
	if v1, v2 := bizOpenAPIVersion(g), bizOpenAPIVersion(g); v1 != v2 || v1 == "" {
		t.Fatalf("bizOpenAPIVersion 不确定: %q vs %q", v1, v2)
	}
	if d := bizOpenAPIDateStamp(g); d != "2026-12-24" {
		t.Fatalf("bizOpenAPIDateStamp 应派生自节点事实: %q", d)
	}
	if d := bizOpenAPIDateStamp(&db.BizGraphData{}); d != "0001-01-01" {
		t.Fatalf("空图日期应为固定零值: %q", d)
	}
}

// P0 #4：诊断包与 veto 导出的内容时间由事实派生、两次一致。
func TestDiagnosticsAndVetoExportDeterministic(t *testing.T) {
	s, _ := fixP0IsolatedServer(t)
	b1, err := s.buildDiagnosticsBundle()
	if err != nil {
		t.Fatalf("诊断包生成失败: %v", err)
	}
	b2, err := s.buildDiagnosticsBundle()
	if err != nil || !bytes.Equal(b1, b2) {
		t.Fatalf("诊断包两次生成字节不等: %v", err)
	}
	assertZipLegalModified(t, b1)
	zr, err := zip.NewReader(bytes.NewReader(b1), int64(len(b1)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range zr.File {
		if !entry.Modified.UTC().Equal(exportZipModified) {
			t.Fatalf("诊断包成员 %s Modified 非固定合法值: %v", entry.Name, entry.Modified)
		}
		if entry.Name == "manifest.json" {
			r, err := entry.Open()
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(r)
			_ = r.Close()
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			if m["generated_at"] != "0001-01-01T00:00:00Z" {
				t.Fatalf("无任务事实时 generated_at 应为固定零值: %v", m["generated_at"])
			}
		}
	}
	// veto identity.json 无墙钟且不硬编码模型名。
	task := &Task{ID: "1", CreatedAt: 1700000000, CompletedAt: 1700000100}
	s.ExportVetoResponses(task)
	ident, err := os.ReadFile(filepath.Join(s.dataDir, "veto", "1", "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var idMap map[string]any
	if err := json.Unmarshal(ident, &idMap); err != nil {
		t.Fatal(err)
	}
	if idMap["exported_at"] != time.Unix(1700000100, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("exported_at 应由终态事实派生: %v", idMap["exported_at"])
	}
	if idMap["model"] != "" || idMap["model_source"] != "caller_optional" {
		t.Fatalf("identity.json 不应硬编码模型名: %v", idMap)
	}
	s.ExportVetoResponsesWithModel(task, "custom-model")
	ident2, err := os.ReadFile(filepath.Join(s.dataDir, "veto", "1", "identity.json"))
	if err != nil || !strings.Contains(string(ident2), `"model": "custom-model"`) {
		t.Fatalf("调用方模型标识未生效: %s %v", ident2, err)
	}
}

// P1-5：编辑已生成报告正文后，旧产物必须失效，下载回落到新 rp.Content。
func TestReportsUpdateInvalidatesArtifact(t *testing.T) {
	s, pg := fixP0IsolatedServer(t)
	oldBody := []byte("OLD-ARTIFACT-CONTENT")
	sum := sha256.Sum256(oldBody)
	oldSHA := hex.EncodeToString(sum[:])
	var id int64
	if err := pg.QueryRow(`INSERT INTO reports (title, content, created_by, format, locale, artifact_path, artifact_size, artifact_sha256)
		VALUES ('产物失效夹具', $1, 'test', 'docx', 'en-US', $2, $3, $4) RETURNING id`,
		"旧正文", "reports/artifacts/placeholder.docx", int64(len(oldBody)), oldSHA).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id) })
	wantName, ok := reportSafeFilename(id, "docx", "en-US")
	if !ok {
		t.Fatal("产物文件名不合规")
	}
	rel := reportArtifactDirRel + "/" + wantName
	if _, err := pg.Exec(`UPDATE reports SET artifact_path=$2 WHERE id=$1`, id, rel); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(s.m.dir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, oldBody, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(abs) })

	idStr := strconv.FormatInt(id, 10)
	// 改标题不动正文：产物应仍有效。
	if rec := fixDo(t, s.reportsUpdate, http.MethodPut, "/api/reports/"+idStr, `{"title":"产物失效夹具-改名"}`, idStr); rec.Code != 200 {
		t.Fatalf("仅改标题应 200: %d %s", rec.Code, rec.Body.String())
	}
	var keptRel string
	if err := pg.QueryRow(`SELECT artifact_path FROM reports WHERE id=$1`, id).Scan(&keptRel); err != nil || keptRel != rel {
		t.Fatalf("仅改标题不应失效产物: %q %v", keptRel, err)
	}

	// 编辑正文：旧产物失效并清理，下载回落到新正文。
	const newContent = "编辑后的新正文-NEW-CONTENT"
	if rec := fixDo(t, s.reportsUpdate, http.MethodPut, "/api/reports/"+idStr, `{"content":"`+newContent+`"}`, idStr); rec.Code != 200 {
		t.Fatalf("编辑正文应 200: %d %s", rec.Code, rec.Body.String())
	}
	var gotPath, gotFormat, gotLocale, gotSHA string
	var gotSize int64
	if err := pg.QueryRow(`SELECT artifact_path, format, locale, artifact_size, artifact_sha256 FROM reports WHERE id=$1`, id).
		Scan(&gotPath, &gotFormat, &gotLocale, &gotSize, &gotSHA); err != nil {
		t.Fatal(err)
	}
	if gotPath != "" || gotSize != 0 || gotSHA != "" || gotFormat != "md" || gotLocale != "zh-CN" {
		t.Fatalf("旧产物未失效: path=%q format=%q locale=%q size=%d sha=%q", gotPath, gotFormat, gotLocale, gotSize, gotSHA)
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Fatalf("旧产物文件未清理: %v", err)
	}
	rec := fixDo(t, s.reportsDownload, http.MethodGet, "/api/reports/"+idStr+"/download", "", idStr)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), newContent) || strings.Contains(rec.Body.String(), "OLD-ARTIFACT-CONTENT") {
		t.Fatalf("编辑后下载仍为旧产物: %d %s", rec.Code, rec.Body.String())
	}
}

// assertZipLegalModified 钉 ZIP DOS 时间戳合法（非 0x0000/0x0000 = 1980-00-00），
// 并用 Python zipfile datetime(*info.date_time) 验证外部工具可解析。
func assertZipLegalModified(t *testing.T, data []byte) {
	t.Helper()
	for i := 0; i+46 <= len(data); i++ {
		if string(data[i:i+4]) == "PK\x01\x02" {
			modTime := binary.LittleEndian.Uint16(data[i+12 : i+14])
			modDate := binary.LittleEndian.Uint16(data[i+14 : i+16])
			// 合法固定 DOS 日期 1980-01-01 = (1<<9)|(1<<5)|1 = 0x0021；
			// date=0x0000（1980-00-00）会让 Python datetime(*date_time) 抛 ValueError。
			// 时间 00:00:00 = 0x0000 合法，不做非零要求。
			if modDate != 0x0021 {
				t.Fatalf("ZIP 中央目录含非法 DOS 日期 date=%#x time=%#x", modDate, modTime)
			}
		}
	}
	if _, err := exec.LookPath("python3"); err == nil {
		cmd := exec.Command("python3", "-c",
			`import datetime, io, sys, zipfile; z=zipfile.ZipFile(io.BytesIO(sys.stdin.buffer.read())); [datetime.datetime(*i.date_time) for i in z.infolist()]`)
		cmd.Stdin = bytes.NewReader(data)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Python zipfile 解析失败: %v %s", err, out)
		}
	}
}
