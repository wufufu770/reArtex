package db

// F-07（0.15.182）db 层回归：报告归档生命周期 / 列表搜索筛选 / 模板 CRUD。

import (
	"strings"
	"testing"
	"time"
)

func TestReportArchiveLifecycle(t *testing.T) {
	d, _, _ := testSetup(t)
	id, err := d.CreateReport("归档生命周期", "", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.DeleteReport(id) })

	// 默认列表含未归档报告。
	items, err := d.ListReports(200, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reportIDsContain(items, id) {
		t.Fatal("未归档报告应在默认列表")
	}

	// 归档：默认列表不见，归档视图可见，GetReport 带 archived_at。
	if ok, err := d.ArchiveReport(id, true); err != nil || !ok {
		t.Fatalf("归档失败: %v %v", ok, err)
	}
	items, _ = d.ListReports(200, "")
	if reportIDsContain(items, id) {
		t.Fatal("已归档报告不应出现在默认列表")
	}
	archived, err := d.ListReportsFiltered(200, ListReportsOpts{Archived: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reportIDsContain(archived, id) {
		t.Fatal("归档视图应可见")
	}
	rp, err := d.GetReport(id)
	if err != nil || rp == nil {
		t.Fatalf("GetReport: %v", err)
	}
	if rp.ArchivedAt == nil {
		t.Fatal("archived_at 应非空")
	}

	// 还原：回到默认列表，archived_at 清空。
	if ok, err := d.ArchiveReport(id, false); err != nil || !ok {
		t.Fatalf("还原失败: %v %v", ok, err)
	}
	items, _ = d.ListReports(200, "")
	if !reportIDsContain(items, id) {
		t.Fatal("还原后应回到默认列表")
	}
	rp, _ = d.GetReport(id)
	if rp.ArchivedAt != nil {
		t.Fatal("还原后 archived_at 应为空")
	}
	// 不存在的报告归档 → false。
	if ok, err := d.ArchiveReport(999999999, true); err != nil || ok {
		t.Fatalf("不存在的报告应 (false,nil): %v %v", ok, err)
	}
}

func reportIDsContain(items []ReportMeta, id int64) bool {
	for _, m := range items {
		if m.ID == id {
			return true
		}
	}
	return false
}

func TestListReportsFiltered(t *testing.T) {
	d, _, _ := testSetup(t)
	idTagged, _ := d.CreateReport("季度渗透报告", "正文含 关键词针", "", nil, "", "reartex:report,quarterly")
	idPlain, _ := d.CreateReport("手工笔记", "自由正文", "", nil, "", "")
	t.Cleanup(func() { _, _ = d.DeleteReport(idTagged); _, _ = d.DeleteReport(idPlain) })

	// 标签过滤。
	items, err := d.ListReportsFiltered(200, ListReportsOpts{Tag: "quarterly"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != idTagged {
		t.Fatalf("标签过滤应只中 tagged: %+v", items)
	}
	// q 命中标题（不区分大小写由 ILIKE 承担）。
	items, _ = d.ListReportsFiltered(200, ListReportsOpts{Q: "季度"})
	if len(items) != 1 || items[0].ID != idTagged {
		t.Fatalf("q 标题命中: %+v", items)
	}
	// q 命中正文。
	items, _ = d.ListReportsFiltered(200, ListReportsOpts{Q: "关键词针"})
	if len(items) != 1 || items[0].ID != idTagged {
		t.Fatalf("q 正文命中: %+v", items)
	}
	// 未来日期范围 = 双双排除。
	items, _ = d.ListReportsFiltered(200, ListReportsOpts{DateFrom: time.Now().AddDate(1, 0, 0)})
	if len(items) != 0 {
		t.Fatalf("未来范围应为空: %+v", items)
	}
	// 今天的范围应两份都在（created_at 今日）。
	now := time.Now()
	items, _ = d.ListReportsFiltered(200, ListReportsOpts{
		DateFrom: now.AddDate(0, 0, -1), DateTo: now.AddDate(0, 0, 1),
	})
	if !reportIDsContain(items, idTagged) || !reportIDsContain(items, idPlain) {
		t.Fatalf("今日范围应两份都在: %+v", items)
	}
}

func TestReportTemplatesCRUD(t *testing.T) {
	d, _, _ := testSetup(t)
	// name/body 必填。
	if _, err := d.CreateReportTemplate("", "", "body", ""); err == nil {
		t.Fatal("空名应拒绝")
	}
	if _, err := d.CreateReportTemplate("t1", "", "  ", ""); err == nil {
		t.Fatal("空正文应拒绝")
	}
	id, err := d.CreateReportTemplate("渗透周报", "周报模板", "# {{title}}\n\n目标：{{goal}}\n发现 {{findings_count}} 条", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.DeleteReportTemplate(id) })

	// 同名创建 = 覆盖更新（UNIQUE(name) ON CONFLICT 语义）。
	id2, err := d.CreateReportTemplate("渗透周报", "改过的描述", "# 新正文 {{title}}", "")
	if err != nil || id2 != id {
		t.Fatalf("同名应覆盖同一行: id=%d id2=%d err=%v", id, id2, err)
	}
	got, err := d.GetReportTemplate(id)
	if err != nil || got == nil {
		t.Fatalf("GetReportTemplate: %v", err)
	}
	if !strings.Contains(got.Body, "新正文") || got.Description != "改过的描述" {
		t.Fatalf("覆盖更新未生效: %+v", got)
	}

	// 更新（部分字段）。
	newBody := "# {{title}} v2"
	if ok, err := d.UpdateReportTemplate(id, nil, nil, &newBody); err != nil || !ok {
		t.Fatalf("更新失败: %v %v", ok, err)
	}
	got, _ = d.GetReportTemplate(id)
	if got.Body != newBody {
		t.Fatalf("body 未更新: %q", got.Body)
	}
	// 空正文更新拒绝。
	empty := "  "
	if _, err := d.UpdateReportTemplate(id, nil, nil, &empty); err == nil {
		t.Fatal("空正文更新应拒绝")
	}

	// 列表与删除。
	items, err := d.ListReportTemplates()
	if err != nil || len(items) == 0 {
		t.Fatalf("列表: %v %d", err, len(items))
	}
	if ok, err := d.DeleteReportTemplate(id); err != nil || !ok {
		t.Fatalf("删除: %v %v", ok, err)
	}
	got, _ = d.GetReportTemplate(id)
	if got != nil {
		t.Fatal("删除后应不存在")
	}
}
