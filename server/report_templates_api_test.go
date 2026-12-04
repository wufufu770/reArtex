package server

// F-07（0.15.182）server 面：归档端点 / 模板 CRUD 路由 / 生成初稿按模板渲染与回退。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestReportsArchiveEndpoints(t *testing.T) {
	s, pg := taskHallTestServer(t)
	id, err := pg.CreateReport("归档端点夹具", "正文", "operator", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id) })

	pathID := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/reports/x/archive", nil)
		req.SetPathValue("id", strconv.FormatInt(id, 10))
		rec := httptest.NewRecorder()
		s.reportsArchive(rec, req)
		return rec
	}

	rec := pathID(http.MethodPost)
	if rec.Code != http.StatusOK {
		t.Fatalf("归档应 200: %d %s", rec.Code, rec.Body.String())
	}
	// 默认列表不含，归档视图含。
	items, _ := pg.ListReports(200, "")
	if reportMetaContains(items, id) {
		t.Fatal("归档后默认列表不应含")
	}
	arch, _ := pg.ListReportsFiltered(200, db.ListReportsOpts{Archived: true})
	if !reportMetaContains(arch, id) {
		t.Fatal("归档视图应含")
	}
	// 还原。
	rec = pathID(http.MethodDelete)
	if rec.Code != http.StatusOK {
		t.Fatalf("还原应 200: %d", rec.Code)
	}
	items, _ = pg.ListReports(200, "")
	if !reportMetaContains(items, id) {
		t.Fatal("还原后默认列表应含")
	}
	// 不存在的 id → 404。
	req := httptest.NewRequest(http.MethodPost, "/api/reports/999999999/archive", nil)
	req.SetPathValue("id", "999999999")
	rec = httptest.NewRecorder()
	s.reportsArchive(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("404: %d", rec.Code)
	}
}

func reportMetaContains(items []db.ReportMeta, id int64) bool {
	for _, m := range items {
		if m.ID == id {
			return true
		}
	}
	return false
}

func TestReportGenerateWithTemplate(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task, err := pg.CreateTask("模板生成夹具", "拿下目标 x", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	var fid int64
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker, status)
VALUES ($1,'sqli','注入','critical','摘要','证据','work#1','pending') RETURNING id`,
		task.ID).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, fid) })

	tplID, err := pg.CreateReportTemplate("夹具模板", "", "# {{title}}\n\n目标 {{goal}}\n\n严重度 {{severity_counts}}\n\n{{findings}}\n\n未知占位 {{nope}} 保留", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM report_templates WHERE id=$1`, tplID) })

	gen := func(body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/reports/generate", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.reportGenerate(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("generate 应 200: %d %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	getReport := func(id int64) string {
		t.Helper()
		rp, err := pg.GetReport(id)
		if err != nil || rp == nil {
			t.Fatalf("GetReport: %v", err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id) })
		return rp.Content
	}

	// 模板路径：正文来自模板，变量已替换，未知占位保留（fail-visible）。
	out := gen(`{"task_id":` + strconv.FormatInt(task.ID, 10) + `,"title":"模板生成夹具测试报告","template_id":` + strconv.FormatInt(tplID, 10) + `}`)
	if out["template_rendered"] != true {
		t.Fatalf("应 template_rendered=true: %v", out)
	}
	content := getReport(int64(out["report_id"].(float64)))
	// 发现清单行渲染 DB id（共享测试库 id 随累计增长，期望值必须动态取 fixture id）。
	wantRow := "#" + strconv.FormatInt(fid, 10) + " | sqli"
	for _, want := range []string{"# 模板生成夹具测试报告", "拿下目标 x", "critical 1", wantRow, "{{nope}} 保留"} {
		if !strings.Contains(content, want) {
			t.Fatalf("模板正文缺 %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "{{title}}") || strings.Contains(content, "{{findings}}") {
		t.Fatal("已知占位应已替换")
	}

	// 回退路径：模板不存在 → 默认拼装，template_rendered=false。
	out = gen(`{"task_id":` + strconv.FormatInt(task.ID, 10) + `,"template_id":999999999}`)
	if out["template_rendered"] != false {
		t.Fatalf("回退应 template_rendered=false: %v", out)
	}
	content = getReport(int64(out["report_id"].(float64)))
	if !strings.Contains(content, "执行概览") || !strings.Contains(content, "发现清单") {
		t.Fatal("回退应产默认拼装")
	}
}

func TestRenderReportTemplateKeepsUnknown(t *testing.T) {
	// 未提供的变量保留原样（fail-visible），已提供的整体替换。
	got := renderReportTemplate("{{a}} {{b}}", map[string]string{"a": "1"})
	if got != "1 {{b}}" {
		t.Fatalf("占位替换: %q", got)
	}
}
