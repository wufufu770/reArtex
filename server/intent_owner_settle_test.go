package server

import (
	"errors"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// B2（0.18.9）：结算面带认领归属——「谁认领谁结算」。
//
// 直接驱动咽喉点 settleIntentState / transitionIntentStateOwned：意图被回收回 open
// 再被另一个 worker 认领后，旧 worker 的结算必须冲突，且 DAG 镜像不得被改写。

func TestSettleIntentStateOwnedRejectsStolenIntent(t *testing.T) {
	_, pg, store, _ := newPlanSyncTest(t)

	intentID, err := store.AddNode(db.KindIntent, map[string]any{"summary": "归属结算"}, 5, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图: %v", err)
	}
	t.Cleanup(func() { _ = store.SetNodeState(intentID, "deleted") })
	ps := pg.Plan(store.ID())
	if err := ps.UpsertNode(&db.PlanNode{NodeID: intentID, Priority: 5}); err != nil {
		t.Fatalf("镜像写入: %v", err)
	}

	// work#1 认领 → running（claimed_by=work#1）。
	if ok, err := store.ClaimIntent(intentID, "work#1"); err != nil || !ok {
		t.Fatalf("work#1 认领: ok=%v err=%v", ok, err)
	}
	// 回收器把它 CAS 回 open（调度器路径，无归属 CAS），work#2 随后认领。
	if err := transitionIntentState(store, intentID, "running", "open"); err != nil {
		t.Fatalf("回收回 open: %v", err)
	}
	if ok, err := store.ClaimIntent(intentID, "work#2"); err != nil || !ok {
		t.Fatalf("work#2 认领: ok=%v err=%v", ok, err)
	}

	// 旧 worker 结算：state 又是 running，但归属已换人 ⇒ 必须冲突。
	err = settleIntentState(store, intentID, "running", "done", "work#1")
	if err == nil {
		t.Fatal("旧 worker 的结算必须被归属校验拒绝")
	}
	if !errors.Is(err, db.ErrIntentStateConflict) {
		t.Fatalf("应是状态冲突错误（errors.Is ErrIntentStateConflict）: %v", err)
	}
	if got, gerr := store.IntentState(intentID); gerr != nil || got != "running" {
		t.Fatalf("被拒后意图必须仍是 running（新主人的），实际 %q err=%v", got, gerr)
	}
	nodes, _, _, lerr := ps.LoadPlan()
	if lerr != nil || len(nodes) != 1 {
		t.Fatalf("读镜像: %+v err=%v", nodes, lerr)
	}
	if nodes[0].Status == db.PlanNodeCompleted {
		t.Fatalf("被拒的结算不得把镜像改成 completed: %+v", nodes[0])
	}

	// 新主人结算成功，镜像照旧同步（带归属版本不得丢掉 DAG 镜像）。
	if err := settleIntentState(store, intentID, "running", "done", "work#2"); err != nil {
		t.Fatalf("新主人结算应成功: %v", err)
	}
	nodes, _, _, _ = ps.LoadPlan()
	if nodes[0].Status != db.PlanNodeCompleted {
		t.Fatalf("新主人结算后镜像应为 completed: %+v", nodes[0])
	}
}

// TestSettleIntentStateEmptyOwnerFallsBackToPlainCAS：owner 为空（detached 人工消息
// 路径，不经过认领、claimed_by 不可信）时退回无归属 CAS——有主行也不校验。
func TestSettleIntentStateEmptyOwnerFallsBackToPlainCAS(t *testing.T) {
	_, _, store, _ := newPlanSyncTest(t)

	// 未认领的 running 行（claimed_by 为 NULL，AddNode 直接落 running）。
	id, err := store.AddNode(db.KindIntent, map[string]any{"summary": "detached 形态"}, 5, "running", "test", nil)
	if err != nil {
		t.Fatalf("建意图: %v", err)
	}
	t.Cleanup(func() { _ = store.SetNodeState(id, "deleted") })

	// 非空 owner 对 NULL 归属行不命中（严格等价，空不是放行）。
	if err := settleIntentState(store, id, "running", "done", "work#1"); err == nil {
		t.Fatal("claimed_by 为 NULL 的行对非空 owner 必须拒绝")
	}
	// 空 owner ⇒ 无归属 CAS，照常结算。
	if err := settleIntentState(store, id, "running", "done", ""); err != nil {
		t.Fatalf("空 owner 应退回无归属 CAS: %v", err)
	}
	if got, gerr := store.IntentState(id); gerr != nil || got != "done" {
		t.Fatalf("结算后应为 done，实际 %q err=%v", got, gerr)
	}
}
