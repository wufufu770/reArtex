package db

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Plan DAG 读写层（D-02）。PG 用例：无库自动跳过（仓库通用模式）。

func newPlanTestStore(t *testing.T) (*DB, *ExplorationStore, *PlanStore) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	// 幂等：连续应用第二次不报错。
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema 第二次应用应幂等: %v", err)
	}
	expID, err := d.CreateExploration("plan-dag 测试探索", "验证 Plan DAG")
	if err != nil {
		t.Fatalf("建探索失败: %v", err)
	}
	return d, d.Exploration(expID), d.Plan(expID)
}

func planTestIntentNode(t *testing.T, st *ExplorationStore, text string) int64 {
	t.Helper()
	id, err := st.AddNode(KindIntent, map[string]any{"text": text}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图节点失败: %v", err)
	}
	return id
}

// TestPlanDagUpsertAndCas：UpsertNode + SetNodeStatus 的乐观并发语义。
// 冲突必须显式报 ErrPlanVersionConflict（禁止 last-write-wins）。
func TestPlanDagUpsertAndCas(t *testing.T) {
	_, st, ps := newPlanTestStore(t)
	nodeID := planTestIntentNode(t, st, "注入点获取")

	if err := ps.UpsertNode(&PlanNode{NodeID: nodeID, Priority: 7, MaxRetries: 3}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	nodes, _, ver, err := ps.LoadPlan()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("load: %v nodes=%d", err, len(nodes))
	}
	if nodes[0].Status != PlanNodePending || nodes[0].Version != 1 || ver != 1 {
		t.Fatalf("初始应为 pending/1: %+v ver=%d", nodes[0], ver)
	}

	// 正常 CAS：v1 → in_progress，version+1。
	if err := ps.SetNodeStatus(nodeID, PlanNodeInProgress, 1, false); err != nil {
		t.Fatalf("CAS 成功路径: %v", err)
	}
	// 旧版本再写 → 冲突。
	if err := ps.SetNodeStatus(nodeID, PlanNodeCompleted, 1, false); !errors.Is(err, ErrPlanVersionConflict) {
		t.Fatalf("旧版本写入应报版本冲突，得到 %v", err)
	}
	// 新版本写 → 成功，retries_used 递增。
	if err := ps.SetNodeStatus(nodeID, PlanNodeFailed, 2, true); err != nil {
		t.Fatalf("CAS v2: %v", err)
	}
	nodes, _, _, err = ps.LoadPlan()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("load2: %v nodes=%d", err, len(nodes))
	}
	if nodes[0].Status != PlanNodeFailed || nodes[0].Version != 3 || nodes[0].RetriesUsed != 1 {
		t.Fatalf("终态应为 failed/3/retries=1: %+v", nodes[0])
	}
	// 权威写（expectVersion<0）跳过版本校验。
	if err := ps.SetNodeStatus(nodeID, PlanNodePending, -1, false); err != nil {
		t.Fatalf("权威写: %v", err)
	}
}

// TestPlanDagReadyNodes：依赖门——前置全部 completed 才放行；没门槛的 pending
// 立即可派；priority DESC, id ASC 排序。
func TestPlanDagReadyNodes(t *testing.T) {
	_, st, ps := newPlanTestStore(t)
	first := planTestIntentNode(t, st, "第一步：注入点")
	second := planTestIntentNode(t, st, "第二步：拿凭据")
	third := planTestIntentNode(t, st, "第三步：横向")

	mustUpsert := func(nodeID int64, pri int) {
		t.Helper()
		if err := ps.UpsertNode(&PlanNode{NodeID: nodeID, Priority: pri}); err != nil {
			t.Fatalf("upsert %d: %v", nodeID, err)
		}
	}
	mustUpsert(first, 10)
	mustUpsert(second, 20)
	mustUpsert(third, 30)
	// third depends_on second depends_on first（from=前置，to=依赖方）。
	// 用 EdgeByNodeIDs 走业务节点 id 语义——AddEdge 收 plan_nodes 代理 id，
	// 直接传意图节点 id 是 ID 空间混用缺陷（两序列撞号会让 FK「偶然通过」，
	// 2026-11-28 实证；修复后无论序列如何推进都不依赖撞号）。
	if err := ps.EdgeByNodeIDs(first, second, "depends_on"); err != nil {
		t.Fatalf("edge1: %v", err)
	}
	if err := ps.EdgeByNodeIDs(second, third, "depends_on"); err != nil {
		t.Fatalf("edge2: %v", err)
	}
	// 边界：无镜像行的节点建边必须报可读错误（不得静默建边到不存在的端点）。
	if err := ps.EdgeByNodeIDs(first, 999999999, "depends_on"); err == nil || !strings.Contains(err.Error(), "plan_nodes 镜像行") {
		t.Fatalf("无镜像端点应报镜像缺失错误，得到 %v", err)
	}

	// 初始：三个都 pending，但只有 first 无前置（second/third 的前置未完成）。
	ready, err := ps.ReadyNodes(10)
	if err != nil || len(ready) != 1 || ready[0].NodeID != first {
		t.Fatalf("初始只有 first 可派: %v %+v", err, ready)
	}
	// first completed → second 放行；third 仍被 second 挡住。
	if err := ps.SetNodeStatus(first, PlanNodeCompleted, -1, false); err != nil {
		t.Fatal(err)
	}
	ready, err = ps.ReadyNodes(10)
	if err != nil || len(ready) != 1 || ready[0].NodeID != second {
		t.Fatalf("first 完成后只有 second 可派: %v %+v", err, ready)
	}
	// second completed → third 放行（priority 排序只在一个可派集合内生效）。
	if err := ps.SetNodeStatus(second, PlanNodeCompleted, -1, false); err != nil {
		t.Fatal(err)
	}
	ready, err = ps.ReadyNodes(10)
	if err != nil || len(ready) != 1 || ready[0].NodeID != third {
		t.Fatalf("second 完成后只有 third 可派: %v %+v", err, ready)
	}
}

// TestPlanDagCheckpoint：写检查点 + 最新读取；快照是加速不是权威。
func TestPlanDagCheckpoint(t *testing.T) {
	_, _, ps := newPlanTestStore(t)
	if cp, _ := ps.LatestCheckpoint(); cp != nil {
		t.Fatalf("空 DAG 不应有检查点: %+v", cp)
	}
	snap, _ := json.Marshal(map[string]any{"nodes": []map[string]any{{"id": 1, "status": "pending", "version": 1}}})
	id1, err := ps.WriteCheckpoint(3, snap)
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if _, err = ps.WriteCheckpoint(5, snap); err != nil {
		t.Fatalf("checkpoint2: %v", err)
	}
	cp, err := ps.LatestCheckpoint()
	if err != nil || cp == nil {
		t.Fatalf("latest: %v", err)
	}
	if cp.ID == id1 || cp.RoundNo != 5 {
		t.Fatalf("应取 round_no 最高的检查点: %+v (首个=%d)", cp, id1)
	}
	var got map[string]any
	if err := json.Unmarshal(cp.Snapshot, &got); err != nil || len(got) == 0 {
		t.Fatalf("快照应原样回读: %v", err)
	}
}

// TestPlanDagRebuildAfterRestart：重启回位以 exploration_nodes 权威 state 为准，
// 检查点/plan 侧旧状态只是加速——done 回 completed、open 回 pending、
// stopped 回 failed、goal met 回 completed。
func TestPlanDagRebuildAfterRestart(t *testing.T) {
	_, st, ps := newPlanTestStore(t)
	iDone := planTestIntentNode(t, st, "已完成意图")
	iOpen := planTestIntentNode(t, st, "未开跑意图")
	iStuck := planTestIntentNode(t, st, "卡死意图")
	iStopped := planTestIntentNode(t, st, "被停意图")
	gMet, err := st.AddNode(KindGoal, map[string]any{"text": "目标", "criteria": "验证 Plan DAG 回位"}, 0, "met", "test", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []int64{iDone, iOpen, iStuck, iStopped, gMet} {
		if err := ps.UpsertNode(&PlanNode{NodeID: id}); err != nil {
			t.Fatal(err)
		}
	}
	// plan 侧的旧状态：iDone 记成 in_progress（重启前没来得及写）、
	// iStuck 记成 in_progress（卡死）、iOpen 记成 in_progress（误记）。
	for _, id := range []int64{iDone, iOpen, iStuck, iStopped} {
		if err := ps.SetNodeStatus(id, PlanNodeInProgress, -1, false); err != nil {
			t.Fatal(err)
		}
	}
	// 权威面：iDone 实际已 done；iStuck 实际 stopped；iStopped 实际 exhausted；goal 已 met。
	for _, pair := range []struct {
		id    int64
		state string
	}{{iDone, "done"}, {iStuck, "stopped"}, {iStopped, "exhausted"}, {gMet, "met"}} {
		if err := st.SetNodeState(pair.id, pair.state); err != nil {
			t.Fatalf("权威态改写 %d→%s: %v", pair.id, pair.state, err)
		}
	}

	if err := ps.RebuildAfterRestart(); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	nodes, _, _, err := ps.LoadPlan()
	if err != nil {
		t.Fatal(err)
	}
	byNode := map[int64]string{}
	for _, n := range nodes {
		byNode[n.NodeID] = n.Status
	}
	want := map[int64]string{
		iDone:    PlanNodeCompleted,
		iOpen:    PlanNodePending,
		iStuck:   PlanNodeFailed,
		iStopped: PlanNodeFailed,
		gMet:     PlanNodeCompleted,
	}
	for id, w := range want {
		if byNode[id] != w {
			t.Fatalf("node %d 应为 %s，得到 %s", id, w, byNode[id])
		}
	}
}
