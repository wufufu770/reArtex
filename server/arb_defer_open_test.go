package server

// ARB-DEFER-OPEN-1：defer_both 保持 open 以累积计数并在阈值后冻结等人。

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestArbiterDeferBothKeepsOpenUntilFrozen(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	task, err := m.CreateTask("arb-defer-open", "defer_both 状态机回归", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	live, ok := m.Task(task.ID)
	if !ok || live == nil {
		t.Fatal("内存句柄缺失")
	}
	a, err := live.Store.AddNode(db.KindIntent, map[string]any{"text": "A"}, 0, "open", "planner", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := live.Store.AddNode(db.KindIntent, map[string]any{"text": "B"}, 0, "open", "planner", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO intent_conflicts(exploration_id,a_node_id,b_node_id,detect_rule,state)
		VALUES ($1,$2,$3,'test-rule','open')`, live.ExpID, a, b); err != nil {
		t.Fatal(err)
	}
	var cid int64
	if err := m.pg.QueryRow(`SELECT id FROM intent_conflicts WHERE exploration_id=$1`, live.ExpID).Scan(&cid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.SetSetting(arbiterDeferKey(cid), "") })

	stateOf := func() string {
		var st string
		if err := m.pg.QueryRow(`SELECT state FROM intent_conflicts WHERE id=$1`, cid).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	for i := 1; i < arbiterDeferLimit; i++ {
		if err := s.resolveIntentConflict(cid, "defer_both", "暂缓"); err != nil {
			t.Fatalf("第 %d 次 defer_both 应成功: %v", i, err)
		}
		if st := stateOf(); st != "open" {
			t.Fatalf("第 %d 次 defer_both 后应保持 open，实际 %s", i, st)
		}
	}
	if err := s.resolveIntentConflict(cid, "defer_both", "暂缓"); err != nil {
		t.Fatalf("第 %d 次 defer_both 应冻结: %v", arbiterDeferLimit, err)
	}
	if st := stateOf(); st != "frozen" {
		t.Fatalf("连续 %d 次 defer_both 应 frozen，实际 %s", arbiterDeferLimit, st)
	}
	if raw, _, _ := m.pg.GetSetting(arbiterDeferKey(cid)); raw != "0" {
		t.Fatalf("冻结后计数应清零，实际 %q", raw)
	}
}
