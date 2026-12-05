package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPlanDagSchemaStaysOutOfReservedFiles(t *testing.T) {
	reserved, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reserved), "plan_nodes") {
		t.Fatal("plan_nodes 不应写进 db/schema.sql")
	}
	sup, err := os.ReadFile("schema_supervisor.sql")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sup), "plan_nodes") || strings.Contains(planDagSchemaSQL, "supervisor_state") {
		t.Fatal("Plan DAG 与监督器 DDL 不应互相写入")
	}
}

func TestPlanDagStatusFromNode(t *testing.T) {
	future := sql.NullTime{Valid: true, Time: time.Now().Add(time.Hour)}
	past := sql.NullTime{Valid: true, Time: time.Now().Add(-time.Minute)}
	none := sql.NullTime{}
	cases := []struct {
		kind, state, current string
		lease                sql.NullTime
		hasLease             bool
		want                 string
	}{
		{KindIntent, "done", PlanStatusInProgress, none, false, PlanStatusCompleted},
		{KindIntent, "blocked", PlanStatusPending, none, false, PlanStatusFailed},
		{KindIntent, "exhausted", PlanStatusInProgress, none, false, PlanStatusFailed},
		{KindIntent, "stopped", PlanStatusPending, none, false, PlanStatusFailed},
		{KindIntent, "deleted", PlanStatusPending, none, false, PlanStatusSkipped},
		{KindIntent, "running", PlanStatusInProgress, none, false, PlanStatusPending},
		{KindIntent, "running", PlanStatusInProgress, future, true, PlanStatusInProgress},
		{KindIntent, "running", PlanStatusInProgress, past, true, PlanStatusPending},
		{KindIntent, "done", PlanStatusInProgress, future, true, PlanStatusCompleted},
		{KindGoal, "met", PlanStatusPending, none, false, PlanStatusCompleted},
		{KindGoal, "abandoned", PlanStatusPending, none, false, PlanStatusSkipped},
		{KindGoal, "open", PlanStatusPending, none, false, PlanStatusPending},
		{KindFact, "origin", PlanStatusPending, none, false, PlanStatusCompleted},
		{KindFinding, "dismissed", PlanStatusInProgress, none, false, PlanStatusFailed},
	}
	for _, tc := range cases {
		got := nextPlanStatus(tc.kind, tc.state, tc.current, tc.lease, tc.hasLease)
		if got != tc.want {
			t.Fatalf("%s/%s %s lease=%v → %s，想要 %s", tc.kind, tc.state, tc.current, tc.hasLease, got, tc.want)
		}
	}
}

func TestPlanDagSchemaIdempotent(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()

	for _, table := range []string{"plan_nodes", "plan_edges", "plan_checkpoints"} {
		var name *string
		if err := d.QueryRowContext(ctx, `SELECT to_regclass($1)`, "public."+table).Scan(&name); err != nil {
			t.Fatal(err)
		}
		if name == nil || *name == "" {
			t.Fatalf("启动后应有表 %s", table)
		}
	}
	for _, idx := range []string{"idx_plan_nodes_exp", "idx_plan_cp_exp_round", "idx_plan_edges_exp_from"} {
		var ok bool
		if err := d.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+idx).Scan(&ok); err != nil || !ok {
			t.Fatalf("索引 %s 应存在: %v", idx, err)
		}
	}

	planDagSchemaReady.Delete(d.DB)
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatal(err)
	}

	created, err := d.CreateTask("Plan DAG 建表", "确认监督器列还在", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(created.ID) })
	var state string
	if err := d.QueryRowContext(ctx, `SELECT supervisor_state FROM explorations WHERE id=$1`, created.ExplorationID).Scan(&state); err != nil || state != "PREPARING" {
		t.Fatalf("监督器默认状态应仍是 PREPARING，得到 %q %v", state, err)
	}
	nodeID, err := d.Exploration(created.ExplorationID).AddIntent(map[string]any{"summary": "非法状态"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `
INSERT INTO plan_nodes (exploration_id, node_id, status) VALUES ($1,$2,'nope')`, created.ExplorationID, nodeID); err == nil {
		t.Fatal("非法状态应被 CHECK 拒绝")
	}
}

func TestPlanDagRoundTripIsolationAndConflict(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	store := d.Plans()

	a, err := d.CreateTask("串行链甲", "注入点到横向", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(a.ID) })
	b, err := d.CreateTask("串行链乙", "隔离", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(b.ID) })

	es := d.Exploration(a.ExplorationID)
	inject, err := es.AddIntent(map[string]any{"summary": "注入点"}, 10, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	creds, err := es.AddIntent(map[string]any{"summary": "拿凭据"}, 20, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	lateral, err := es.AddIntent(map[string]any{"summary": "横向"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	otherIntent, err := d.Exploration(b.ExplorationID).AddIntent(map[string]any{"summary": "别的任务"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}

	nodes, edges, ver, err := store.LoadPlan(ctx, a.ExplorationID)
	if err != nil || len(nodes) != 0 || len(edges) != 0 || ver != 0 {
		t.Fatalf("空计划应是 0 节点 version 0，得到 nodes=%d edges=%d ver=%d err=%v", len(nodes), len(edges), ver, err)
	}
	if cp, err := store.LatestCheckpoint(ctx, a.ExplorationID); err != nil || cp != nil {
		t.Fatalf("还没有检查点时应是 nil: %+v %v", cp, err)
	}

	step1 := &PlanNode{ExplorationID: a.ExplorationID, NodeID: inject, Priority: 10, Payload: []byte(`{"step":"注入点"}`)}
	step2 := &PlanNode{ExplorationID: a.ExplorationID, NodeID: creds, Priority: 30, Status: PlanStatusPending, Payload: []byte(`{"step":"拿凭据"}`)}
	step3 := &PlanNode{ExplorationID: a.ExplorationID, NodeID: lateral, Kind: PlanKindMilestone, Priority: 5, Payload: []byte(`{"step":"横向"}`)}
	for _, n := range []*PlanNode{step1, step2, step3} {
		if err := store.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if n.Version != 1 || n.ID == 0 || n.MaxRetries != 2 {
			t.Fatalf("新节点 version 应为 1、重试默认 2: %+v", n)
		}
	}
	cross := &PlanNode{ExplorationID: b.ExplorationID, NodeID: inject, Payload: []byte(`{}`)}
	if !errors.Is(store.UpsertNode(ctx, cross), ErrPlanScope) {
		t.Fatal("跨探索的 node_id 应被拒绝")
	}
	missing := &PlanNode{ExplorationID: a.ExplorationID, NodeID: otherIntent}
	if !errors.Is(store.UpsertNode(ctx, missing), ErrPlanScope) {
		t.Fatal("别的探索的意图不能挂到这次探索上")
	}

	fresh := *step2
	fresh.Version = 1
	fresh.Priority = 40
	if err := store.UpsertNode(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Version != 2 {
		t.Fatalf("版本吻合的更新应把 version 加到 2，得到 %d", fresh.Version)
	}
	stale := *step2
	stale.Version = 1
	stale.Priority = 1
	stale.Status = PlanStatusCompleted
	if !errors.Is(store.UpsertNode(ctx, &stale), ErrPlanVersionConflict) {
		t.Fatal("旧版本不应覆盖")
	}

	nodes, edges, ver, err = store.LoadPlan(ctx, a.ExplorationID)
	if err != nil || len(nodes) != 3 || len(edges) != 0 || ver != 2 {
		t.Fatalf("读回应是 3 节点 version 2，得到 nodes=%d edges=%d ver=%d err=%v", len(nodes), len(edges), ver, err)
	}
	got2 := planNodeByExplore(nodes, creds)
	if got2 == nil || got2.Priority != 40 || got2.Status != PlanStatusPending || got2.Version != 2 {
		t.Fatalf("旧写不应改掉优先级或状态: %+v", got2)
	}
	if planNodeByExplore(nodes, inject).Kind != PlanKindStep || planNodeByExplore(nodes, lateral).Kind != PlanKindMilestone {
		t.Fatal("种类应分别是 step 和 milestone")
	}

	bNodes, _, bVer, err := store.LoadPlan(ctx, b.ExplorationID)
	if err != nil || len(bNodes) != 0 || bVer != 0 {
		t.Fatalf("别的探索不应看到这些节点: %d ver=%d err=%v", len(bNodes), bVer, err)
	}

	dep := &PlanEdge{ExplorationID: a.ExplorationID, FromNode: step2.ID, ToNode: step1.ID, Rel: PlanRelDependsOn}
	if err := store.AddEdge(ctx, dep); err != nil || dep.ID == 0 {
		t.Fatal(err)
	}
	again := &PlanEdge{ExplorationID: a.ExplorationID, FromNode: step2.ID, ToNode: step1.ID}
	if err := store.AddEdge(ctx, again); err != nil || again.ID != dep.ID {
		t.Fatalf("同一条边应幂等，得到 id=%d err=%v", again.ID, err)
	}
	if err := store.AddEdge(ctx, &PlanEdge{ExplorationID: a.ExplorationID, FromNode: step2.ID, ToNode: step2.ID}); err == nil {
		t.Fatal("自环应被拒绝")
	}
	if !errors.Is(store.AddEdge(ctx, &PlanEdge{ExplorationID: b.ExplorationID, FromNode: step2.ID, ToNode: step1.ID}), ErrPlanScope) {
		t.Fatal("别的探索不能借用这条边的端点")
	}
	if err := store.AddEdge(ctx, &PlanEdge{ExplorationID: a.ExplorationID, FromNode: step3.ID, ToNode: step2.ID, Rel: "blocks"}); err == nil {
		t.Fatal("非法关系应被拒绝")
	}
	// yields 只记账，不挡住就绪。
	if err := store.AddEdge(ctx, &PlanEdge{ExplorationID: a.ExplorationID, FromNode: step3.ID, ToNode: step1.ID, Rel: RelYields}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddEdge(ctx, &PlanEdge{ExplorationID: a.ExplorationID, FromNode: step3.ID, ToNode: step2.ID, Rel: PlanRelDependsOn}); err != nil {
		t.Fatal(err)
	}

	ready, err := store.ReadyNodes(ctx, a.ExplorationID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 || ready[0].NodeID != inject {
		t.Fatalf("只有没有 depends_on 的注入点应就绪: %+v", idsOf(ready))
	}

	if err := store.SetNodeStatus(ctx, a.ExplorationID, inject, PlanStatusCompleted, 1); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(store.SetNodeStatus(ctx, a.ExplorationID, inject, PlanStatusFailed, 1), ErrPlanVersionConflict) {
		t.Fatal("旧版本改状态应冲突")
	}
	if err := store.SetNodeStatus(ctx, b.ExplorationID, inject, PlanStatusFailed, 2); !errors.Is(err, ErrPlanVersionConflict) {
		t.Fatal("别的探索不能改这条状态")
	}
	if err := store.SetNodeStatus(ctx, a.ExplorationID, inject, "nope", 2); err == nil || errors.Is(err, ErrPlanVersionConflict) {
		t.Fatalf("非法状态应在写库前拒绝，得到 %v", err)
	}
	nodes, _, _, err = store.LoadPlan(ctx, a.ExplorationID)
	if err != nil {
		t.Fatal(err)
	}
	if planNodeByExplore(nodes, inject).Status != PlanStatusCompleted || planNodeByExplore(nodes, inject).Version != 2 {
		t.Fatalf("冲突和非法状态都不应改掉已完成的第 1 步: %+v", planNodeByExplore(nodes, inject))
	}

	ready, err = store.ReadyNodes(ctx, a.ExplorationID, 10)
	if err != nil || len(ready) != 1 || ready[0].NodeID != creds {
		t.Fatalf("第 1 步完成后只应就绪拿凭据: %+v %v", idsOf(ready), err)
	}
	one, err := store.ReadyNodes(ctx, a.ExplorationID, 1)
	if err != nil || len(one) != 1 || one[0].NodeID != creds {
		t.Fatalf("limit 应截断: %+v %v", idsOf(one), err)
	}
	if _, err := store.ReadyNodes(ctx, a.ExplorationID, 0); err == nil {
		t.Fatal("limit 非正应拒绝")
	}

	if err := store.SetNodeStatus(ctx, a.ExplorationID, creds, PlanStatusFailed, 2); err != nil {
		t.Fatal(err)
	}
	ready, err = store.ReadyNodes(ctx, a.ExplorationID, 10)
	if err != nil || len(ready) != 0 {
		t.Fatalf("依赖失败时横向不应就绪: %+v %v", idsOf(ready), err)
	}
}

func TestPlanDagVersionConflictNoSilentOverwrite(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	store := d.Plans()
	task, err := d.CreateTask("并发写计划", "只有一个成功", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	nodeID, err := d.Exploration(task.ExplorationID).AddIntent(map[string]any{"summary": "同一步"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	n := &PlanNode{ExplorationID: task.ExplorationID, NodeID: nodeID}
	if err := store.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = store.SetNodeStatus(ctx, task.ExplorationID, nodeID, PlanStatusCompleted, 1)
		}(i)
	}
	close(start)
	wg.Wait()

	wins, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrPlanVersionConflict):
			conflicts++
		default:
			t.Fatalf("意外错误: %v", err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("应是一成一败，得到成功 %d 冲突 %d (%v)", wins, conflicts, errs)
	}
	nodes, _, ver, err := store.LoadPlan(ctx, task.ExplorationID)
	if err != nil {
		t.Fatal(err)
	}
	got := planNodeByExplore(nodes, nodeID)
	if got == nil || got.Status != PlanStatusCompleted || got.Version != 2 || ver != 2 {
		t.Fatalf("失败的那次不应把版本加到 3 或改掉状态: %+v ver=%d", got, ver)
	}
	if !errors.Is(store.SetNodeStatus(ctx, task.ExplorationID, nodeID+999, PlanStatusFailed, 2), ErrPlanVersionConflict) {
		t.Fatal("不存在的节点也应按版本冲突返回，而不是静默成功")
	}
	nodes, _, _, err = store.LoadPlan(ctx, task.ExplorationID)
	if err != nil || planNodeByExplore(nodes, nodeID).Status != PlanStatusCompleted {
		t.Fatal("不存在的写入不应改掉原节点")
	}
}

func TestPlanDagCheckpointAndRebuildAfterRestart(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	store := d.Plans()
	task, err := d.CreateTask("断点续跑", "三步串行", nil, 0, 0)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	expID := task.ExplorationID
	taskID := task.ID
	es := d.Exploration(expID)
	inject, err := es.AddIntent(map[string]any{"summary": "注入点"}, 1, nil, "planner")
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	creds, err := es.AddIntent(map[string]any{"summary": "拿凭据"}, 1, nil, "planner")
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	lateral, err := es.AddIntent(map[string]any{"summary": "横向"}, 1, nil, "planner")
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := es.SetNodeState(inject, "done"); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := es.SetNodeState(creds, "running"); err != nil {
		d.Close()
		t.Fatal(err)
	}
	before := countIntents(t, d, expID)

	step1 := &PlanNode{ExplorationID: expID, NodeID: inject, Status: PlanStatusCompleted, Payload: []byte(`{"step":"注入点"}`)}
	step2 := &PlanNode{ExplorationID: expID, NodeID: creds, Status: PlanStatusInProgress, Payload: []byte(`{"step":"拿凭据"}`)}
	step3 := &PlanNode{ExplorationID: expID, NodeID: lateral, Status: PlanStatusPending, Payload: []byte(`{"step":"横向"}`)}
	for _, n := range []*PlanNode{step1, step2, step3} {
		if err := store.UpsertNode(ctx, n); err != nil {
			d.Close()
			t.Fatal(err)
		}
	}
	if err := store.AddEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: step2.ID, ToNode: step1.ID}); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := store.AddEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: step3.ID, ToNode: step2.ID}); err != nil {
		d.Close()
		t.Fatal(err)
	}
	verBefore := map[int64]int{inject: step1.Version, creds: step2.Version, lateral: step3.Version}
	if _, err := store.WriteCheckpoint(ctx, expID, -1, []byte(`{}`)); err == nil {
		d.Close()
		t.Fatal("负的 round_no 应拒绝")
	}
	if _, err := store.WriteCheckpoint(ctx, expID, 1, []byte(`not-json`)); err == nil {
		d.Close()
		t.Fatal("坏快照应拒绝")
	}
	// 快照故意把第 1 步写成 pending。恢复时不能听它的。
	cp1, err := store.WriteCheckpoint(ctx, expID, 1, []byte(`{"nodes":[{"status":"pending"}]}`))
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	cp2, err := store.WriteCheckpoint(ctx, expID, 2, []byte(`{"frontier":["拿凭据"]}`))
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	latest, err := store.LatestCheckpoint(ctx, expID)
	if err != nil || latest == nil || latest.ID != cp2 || latest.RoundNo != 2 {
		d.Close()
		t.Fatalf("最新检查点应是第 2 轮: %+v %v", latest, err)
	}
	nodes, _, _, err := store.LoadPlan(ctx, expID)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	for _, n := range nodes {
		if !n.CheckpointID.Valid || n.CheckpointID.Int64 != cp2 || n.Version != verBefore[n.NodeID] {
			d.Close()
			t.Fatalf("检查点指针不应改 version: %+v", n)
		}
	}
	if cp1 == cp2 {
		d.Close()
		t.Fatal("两次检查点应是不同行")
	}
	d.Close()

	d2 := openTestDB(t)
	defer d2.Close()
	t.Cleanup(func() { _ = d2.DeleteTask(taskID) })
	if got := countIntents(t, d2, expID); got != before {
		t.Fatalf("重开后意图数不应变，之前 %d 现在 %d", before, got)
	}
	store2 := d2.Plans()
	if err := store2.RebuildAfterRestart(ctx, expID); err != nil {
		t.Fatal(err)
	}
	if countIntents(t, d2, expID) != before {
		t.Fatal("恢复不应增删意图")
	}
	nodes, _, _, err = store2.LoadPlan(ctx, expID)
	if err != nil {
		t.Fatal(err)
	}
	s1, s2, s3 := planNodeByExplore(nodes, inject), planNodeByExplore(nodes, creds), planNodeByExplore(nodes, lateral)
	if s1.Status != PlanStatusCompleted || s1.Version != verBefore[inject] {
		t.Fatalf("已完成的第 1 步应保持 completed 且不无故加版本: %+v", s1)
	}
	if s2.Status != PlanStatusPending || s2.Version != verBefore[creds]+1 {
		t.Fatalf("无租约的 in_progress 应回到 pending: %+v", s2)
	}
	if s3.Status != PlanStatusPending || s3.Version != verBefore[lateral] {
		t.Fatalf("第 3 步应仍是 pending: %+v", s3)
	}
	ready, err := store2.ReadyNodes(ctx, expID, 10)
	if err != nil || len(ready) != 1 || ready[0].NodeID != creds {
		t.Fatalf("恢复后只应从第 2 步继续，不应再派第 1 步: %+v %v", idsOf(ready), err)
	}
	if err := store2.RebuildAfterRestart(ctx, expID); err != nil {
		t.Fatal(err)
	}
	nodes, _, _, err = store2.LoadPlan(ctx, expID)
	if err != nil {
		t.Fatal(err)
	}
	if planNodeByExplore(nodes, creds).Version != s2.Version {
		t.Fatal("第二次恢复没有新变化，不应再加版本")
	}

	// 意图已经结算成 done，计划还停在 in_progress：以意图为准，不退回 pending。
	if err := d2.Exploration(expID).SetNodeState(creds, "done"); err != nil {
		t.Fatal(err)
	}
	if err := store2.SetNodeStatus(ctx, expID, creds, PlanStatusInProgress, planNodeByExplore(nodes, creds).Version); err != nil {
		t.Fatal(err)
	}
	if err := store2.RebuildAfterRestart(ctx, expID); err != nil {
		t.Fatal(err)
	}
	nodes, _, _, err = store2.LoadPlan(ctx, expID)
	if err != nil {
		t.Fatal(err)
	}
	if planNodeByExplore(nodes, creds).Status != PlanStatusCompleted {
		t.Fatalf("已结算的意图应覆盖 in_progress: %+v", planNodeByExplore(nodes, creds))
	}
	ready, err = store2.ReadyNodes(ctx, expID, 10)
	if err != nil || len(ready) != 1 || ready[0].NodeID != lateral {
		t.Fatalf("第 2 步结算后应就绪第 3 步: %+v %v", idsOf(ready), err)
	}
	if countIntents(t, d2, expID) != before {
		t.Fatal("结算对齐后意图数仍应不变")
	}
}

func TestPlanDagRebuildHonorsFutureLease(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	if _, err := d.Exec(`ALTER TABLE exploration_nodes ADD COLUMN IF NOT EXISTS lease_expires_at TIMESTAMPTZ`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`ALTER TABLE exploration_nodes DROP COLUMN IF EXISTS lease_expires_at`)
	})

	task, err := d.CreateTask("租约还在", "不要退回 pending", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	es := d.Exploration(task.ExplorationID)
	id, err := es.AddIntent(map[string]any{"summary": "还在跑"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := es.SetNodeState(id, "running"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE exploration_nodes SET lease_expires_at = now() + interval '10 minutes' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	n := &PlanNode{ExplorationID: task.ExplorationID, NodeID: id, Status: PlanStatusInProgress}
	if err := d.Plans().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := d.Plans().RebuildAfterRestart(ctx, task.ExplorationID); err != nil {
		t.Fatal(err)
	}
	nodes, _, _, err := d.Plans().LoadPlan(ctx, task.ExplorationID)
	if err != nil {
		t.Fatal(err)
	}
	got := planNodeByExplore(nodes, id)
	if got.Status != PlanStatusInProgress || got.Version != 1 {
		t.Fatalf("未过期租约应留下 in_progress: %+v", got)
	}
}

func planNodeByExplore(nodes []*PlanNode, nodeID int64) *PlanNode {
	for _, n := range nodes {
		if n.NodeID == nodeID {
			return n
		}
	}
	return nil
}

func idsOf(nodes []*PlanNode) []int64 {
	out := make([]int64, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.NodeID)
	}
	return out
}

func countIntents(t *testing.T, d *DB, expID int64) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'`, expID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
