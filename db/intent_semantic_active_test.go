package db

import (
	"testing"
)

// TestListActiveIntentSummaries pins 0.18.57 planner 同语义闸的候选查询：
// 只按 exploration_id / kind='intent' / state IN (open,running,paused) 取行，
// 返回 id + 原始摘要 + 状态；不在 SQL 里做 lower()/regexp_replace/ILIKE，
// 归一化比对完全留给调用方 Go 侧 NormalizeIntentSummary。
func TestListActiveIntentSummaries(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	expID, err := d.CreateExploration("intent-active-summaries", "goal")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM explorations WHERE id=$1", expID)
	s := d.Exploration(expID)

	// 非 intent 节点不应出现在候选里。
	if _, err := s.AddGoal(map[string]any{"text": "lead-open"}, "human"); err != nil {
		t.Fatal(err)
	}

	type wantRow struct {
		id      int64
		summary string
		state   string
	}
	var want []wantRow
	add := func(summary, state string) {
		t.Helper()
		id, err := s.AddIntent(map[string]any{"summary": summary}, 5, nil, "planner")
		if err != nil {
			t.Fatalf("add intent %q: %v", summary, err)
		}
		if state != "open" {
			if err := s.SetNodeState(id, state); err != nil {
				t.Fatalf("set state %s: %v", state, err)
			}
		}
	}
	// 混合大小写与全角空格：原样返回，证明 SQL 不做归一化。
	add("Test\u3000SQL  Injection", "open")
	add("Running Lead", "running")
	add("Paused Lead", "paused")
	add("Done Lead", "done")
	add("Stopped Lead", "stopped")
	add("Deleted Lead", "deleted")
	add("Blocked Lead", "blocked")

	// 记录 id：按插入顺序取回（goal 在前不影响 intent 排序）。
	rows, err := d.Query("SELECT id, payload->>'summary', state FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent' ORDER BY id", expID)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]wantRow{}
	for rows.Next() {
		var r wantRow
		if err := rows.Scan(&r.id, &r.summary, &r.state); err != nil {
			t.Fatal(err)
		}
		all[r.summary] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, summary := range []string{"Test\u3000SQL  Injection", "Running Lead", "Paused Lead"} {
		want = append(want, all[summary])
	}

	got, err := s.ListActiveIntentSummaries()
	if err != nil {
		t.Fatalf("ListActiveIntentSummaries: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("候选数 = %d, want %d（仅 open/running/paused）: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].ID != want[i].id || got[i].Summary != want[i].summary || got[i].State != want[i].state {
			t.Fatalf("第 %d 条 = %+v, want %+v", i, got[i], want[i])
		}
	}
	// 原始摘要保持原样（大小写与 U+3000 未被 SQL 折叠）。
	if got[0].Summary != "Test\u3000SQL  Injection" || got[0].State != "open" {
		t.Fatalf("open 候选原始摘要/状态被改写: %+v", got[0])
	}

	// 状态迁移：paused → done 后从候选中消失；done → running 后重新出现。
	if err := s.SetNodeState(want[2].id, "done"); err != nil {
		t.Fatal(err)
	}
	got, err = s.ListActiveIntentSummaries()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("paused→done 后候选数 = %d, want 2", len(got))
	}
	if err := s.SetNodeState(want[0].id, "paused"); err != nil {
		t.Fatal(err)
	}
	got, err = s.ListActiveIntentSummaries()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].State != "paused" {
		t.Fatalf("open→paused 后仍应在候选里且 state=paused: %+v", got)
	}
}
