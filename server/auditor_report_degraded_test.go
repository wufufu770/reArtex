package server

// AUDIT-REPORT-DEGRADED-1：终态操作审计摘要读失败不得播报「硬拦 0 条 / blocked 0」。

import (
	"strings"
	"testing"
)

func TestAuditSummaryMarksDegradedOnSQLError(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	created, err := m.CreateTask("audit-degraded", "审计摘要降级测试", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(created.ID, DeleteTaskOptions{}) }()
	live, ok := m.Task(created.ID)
	if !ok || live == nil {
		t.Fatal("内存句柄缺失")
	}

	if _, err := m.pg.Exec(`ALTER TABLE sod_decisions RENAME TO sod_decisions_audit_hidden`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`ALTER TABLE sod_decisions_audit_hidden RENAME TO sod_decisions`) })

	s.emitAuditSummary(live)
	var summary string
	if err := m.pg.QueryRow(`SELECT summary FROM activity WHERE exploration_id=$1 AND worker='system' AND kind='text' ORDER BY id DESC LIMIT 1`,
		live.ExpID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "数据读取降级") || strings.Contains(summary, "硬拦 0 条") {
		t.Fatalf("读失败摘要必须标记降级且不含伪 0 数值: %s", summary)
	}
}
