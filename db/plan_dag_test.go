package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

func TestPlanDagStatusFromNode(t *testing.T) {
	cases := []struct {
		kind, state, current, want string
	}{
		{KindIntent, "done", PlanStatusInProgress, PlanStatusCompleted},
		{KindIntent, "blocked", PlanStatusPending, PlanStatusFailed},
		{KindIntent, "exhausted", PlanStatusInProgress, PlanStatusFailed},
		{KindIntent, "stopped", PlanStatusPending, PlanStatusFailed},
		{KindIntent, StateIntentDeleted, PlanStatusCompleted, PlanStatusSkipped},
		{KindIntent, "open", PlanStatusInProgress, PlanStatusPending},
		{KindIntent, "running", PlanStatusInProgress, PlanStatusPending},
		{KindIntent, "paused", PlanStatusCompleted, PlanStatusCompleted},
		{KindIntent, "open", PlanStatusPending, PlanStatusPending},
		{KindGoal, "met", PlanStatusPending, PlanStatusCompleted},
		{KindGoal, "abandoned", PlanStatusInProgress, PlanStatusSkipped},
		{KindGoal, "open", PlanStatusInProgress, PlanStatusPending},
		{KindFact, "confirmed", PlanStatusInProgress, PlanStatusPending},
		{KindFact, "confirmed", PlanStatusCompleted, PlanStatusCompleted},
	}
	for _, tc := range cases {
		got := planStatusAfterRestart(tc.kind, tc.state, tc.current)
		if got != tc.want {
			t.Errorf("%s/%s 从 %s 应得到 %s，实际 %s", tc.kind, tc.state, tc.current, tc.want, got)
		}
	}
}

func TestPlanDagSchema(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"plan_nodes", "plan_edges", "plan_checkpoints"} {
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM information_schema.tables
			WHERE table_schema='public' AND table_name=$1`, tbl).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("表 %s 不存在", tbl)
		}
	}
	ctx := context.Background()
	expID := mustPlanExploration(t, d)
	nodes, edges, ver, err := d.PlanDAG().LoadPlan(ctx, expID)
	if err != nil || len(nodes) != 0 || len(edges) != 0 || ver != 0 {
		t.Fatalf("空计划应是 0 版本：nodes=%d edges=%d ver=%d err=%v", len(nodes), len(edges), ver, err)
	}
	if _, _, _, err := d.PlanDAG().LoadPlan(ctx, -1); !errors.Is(err, ErrPlanExplorationNotFound) {
		t.Fatalf("不存在的探索应返回 ErrPlanExplorationNotFound，得到 %v", err)
	}
}

func TestPlanDagChainAndReady(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	expID := mustPlanExploration(t, d)
	store := d.PlanDAG()
	exp := d.Exploration(expID)
	labels := []string{"注入点", "拿凭据", "横向"}
	var intentIDs []int64
	var planIDs []int64
	for i, label := range labels {
		id, err := exp.AddIntent(map[string]any{"text": label}, 0, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		intentIDs = append(intentIDs, id)
		node := &PlanNode{
			ExplorationID: expID,
			NodeID:        id,
			Payload:       []byte(`{"text":"` + label + `"}`),
			Priority:      10 - i,
		}
		if err := store.UpsertNode(ctx, node); err != nil {
			t.Fatal(err)
		}
		if node.ID == 0 || node.Version != 1 || node.Status != PlanStatusPending || node.MaxRetries != 2 {
			t.Fatalf("新建节点不符合默认值：%+v", node)
		}
		planIDs = append(planIDs, node.ID)
	}
	if err := store.UpsertEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: planIDs[0], ToNode: planIDs[1], Rel: PlanRelDependsOn}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: planIDs[1], ToNode: planIDs[2], Rel: PlanRelDependsOn}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: planIDs[0], ToNode: planIDs[0], Rel: PlanRelDependsOn}); err == nil {
		t.Fatal("自环应被拒绝")
	}
	// 血缘边不挡就绪。
	side, err := exp.AddIntent(map[string]any{"text": "旁路"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	sideNode := &PlanNode{ExplorationID: expID, NodeID: side, Priority: 1}
	if err := store.UpsertNode(ctx, sideNode); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: planIDs[2], ToNode: sideNode.ID, Rel: RelYields}); err != nil {
		t.Fatal(err)
	}

	ready, err := store.ReadyNodes(ctx, expID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 2 || ready[0].NodeID != intentIDs[0] || ready[1].NodeID != side {
		t.Fatalf("一开始只能派第 1 步和没有 depends_on 的旁路，得到 %#v", nodeIDs(ready))
	}
	one, err := store.ReadyNodes(ctx, expID, 1)
	if err != nil || len(one) != 1 || one[0].NodeID != intentIDs[0] {
		t.Fatalf("limit=1 应只返回优先级最高的第 1 步，得到 %#v %v", nodeIDs(one), err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentIDs[0], PlanStatusCompleted, 1); err != nil {
		t.Fatal(err)
	}
	ready, err = store.ReadyNodes(ctx, expID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !containsNode(ready, intentIDs[1]) || containsNode(ready, intentIDs[2]) || containsNode(ready, intentIDs[0]) {
		t.Fatalf("第 1 步完成后应就绪第 2 步，第 3 步仍要等，得到 %#v", nodeIDs(ready))
	}
	if err := store.SetNodeStatus(ctx, expID, intentIDs[1], PlanStatusFailed, 1); err != nil {
		t.Fatal(err)
	}
	ready, err = store.ReadyNodes(ctx, expID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if containsNode(ready, intentIDs[2]) {
		t.Fatal("前置失败时第 3 步不能就绪")
	}
	if _, err := d.Exec(`UPDATE plan_nodes SET status='nope' WHERE id=$1`, planIDs[0]); err == nil {
		t.Fatal("非法状态应被 CHECK 拒绝")
	}
}

func TestPlanDagVersionConflict(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	expID := mustPlanExploration(t, d)
	store := d.PlanDAG()
	intentID, err := d.Exploration(expID).AddIntent(map[string]any{"text": "注入点"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	node := &PlanNode{ExplorationID: expID, NodeID: intentID}
	if err := store.UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentID, PlanStatusPending, 0); !errors.Is(err, ErrPlanVersionConflict) {
		t.Fatalf("版本 0 应冲突，得到 %v", err)
	}
	if err := store.SetNodeStatus(ctx, expID, 999999, PlanStatusPending, 1); !errors.Is(err, ErrPlanNodeNotFound) {
		t.Fatalf("不存在的节点应返回 ErrPlanNodeNotFound，得到 %v", err)
	}

	type outcome struct {
		status string
		err    error
	}
	statuses := []string{PlanStatusInProgress, PlanStatusCompleted}
	ch := make(chan outcome, 2)
	var ready sync.WaitGroup
	var goOn sync.WaitGroup
	ready.Add(2)
	goOn.Add(1)
	for i := 0; i < 2; i++ {
		go func(i int) {
			ready.Done()
			goOn.Wait()
			ch <- outcome{statuses[i], store.SetNodeStatus(ctx, expID, intentID, statuses[i], 1)}
		}(i)
	}
	ready.Wait()
	goOn.Done()
	var winner string
	wins, conflicts := 0, 0
	for i := 0; i < 2; i++ {
		got := <-ch
		if got.err == nil {
			wins++
			winner = got.status
			continue
		}
		if errors.Is(got.err, ErrPlanVersionConflict) {
			conflicts++
			continue
		}
		t.Fatalf("并发写出现意外错误: %v", got.err)
	}
	if wins != 1 || conflicts != 1 || winner == "" {
		t.Fatalf("应一个成功一个冲突，得到 wins=%d conflicts=%d winner=%s", wins, conflicts, winner)
	}
	nodes, _, ver, err := store.LoadPlan(ctx, expID)
	if err != nil || len(nodes) != 1 || nodes[0].Status != winner || nodes[0].Version != 2 || ver != 2 {
		t.Fatalf("库里应只留下胜者且版本为 2：%+v ver=%d err=%v", nodes, ver, err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentID, otherPlanStatus(winner), 1); !errors.Is(err, ErrPlanVersionConflict) {
		t.Fatalf("用旧版本重写应冲突，得到 %v", err)
	}
	nodes, _, _, err = store.LoadPlan(ctx, expID)
	if err != nil || nodes[0].Status != winner {
		t.Fatalf("冲突后状态被盖掉了：%v %v", nodes, err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentID, otherPlanStatus(winner), 2); err != nil {
		t.Fatal(err)
	}
	nodes, _, _, err = store.LoadPlan(ctx, expID)
	if err != nil || nodes[0].Status != otherPlanStatus(winner) || nodes[0].Version != 3 {
		t.Fatalf("重读后用新版本应能写：%+v %v", nodes, err)
	}
}

func TestPlanDagUpsertKeepsStatus(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	expID := mustPlanExploration(t, d)
	other := mustPlanExploration(t, d)
	store := d.PlanDAG()
	intentID, err := d.Exploration(expID).AddIntent(map[string]any{"text": "注入点"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := d.Exploration(other).AddIntent(map[string]any{"text": "别人的"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	node := &PlanNode{ExplorationID: expID, NodeID: intentID, Priority: 1}
	if err := store.UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentID, PlanStatusInProgress, 1); err != nil {
		t.Fatal(err)
	}
	again := &PlanNode{
		ExplorationID: expID,
		NodeID:        intentID,
		Status:        PlanStatusCompleted,
		Priority:      9,
		Payload:       []byte(`{"text":"改描述"}`),
	}
	if err := store.UpsertNode(ctx, again); err != nil {
		t.Fatal(err)
	}
	if again.Status != PlanStatusInProgress || again.Version != 2 || again.Priority != 9 {
		t.Fatalf("更新元数据不能改状态和版本：%+v", again)
	}
	if err := store.UpsertNode(ctx, &PlanNode{ExplorationID: expID, NodeID: foreign}); !errors.Is(err, ErrPlanNodeNotFound) {
		t.Fatalf("跨探索挂节点应被拒绝，得到 %v", err)
	}
	if _, err := d.Exec(`INSERT INTO plan_nodes (exploration_id, node_id) VALUES ($1, $2)`, expID, foreign); err == nil {
		t.Fatal("直写跨探索节点应被触发器拒绝")
	}
	if err := store.UpsertNode(ctx, &PlanNode{ExplorationID: expID, NodeID: intentID, BudgetTokens: -1}); err == nil {
		t.Fatal("负预算应被拒绝")
	}
	if err := store.UpsertNode(ctx, &PlanNode{ExplorationID: expID, NodeID: intentID, Payload: []byte(`{`)}); err == nil {
		t.Fatal("非法 JSON 应被拒绝")
	}
}

func TestPlanDagRebuildAfterRestart(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	expID := mustPlanExploration(t, d)
	store := d.PlanDAG()
	exp := d.Exploration(expID)
	labels := []string{"注入点", "拿凭据", "横向"}
	var intentIDs []int64
	var planIDs []int64
	for _, label := range labels {
		id, err := exp.AddIntent(map[string]any{"text": label}, 0, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		intentIDs = append(intentIDs, id)
		node := &PlanNode{ExplorationID: expID, NodeID: id, Payload: []byte(`{"text":"` + label + `"}`)}
		if err := store.UpsertNode(ctx, node); err != nil {
			t.Fatal(err)
		}
		planIDs = append(planIDs, node.ID)
	}
	if err := store.UpsertEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: planIDs[0], ToNode: planIDs[1]}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEdge(ctx, &PlanEdge{ExplorationID: expID, FromNode: planIDs[1], ToNode: planIDs[2]}); err != nil {
		t.Fatal(err)
	}
	blockedID, err := exp.AddIntent(map[string]any{"text": "被挡住"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertNode(ctx, &PlanNode{ExplorationID: expID, NodeID: blockedID}); err != nil {
		t.Fatal(err)
	}
	goalID, err := exp.AddGoal(map[string]any{"text": "拿到凭据"}, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertNode(ctx, &PlanNode{ExplorationID: expID, NodeID: goalID, Kind: PlanKindMilestone}); err != nil {
		t.Fatal(err)
	}
	if err := exp.SetNodeState(intentIDs[0], "done"); err != nil {
		t.Fatal(err)
	}
	if err := exp.SetNodeState(intentIDs[1], "running"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentIDs[1], PlanStatusInProgress, 1); err != nil {
		t.Fatal(err)
	}
	if err := exp.SetNodeState(blockedID, "blocked"); err != nil {
		t.Fatal(err)
	}
	if err := exp.SetNodeState(goalID, "met"); err != nil {
		t.Fatal(err)
	}
	var intentsBefore int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'`, expID).Scan(&intentsBefore); err != nil {
		t.Fatal(err)
	}
	cpID, err := store.WriteCheckpoint(ctx, expID, 2, []byte(`{"nodes":[{"status":"pending"}]}`))
	if err != nil || cpID == 0 {
		t.Fatalf("检查点应写上，得到 %d %v", cpID, err)
	}
	if _, err := store.WriteCheckpoint(ctx, expID, 1, []byte(`{"nodes":[{"status":"completed"}]}`)); err != nil {
		t.Fatal(err)
	}
	latest, err := store.LatestCheckpoint(ctx, expID)
	if err != nil || latest == nil || latest.ID != cpID || latest.RoundNo != 2 {
		t.Fatalf("应读到轮次更大的那份检查点：%+v %v", latest, err)
	}
	if err := store.RebuildAfterRestart(ctx, expID); err != nil {
		t.Fatal(err)
	}
	var intentsAfter int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'`, expID).Scan(&intentsAfter); err != nil {
		t.Fatal(err)
	}
	if intentsBefore != intentsAfter {
		t.Fatalf("恢复不能改变意图总数：%d → %d", intentsBefore, intentsAfter)
	}
	nodes, _, _, err := store.LoadPlan(ctx, expID)
	if err != nil {
		t.Fatal(err)
	}
	byNode := map[int64]*PlanNode{}
	for _, n := range nodes {
		byNode[n.NodeID] = n
	}
	if byNode[intentIDs[0]].Status != PlanStatusCompleted || byNode[intentIDs[0]].Version != 2 {
		t.Fatalf("第 1 步应按意图 done 记完成：%+v", byNode[intentIDs[0]])
	}
	if byNode[intentIDs[1]].Status != PlanStatusPending || byNode[intentIDs[1]].Version != 3 {
		t.Fatalf("第 2 步的 in_progress 应回到 pending：%+v", byNode[intentIDs[1]])
	}
	if byNode[intentIDs[2]].Status != PlanStatusPending || byNode[intentIDs[2]].Version != 1 {
		t.Fatalf("第 3 步还没开始，版本不应变：%+v", byNode[intentIDs[2]])
	}
	if byNode[blockedID].Status != PlanStatusFailed {
		t.Fatalf("blocked 应记 failed：%+v", byNode[blockedID])
	}
	if byNode[goalID].Status != PlanStatusCompleted || byNode[goalID].Kind != PlanKindMilestone {
		t.Fatalf("已达成目标应记完成：%+v", byNode[goalID])
	}
	ready, err := store.ReadyNodes(ctx, expID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !containsNode(ready, intentIDs[1]) || containsNode(ready, intentIDs[0]) || containsNode(ready, intentIDs[2]) {
		t.Fatalf("恢复后应继续第 2 步，不重复派第 1 步，也不跳到第 3 步：%#v", nodeIDs(ready))
	}
	var running string
	if err := d.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, intentIDs[1]).Scan(&running); err != nil {
		t.Fatal(err)
	}
	if running != "running" {
		t.Fatalf("恢复不应改意图行的 state，得到 %s", running)
	}

	// 没有检查点时，卡在 in_progress 的节点同样回到 pending。
	bareExp := mustPlanExploration(t, d)
	bareIntent, err := d.Exploration(bareExp).AddIntent(map[string]any{"text": "半截"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertNode(ctx, &PlanNode{ExplorationID: bareExp, NodeID: bareIntent}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetNodeStatus(ctx, bareExp, bareIntent, PlanStatusInProgress, 1); err != nil {
		t.Fatal(err)
	}
	if cp, err := store.LatestCheckpoint(ctx, bareExp); err != nil || cp != nil {
		t.Fatalf("这条探索不该有检查点：%+v %v", cp, err)
	}
	if err := store.RebuildAfterRestart(ctx, bareExp); err != nil {
		t.Fatal(err)
	}
	bareNodes, _, _, err := store.LoadPlan(ctx, bareExp)
	if err != nil || len(bareNodes) != 1 || bareNodes[0].Status != PlanStatusPending {
		t.Fatalf("没有检查点也应把 in_progress 打回 pending：%+v %v", bareNodes, err)
	}
}

func TestPlanDagSurvivesReopen(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	expID := mustPlanExploration(t, d)
	store := d.PlanDAG()
	intentID, err := d.Exploration(expID).AddIntent(map[string]any{"text": "注入点"}, 0, nil, "planner")
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	node := &PlanNode{ExplorationID: expID, NodeID: intentID, Priority: 4}
	if err := store.UpsertNode(ctx, node); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := store.SetNodeStatus(ctx, expID, intentID, PlanStatusCompleted, 1); err != nil {
		d.Close()
		t.Fatal(err)
	}
	edge := &PlanEdge{ExplorationID: expID, FromNode: node.ID, ToNode: node.ID}
	// 自环写不进去。另建一个后续节点，确认边在重开后还在。
	nextID, err := d.Exploration(expID).AddIntent(map[string]any{"text": "拿凭据"}, 0, nil, "planner")
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	next := &PlanNode{ExplorationID: expID, NodeID: nextID}
	if err := store.UpsertNode(ctx, next); err != nil {
		d.Close()
		t.Fatal(err)
	}
	edge = &PlanEdge{ExplorationID: expID, FromNode: node.ID, ToNode: next.ID, Rel: PlanRelDependsOn}
	if err := store.UpsertEdge(ctx, edge); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if _, err := store.WriteCheckpoint(ctx, expID, 3, []byte(`{"frontier":[2]}`)); err != nil {
		d.Close()
		t.Fatal(err)
	}
	d.Close()

	d2 := openTestDB(t)
	defer d2.Close()
	t.Cleanup(func() { _, _ = d2.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	nodes, edges, ver, err := d2.PlanDAG().LoadPlan(ctx, expID)
	if err != nil || len(nodes) != 2 || len(edges) != 1 || ver != 2 {
		t.Fatalf("重开后计划应还在：nodes=%d edges=%d ver=%d err=%v", len(nodes), len(edges), ver, err)
	}
	if edges[0].FromNode != node.ID || edges[0].ToNode != next.ID || edges[0].Rel != PlanRelDependsOn {
		t.Fatalf("边在重开后变了：%+v", edges[0])
	}
	cp, err := d2.PlanDAG().LatestCheckpoint(ctx, expID)
	if err != nil || cp == nil || cp.RoundNo != 3 || !jsonObjectEqual(cp.Snapshot, []byte(`{"frontier":[2]}`)) {
		t.Fatalf("检查点在重开后应还在：%+v %v", cp, err)
	}
	other := mustPlanExploration(t, d2)
	otherNodes, _, _, err := d2.PlanDAG().LoadPlan(ctx, other)
	if err != nil || len(otherNodes) != 0 {
		t.Fatalf("别的探索不应看见这条计划：%d %v", len(otherNodes), err)
	}
}

func mustPlanExploration(t *testing.T, d *DB) int64 {
	t.Helper()
	id, err := d.CreateExploration("计划DAG", "串行链")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, id) })
	return id
}

func nodeIDs(nodes []*PlanNode) []int64 {
	out := make([]int64, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.NodeID)
	}
	return out
}

func containsNode(nodes []*PlanNode, nodeID int64) bool {
	for _, n := range nodes {
		if n.NodeID == nodeID {
			return true
		}
	}
	return false
}

func jsonObjectEqual(a, b []byte) bool {
	var left, right any
	if err := json.Unmarshal(a, &left); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &right); err != nil {
		return false
	}
	lb, _ := json.Marshal(left)
	rb, _ := json.Marshal(right)
	return bytes.Equal(lb, rb)
}

func otherPlanStatus(status string) string {
	if status == PlanStatusCompleted {
		return PlanStatusInProgress
	}
	return PlanStatusCompleted
}
