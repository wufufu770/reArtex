package server

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

func edgeSettleCellOf(t *testing.T, pg *db.DB, taskID int64, cellID string) *db.EdgeCell {
	t.Helper()
	cells, err := pg.ListEdgeCells(taskID)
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

func edgeSettleXmin(t *testing.T, pg *db.DB, taskID int64, cellID string) string {
	t.Helper()
	var xmin string
	if err := pg.QueryRow(`SELECT xmin::text FROM edge_cells WHERE task_id=$1 AND cell_id=$2`,
		taskID, cellID).Scan(&xmin); err != nil {
		t.Fatal(err)
	}
	return xmin
}

// TestEdgeSettleIdempotentServerSide 钉住 0.18.83 settleEdgeCellOnIntentDone
// 的幂等与归属语义：
//   - 同一 (intent_id, intent_attempts, terminal_state) 重复调用不改行
//     （xmin/判据不变，ts 哨兵不被覆盖）；
//   - confirmed 不被后来的 disproven 覆盖，也不被非 done 结算重开；
//   - 非 done 重放不重开重投后属于新尝试的 dispatched 格点；
//   - 被另一在飞意图占用的格点不被旧意图结算重开。
func TestEdgeSettleIdempotentServerSide(t *testing.T) {
	s, _ := taskHallTestServer(t)
	task := drainTestTask(t, s, "edge 结算幂等")
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	pg := s.m.pg
	for _, cell := range []string{"idem:a", "idem:b", "idem:c"} {
		if err := pg.UpsertEdgeCell(taskID, cell, "reverse-negative", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if _, err := pg.RecordEdgeDispatch(taskID, cell); err != nil {
			t.Fatal(err)
		}
	}
	addIntent := func(summary, cell, state string) int64 {
		t.Helper()
		id, err := task.Store.AddNode("intent", map[string]any{
			"summary": summary, "edge_cell": cell, "predicted_vulnclass": "info_disclosure",
		}, 0, state, "edge", nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// ① done + 兑现 ⇒ confirmed；重复同 key 不重写；别人的 disproven / 非 done
	//    不得覆盖或重开 confirmed。
	iA := addIntent("幂等假设 A", "idem:a", "done")
	fid, err := task.Store.AddNode("finding", map[string]any{"name": "命中预测", "vulnclass": "info_disclosure"}, 0, "pending", "edge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Store.Link(iA, "yields", fid); err != nil {
		t.Fatal(err)
	}
	s.engine.settleEdgeCellOnIntentDone(task, iA, "done")
	c := edgeSettleCellOf(t, pg, taskID, "idem:a")
	if c.State != db.EdgeCellConfirmed {
		t.Fatalf("done 兑现应 confirmed, got %s", c.State)
	}
	raw1, xmin1 := string(c.CriterionState), edgeSettleXmin(t, pg, taskID, "idem:a")

	s.engine.settleEdgeCellOnIntentDone(task, iA, "done")
	c = edgeSettleCellOf(t, pg, taskID, "idem:a")
	if c.State != db.EdgeCellConfirmed || string(c.CriterionState) != raw1 ||
		edgeSettleXmin(t, pg, taskID, "idem:a") != xmin1 {
		t.Fatalf("同 key 重复不得重写: state=%s cs=%s", c.State, c.CriterionState)
	}

	if _, err := pg.Exec(`UPDATE edge_cells SET criterion_state = jsonb_set(criterion_state, '{ts}', '12345'::jsonb)
WHERE task_id=$1 AND cell_id=$2`, taskID, "idem:a"); err != nil {
		t.Fatal(err)
	}
	rawSentinel := string(edgeSettleCellOf(t, pg, taskID, "idem:a").CriterionState)
	xminSentinel := edgeSettleXmin(t, pg, taskID, "idem:a")
	s.engine.settleEdgeCellOnIntentDone(task, iA, "done")
	c = edgeSettleCellOf(t, pg, taskID, "idem:a")
	if string(c.CriterionState) != rawSentinel || edgeSettleXmin(t, pg, taskID, "idem:a") != xminSentinel {
		t.Fatalf("重放不得重写带 ts 的 criterion_state: %s", c.CriterionState)
	}
	var sentinel map[string]any
	if err := json.Unmarshal(c.CriterionState, &sentinel); err != nil {
		t.Fatal(err)
	}
	if sentinel["ts"] != float64(12345) {
		t.Fatalf("ts 哨兵被覆盖: %v", sentinel["ts"])
	}

	iDisprove := addIntent("不兑现假设", "idem:a", "done")
	s.engine.settleEdgeCellOnIntentDone(task, iDisprove, "done")
	if c = edgeSettleCellOf(t, pg, taskID, "idem:a"); c.State != db.EdgeCellConfirmed ||
		string(c.CriterionState) != rawSentinel {
		t.Fatalf("confirmed 不得被 disproven 覆盖: state=%s cs=%s", c.State, c.CriterionState)
	}
	iStop := addIntent("停止假设", "idem:a", "exhausted")
	s.engine.settleEdgeCellOnIntentDone(task, iStop, "exhausted")
	if c = edgeSettleCellOf(t, pg, taskID, "idem:a"); c.State != db.EdgeCellConfirmed ||
		string(c.CriterionState) != rawSentinel {
		t.Fatalf("非 done 不得重开 confirmed: state=%s cs=%s", c.State, c.CriterionState)
	}

	// ② 非 done 幂等 + 重投后旧 key 重放不重开新尝试格点。
	iB := addIntent("重开假设 B", "idem:b", "exhausted")
	s.engine.settleEdgeCellOnIntentDone(task, iB, "exhausted")
	c = edgeSettleCellOf(t, pg, taskID, "idem:b")
	if c.State != db.EdgeCellOpen {
		t.Fatalf("exhausted 应回 open, got %s", c.State)
	}
	rawB, xminB := string(c.CriterionState), edgeSettleXmin(t, pg, taskID, "idem:b")
	s.engine.settleEdgeCellOnIntentDone(task, iB, "exhausted")
	c = edgeSettleCellOf(t, pg, taskID, "idem:b")
	if c.State != db.EdgeCellOpen || string(c.CriterionState) != rawB ||
		edgeSettleXmin(t, pg, taskID, "idem:b") != xminB {
		t.Fatalf("非 done 同 key 重复应 no-op: state=%s cs=%s", c.State, c.CriterionState)
	}
	if _, err := pg.RecordEdgeDispatch(taskID, "idem:b"); err != nil {
		t.Fatal(err)
	}
	rawRe := string(edgeSettleCellOf(t, pg, taskID, "idem:b").CriterionState)
	xminRe := edgeSettleXmin(t, pg, taskID, "idem:b")
	s.engine.settleEdgeCellOnIntentDone(task, iB, "exhausted")
	c = edgeSettleCellOf(t, pg, taskID, "idem:b")
	if c.State != db.EdgeCellDispatched || string(c.CriterionState) != rawRe ||
		edgeSettleXmin(t, pg, taskID, "idem:b") != xminRe {
		t.Fatalf("旧意图重放不得重开新尝试格点: state=%s cs=%s", c.State, c.CriterionState)
	}
	iB2 := addIntent("重开假设 B2", "idem:b", "exhausted")
	s.engine.settleEdgeCellOnIntentDone(task, iB2, "exhausted")
	if c = edgeSettleCellOf(t, pg, taskID, "idem:b"); c.State != db.EdgeCellOpen {
		t.Fatalf("新意图 exhausted 应重开: state=%s", c.State)
	}

	// ③ 归属守卫：被另一在飞意图占用的格点，旧意图结算不生效。
	iOld := addIntent("旧意图", "idem:c", "exhausted")
	iOwner := addIntent("在飞主人", "idem:c", "running")
	rawC := string(edgeSettleCellOf(t, pg, taskID, "idem:c").CriterionState)
	xminC := edgeSettleXmin(t, pg, taskID, "idem:c")
	s.engine.settleEdgeCellOnIntentDone(task, iOld, "exhausted")
	c = edgeSettleCellOf(t, pg, taskID, "idem:c")
	if c.State != db.EdgeCellDispatched || string(c.CriterionState) != rawC ||
		edgeSettleXmin(t, pg, taskID, "idem:c") != xminC {
		t.Fatalf("在飞意图的格点不得被旧意图重开: state=%s cs=%s", c.State, c.CriterionState)
	}
	if err := task.Store.SetIntentState(iOwner, "exhausted"); err != nil {
		t.Fatal(err)
	}
	s.engine.settleEdgeCellOnIntentDone(task, iOld, "exhausted")
	if c = edgeSettleCellOf(t, pg, taskID, "idem:c"); c.State != db.EdgeCellOpen {
		t.Fatalf("在飞意图落定后旧意图结算应重开: state=%s", c.State)
	}
}

// TestEdgeSettleConflictReplayNoSelfHeal 钉住 EDGE-1 的 CAS 冲突补跑口径：
// 结算 CAS 冲突且读回已是终态时，以读回的最终态幂等补跑状态派生侧效（格点
// 回写照常生效），但绝不重放 selfHealOnSettlement（会把 blocked 重新打开成
// open）与 recordIntentBreaker。
func TestEdgeSettleConflictReplayNoSelfHeal(t *testing.T) {
	s, _, task, ps, _ := newSelfHealTest(t, "edge CAS 冲突补跑")
	pg := s.m.pg
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.UpsertEdgeCell(taskID, "conflict:1", "reverse-negative", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.RecordEdgeDispatch(taskID, "conflict:1"); err != nil {
		t.Fatal(err)
	}
	iid, err := task.Store.AddNode("intent", map[string]any{
		"summary": "冲突补跑假设", "edge_cell": "conflict:1", "predicted_vulnclass": "info_disclosure",
	}, 0, "open", "edge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.UpsertNode(&db.PlanNode{
		NodeID: iid, Status: db.PlanNodePending, MaxRetries: 2,
		Payload: json.RawMessage(`{"summary":"冲突补跑假设"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, iid, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, iid, "running", "blocked"); err != nil {
		t.Fatal(err)
	}

	cur, won, conflict, serr := s.engine.settleIntentTerminal(task, iid, "running", "blocked", "",
		&intentSettleOpts{finalize: &intentFinalizeCtx{
			reason: harness.ReasonModelError,
			runErr: errors.New("provider error: status 500 upstream"),
		}})
	if serr == nil || !conflict || won {
		t.Fatalf("应命中 CAS 冲突且读回终态: cur=%s won=%v conflict=%v err=%v", cur, won, conflict, serr)
	}
	if cur != "blocked" {
		t.Fatalf("冲突读回最终态应为 blocked, got %s", cur)
	}
	st, err := task.Store.IntentState(iid)
	if err != nil || st != "blocked" {
		t.Fatalf("冲突补跑不得被 selfHeal 重新打开: state=%s err=%v", st, err)
	}
	if used, _, berr := planRetryBudget(ps, iid); berr != nil || used != 0 {
		t.Fatalf("冲突补跑不得叠加重试预算: used=%d err=%v", used, berr)
	}
	if c := edgeSettleCellOf(t, pg, taskID, "conflict:1"); c.State != db.EdgeCellOpen {
		t.Fatalf("CAS 冲突分支应补跑幂等格点侧效（dispatched→open）, got %s", c.State)
	}
}

// TestStopIntentKeepsBlocked 钉住 StopIntent 的真实终态裁决语义仍是 blocked
// （不再先 exhausted 再被覆盖），终态侧效照常回写格点；对已终态意图再次停止
// 走 CAS 冲突路径也不得把 blocked 改成别的状态。
func TestStopIntentKeepsBlocked(t *testing.T) {
	s, _ := taskHallTestServer(t)
	task := drainTestTask(t, s, "StopIntent 终态 blocked")
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	pg := s.m.pg
	if err := pg.UpsertEdgeCell(taskID, "stop:1", "reverse-negative", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.RecordEdgeDispatch(taskID, "stop:1"); err != nil {
		t.Fatal(err)
	}
	iid, err := task.Store.AddNode("intent", map[string]any{
		"summary": "跑偏假设", "edge_cell": "stop:1", "predicted_vulnclass": "info_disclosure",
	}, 0, "open", "edge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, iid, "open", "running"); err != nil {
		t.Fatal(err)
	}

	ok, msg := s.engine.StopIntent(task.ID, iid, "跑偏")
	if !ok {
		t.Fatalf("StopIntent 应成功: %s", msg)
	}
	node, err := task.Store.GetNode(iid)
	if err != nil || node == nil {
		t.Fatalf("读回意图失败: node=%v err=%v", node, err)
	}
	if node.State != "blocked" {
		t.Fatalf("StopIntent 后终态应保持 blocked, got %s", node.State)
	}
	if !strings.Contains(node.BlockedReason, "治理停止：跑偏") {
		t.Fatalf("blocked_reason 应带治理停止原因, got %q", node.BlockedReason)
	}
	if c := edgeSettleCellOf(t, pg, taskID, "stop:1"); c.State != db.EdgeCellOpen {
		t.Fatalf("StopIntent 终态侧效应重开格点, got %s", c.State)
	}

	// 再停一次（已不在 running）走冲突路径，仍不得把 blocked 改成别的终态。
	ok2, msg2 := s.engine.StopIntent(task.ID, iid, "重复停止")
	if ok2 {
		t.Fatalf("已终态意图再次 StopIntent 不应成功: %s", msg2)
	}
	node, err = task.Store.GetNode(iid)
	if err != nil || node == nil || node.State != "blocked" {
		t.Fatalf("重复 StopIntent 后终态仍应 blocked: node=%+v err=%v", node, err)
	}
}
