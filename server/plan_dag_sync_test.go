package server

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// D-02 第二批（0.15.127）：意图状态迁移的 DAG 镜像与结算检查点。
// transitionIntentState 是全部迁移的单一咽喉点——这里直接驱动它验证镜像语义。

func newPlanSyncTest(t *testing.T) (manager *Manager, pg *db.DB, store *db.ExplorationStore, taskID int64) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer func() { manager = m }()
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		t.Skipf("manager 无 PG 句柄 — skipping")
	}
	if err := m.pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	created, err := m.pg.CreateTaskWithOptions("plan-sync", "DAG 镜像", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	expID := created.ExplorationID
	return m, m.pg, m.pg.Exploration(expID), created.ID
}

func TestTransitionIntentStateSyncsPlanDag(t *testing.T) {
	_, pg, store, _ := newPlanSyncTest(t)

	// 建意图 + DAG 镜像（模拟 addOneIntent 的 best-effort 写入）。
	intentID, err := store.AddNode(db.KindIntent, map[string]any{"summary": "串行链第二步"}, 5, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图: %v", err)
	}
	t.Cleanup(func() { _ = store.SetNodeState(intentID, "deleted") })
	ps := pg.Plan(store.ID())
	if err := ps.UpsertNode(&db.PlanNode{NodeID: intentID, Priority: 5}); err != nil {
		t.Fatalf("镜像写入: %v", err)
	}

	// open → running：镜像应同步 in_progress。
	if err := transitionIntentState(store, intentID, "open", "running"); err != nil {
		t.Fatalf("认领迁移: %v", err)
	}
	nodes, _, _, err := ps.LoadPlan()
	if err != nil || len(nodes) != 1 || nodes[0].Status != db.PlanNodeInProgress {
		t.Fatalf("认领后应为 in_progress: %+v err=%v", nodes, err)
	}

	// running → done：镜像 completed，且结算检查点落一条。
	if err := transitionIntentState(store, intentID, "running", "done"); err != nil {
		t.Fatalf("结算迁移: %v", err)
	}
	nodes, _, _, _ = ps.LoadPlan()
	if nodes[0].Status != db.PlanNodeCompleted {
		t.Fatalf("结算后应为 completed: %+v", nodes[0])
	}
	cp, err := ps.LatestCheckpoint()
	if err != nil || cp == nil {
		t.Fatalf("结算应写检查点: %v", err)
	}
	if cp.RoundNo < 0 {
		t.Fatalf("检查点 round_no 不合法: %+v", cp)
	}

	// 过期 CAS（期望 open 但实际 done）：报错且镜像不动。
	if err := transitionIntentState(store, intentID, "open", "running"); err == nil {
		t.Fatal("过期 CAS 应报冲突")
	}
	nodes, _, _, _ = ps.LoadPlan()
	if nodes[0].Status != db.PlanNodeCompleted {
		t.Fatalf("冲突路径不得改镜像: %+v", nodes[0])
	}

	// stopped → failed 镜像。
	if err := store.SetNodeState(intentID, "running"); err != nil {
		t.Fatalf("恢复 running: %v", err)
	}
	if err := transitionIntentState(store, intentID, "running", "stopped"); err != nil {
		t.Fatalf("停止迁移: %v", err)
	}
	nodes, _, _, _ = ps.LoadPlan()
	if nodes[0].Status != db.PlanNodeFailed {
		t.Fatalf("stopped 应镜像 failed: %+v", nodes[0])
	}
}

// TestClaimIntentSyncsPlanDag：认领成功 → 镜像 in_progress（走 Engine.claimIntent 的
// 无群组分支，不经过群组容量闸）。
func TestClaimIntentSyncsPlanDag(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	e := s.engine
	task, _ := concurrencyTestTask(t, s, pg, "认领镜像 DAG")

	intentID := concurrencyTestIntent(t, task, "认领镜像")
	ps := pg.Plan(task.Store.ID())
	if err := ps.UpsertNode(&db.PlanNode{NodeID: intentID}); err != nil {
		t.Fatalf("镜像写入: %v", err)
	}

	if !e.claimIntent(task, intentID, "work#1") {
		t.Fatal("认领应成功")
	}
	nodes, _, _, _ := ps.LoadPlan()
	if len(nodes) != 1 || nodes[0].Status != db.PlanNodeInProgress {
		t.Fatalf("认领后镜像应为 in_progress: %+v", nodes)
	}
}
