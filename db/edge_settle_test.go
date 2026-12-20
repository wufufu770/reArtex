package db

import (
	"encoding/json"
	"testing"
)

// TestEdgeSettleByIntentIdempotentAndOwnership 钉住 0.18.83 格点结算原语的
// 幂等与归属语义（EDGE-1）：
//   - 同一 (intent_id, intent_attempts, terminal_state) 重复调用 no-op：
//     不重写带 ts 的 criterion_state（xmin 不变），confirmed 不被 disproven 覆盖；
//   - done 落定后的终态格点不被后来的非 done 结算重开；
//   - 非 done 重放不会把重投后属于新尝试的 dispatched 格点误重开；
//   - 被另一在飞意图（open/running/paused）占用的格点不被旧意图结算改行
//     （旧 ReopenEdgeCell 只看 state='dispatched' 的归属缺口）。
func TestEdgeSettleByIntentIdempotentAndOwnership(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	if err := d.EnsureEdgeSchema(); err != nil {
		t.Fatal(err)
	}

	task, err := d.CreateTask("edge settle 幂等与归属", "验证格点结算原语", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.DeleteTask(task.ID) }()
	es := d.Exploration(task.ExplorationID)

	newIntent := func(summary, cell, state string) int64 {
		t.Helper()
		id, err := es.AddNode("intent", map[string]any{
			"summary": summary, "edge_cell": cell, "predicted_vulnclass": "info_disclosure",
		}, 0, state, "edge", nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	cellOf := func(cellID string) *EdgeCell {
		t.Helper()
		cells, err := d.ListEdgeCells(task.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cells {
			if c.CellID == cellID {
				return c
			}
		}
		t.Fatalf("格点 %s 不存在", cellID)
		return nil
	}
	xminOf := func(cellID string) string {
		t.Helper()
		var xmin string
		if err := d.QueryRow(`SELECT xmin::text FROM edge_cells WHERE task_id=$1 AND cell_id=$2`,
			task.ID, cellID).Scan(&xmin); err != nil {
			t.Fatal(err)
		}
		return xmin
	}
	settle := func(cellID string, intentID int64, attempts int, outcome, verdict string, ts int) (bool, error) {
		return d.SettleEdgeCellByIntent(EdgeCellSettlement{
			TaskID: task.ID, CellID: cellID, IntentID: intentID, IntentAttempts: attempts,
			Outcome: outcome, Verdict: verdict,
			Criterion: map[string]any{"intent_id": intentID, "outcome": outcome, "ts": ts},
		})
	}
	hasMarker := func(c *EdgeCell, intentID int64, attempts int, outcome string) bool {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(c.CriterionState, &m); err != nil {
			t.Fatalf("解 criterion_state: %v (%s)", err, c.CriterionState)
		}
		return m["settled_intent_id"] == float64(intentID) &&
			m["settled_attempt"] == float64(attempts) &&
			m["settled_outcome"] == outcome
	}

	// ① done + confirmed：首次写 confirmed 与幂等键；重复同 key 不重写。
	if err := d.UpsertEdgeCell(task.ID, "cell:1", "m", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RecordEdgeDispatch(task.ID, "cell:1"); err != nil {
		t.Fatal(err)
	}
	intentA := newIntent("A done", "cell:1", "done")
	changed, err := settle("cell:1", intentA, 0, "done", EdgeCellConfirmed, 111)
	if err != nil || !changed {
		t.Fatalf("首次 done confirmed 应改行: changed=%v err=%v", changed, err)
	}
	c := cellOf("cell:1")
	if c.State != EdgeCellConfirmed || !hasMarker(c, intentA, 0, "done") {
		t.Fatalf("done confirmed 落点不对: state=%s cs=%s", c.State, c.CriterionState)
	}
	raw1, xmin1 := string(c.CriterionState), xminOf("cell:1")

	changed, err = settle("cell:1", intentA, 0, "done", EdgeCellConfirmed, 222)
	if err != nil || changed {
		t.Fatalf("同 key 重复 done 应 no-op: changed=%v err=%v", changed, err)
	}
	c = cellOf("cell:1")
	if c.State != EdgeCellConfirmed || string(c.CriterionState) != raw1 || xminOf("cell:1") != xmin1 {
		t.Fatalf("同 key 重复不得重写判据/状态: state=%s cs=%s xmin=%s", c.State, c.CriterionState, xminOf("cell:1"))
	}

	// ts 哨兵：把 ts 改成一个旧值后再重放同 key，若实现重新写 ts 必会覆盖哨兵。
	if _, err := d.Exec(`UPDATE edge_cells SET criterion_state = jsonb_set(criterion_state, '{ts}', '12345'::jsonb)
WHERE task_id=$1 AND cell_id=$2`, task.ID, "cell:1"); err != nil {
		t.Fatal(err)
	}
	rawSentinel, xminSentinel := string(cellOf("cell:1").CriterionState), xminOf("cell:1")
	changed, err = settle("cell:1", intentA, 0, "done", EdgeCellConfirmed, 999)
	if err != nil || changed {
		t.Fatalf("哨兵后再重放应 no-op: changed=%v err=%v", changed, err)
	}
	c = cellOf("cell:1")
	if string(c.CriterionState) != rawSentinel || xminOf("cell:1") != xminSentinel {
		t.Fatalf("重放不得重写带 ts 的 criterion_state: got=%s", c.CriterionState)
	}
	var sentinel map[string]any
	_ = json.Unmarshal(c.CriterionState, &sentinel)
	if sentinel["ts"] != float64(12345) {
		t.Fatalf("ts 哨兵被覆盖: ts=%v", sentinel["ts"])
	}

	// ② 另一意图的 disproven 不得把 confirmed 覆盖成 disproven。
	intentB := newIntent("B done 未兑现", "cell:1", "done")
	changed, err = settle("cell:1", intentB, 0, "done", EdgeCellDisproven, 333)
	if err != nil || changed {
		t.Fatalf("已 confirmed 格点不得被 disproven 覆盖: changed=%v err=%v", changed, err)
	}
	c = cellOf("cell:1")
	if c.State != EdgeCellConfirmed || string(c.CriterionState) != rawSentinel {
		t.Fatalf("confirmed 被覆盖: state=%s cs=%s", c.State, c.CriterionState)
	}

	// ③ 非 done 结算不得重开已终态（confirmed）格点。
	intentC := newIntent("C exhausted", "cell:1", "exhausted")
	changed, err = settle("cell:1", intentC, 0, "exhausted", "", 444)
	if err != nil || changed {
		t.Fatalf("非 done 不得改已 confirmed 格点: changed=%v err=%v", changed, err)
	}
	if c = cellOf("cell:1"); c.State != EdgeCellConfirmed || string(c.CriterionState) != rawSentinel {
		t.Fatalf("已终态格点被重开/改写: state=%s cs=%s", c.State, c.CriterionState)
	}

	// ④ 非 done 重复调用不重写判据；重投后同一旧 key 的重放不重开新尝试的格点。
	if err := d.UpsertEdgeCell(task.ID, "cell:2", "m", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RecordEdgeDispatch(task.ID, "cell:2"); err != nil {
		t.Fatal(err)
	}
	intentD := newIntent("D exhausted", "cell:2", "exhausted")
	changed, err = settle("cell:2", intentD, 0, "exhausted", "", 555)
	if err != nil || !changed {
		t.Fatalf("exhausted 首次应把 dispatched 放回 open: changed=%v err=%v", changed, err)
	}
	c = cellOf("cell:2")
	if c.State != EdgeCellOpen || !hasMarker(c, intentD, 0, "exhausted") {
		t.Fatalf("exhausted 落点不对: state=%s cs=%s", c.State, c.CriterionState)
	}
	rawD, xminD := string(c.CriterionState), xminOf("cell:2")
	changed, err = settle("cell:2", intentD, 0, "exhausted", "", 556)
	if err != nil || changed {
		t.Fatalf("非 done 同 key 重放应 no-op: changed=%v err=%v", changed, err)
	}
	if c = cellOf("cell:2"); string(c.CriterionState) != rawD || xminOf("cell:2") != xminD || c.State != EdgeCellOpen {
		t.Fatalf("非 done 重复不得重写: state=%s cs=%s", c.State, c.CriterionState)
	}
	if _, err := d.RecordEdgeDispatch(task.ID, "cell:2"); err != nil {
		t.Fatal(err)
	}
	rawRe, xminRe := string(cellOf("cell:2").CriterionState), xminOf("cell:2")
	changed, err = settle("cell:2", intentD, 0, "exhausted", "", 557)
	if err != nil || changed {
		t.Fatalf("重投后旧 key 重放应 no-op: changed=%v err=%v", changed, err)
	}
	c = cellOf("cell:2")
	if c.State != EdgeCellDispatched || string(c.CriterionState) != rawRe || xminOf("cell:2") != xminRe {
		t.Fatalf("旧意图重放不得重开新尝试的 dispatched 格点: state=%s cs=%s", c.State, c.CriterionState)
	}
	// 新意图的 exhausted 才允许重开。
	intentE := newIntent("E exhausted", "cell:2", "exhausted")
	changed, err = settle("cell:2", intentE, 0, "exhausted", "", 558)
	if err != nil || !changed {
		t.Fatalf("新意图 exhausted 应重开 dispatched: changed=%v err=%v", changed, err)
	}
	if c = cellOf("cell:2"); c.State != EdgeCellOpen || !hasMarker(c, intentE, 0, "exhausted") {
		t.Fatalf("新意图 exhausted 落点不对: state=%s cs=%s", c.State, c.CriterionState)
	}

	// ⑤ 归属守卫：被另一在飞意图占用的格点，旧意图结算不得重开/抢写。
	if err := d.UpsertEdgeCell(task.ID, "cell:3", "m", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RecordEdgeDispatch(task.ID, "cell:3"); err != nil {
		t.Fatal(err)
	}
	intentOld := newIntent("old exhausted", "cell:3", "exhausted")
	owner := newIntent("owner running", "cell:3", "running")
	raw3, xmin3 := string(cellOf("cell:3").CriterionState), xminOf("cell:3")
	changed, err = settle("cell:3", intentOld, 0, "exhausted", "", 559)
	if err != nil || changed {
		t.Fatalf("被在飞意图占用的格点不得被旧意图重开: changed=%v err=%v", changed, err)
	}
	c = cellOf("cell:3")
	if c.State != EdgeCellDispatched || string(c.CriterionState) != raw3 || xminOf("cell:3") != xmin3 {
		t.Fatalf("归属守卫失效: state=%s cs=%s", c.State, c.CriterionState)
	}
	if err := es.SetIntentState(owner, "exhausted"); err != nil {
		t.Fatal(err)
	}
	changed, err = settle("cell:3", intentOld, 0, "exhausted", "", 560)
	if err != nil || !changed {
		t.Fatalf("在飞意图落定后旧意图结算应可重开: changed=%v err=%v", changed, err)
	}
	if c = cellOf("cell:3"); c.State != EdgeCellOpen || !hasMarker(c, intentOld, 0, "exhausted") {
		t.Fatalf("归属解除后落点不对: state=%s cs=%s", c.State, c.CriterionState)
	}
}
