package db

// AUDIT-INDEX-1：审计计数按 action / tool_name 查询不再全表顺序扫描。

import (
	"context"
	"testing"
)

func TestAuditEventsActionIndexesExist(t *testing.T) {
	d := openTestDB(t)
	defer func() { _ = d.Close() }()
	for _, name := range []string{"idx_audit_events_action_seq", "idx_audit_events_tool_action_seq"} {
		var exists bool
		if err := d.QueryRowContext(context.Background(),
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1)`, name).
			Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Fatalf("缺少审计索引 %s", name)
		}
	}
}
