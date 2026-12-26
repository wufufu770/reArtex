package server

// REPORT-GEN-ERR-1：报告生成的事实数据源读失败必须中止，不落「全 0」半残报告。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReportGenerateAbortsWhenFindingsUnreadable(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	task, err := m.CreateTask("report-gen-err", "报告读取失败测试", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	// 临时移走 findings 表：任务行可读，发现清单不可读 ⇒ 验证中途中止。
	// 用 defer（而非 t.Cleanup）恢复：Go 先跑 defer 再跑 t.Cleanup，而 defer m.Close()
	// 已关闭连接池，若等 Cleanup 再恢复会因池已关而静默失败，污染同包后续用例。
	if _, err := m.pg.Exec(`ALTER TABLE findings RENAME TO findings_reportgen_hidden`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.pg.Exec(`ALTER TABLE findings_reportgen_hidden RENAME TO findings`) }()

	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/reports/generate",
		bytes.NewReader([]byte(`{"task_id":`+task.ID+`}`)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "读取报告发现清单失败") {
		t.Fatalf("发现清单不可读应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}
