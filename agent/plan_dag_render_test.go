package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// D-02 第二批（0.15.127）：planner 唤醒 prompt 的 DAG 进度块渲染。
// PG 用例（无库自动跳过）；空 DAG / 无库形态必须返回空串（不改既有 prompt）。

func newRenderTestStore(t *testing.T) *db.ExplorationStore {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	expID, err := pg.CreateExploration("DAG 渲染测试", "验证进度块")
	if err != nil {
		t.Fatalf("建探索失败: %v", err)
	}
	return pg.Exploration(expID)
}

func TestRenderPlanDagProgressEmptyIsSilent(t *testing.T) {
	ts := newRenderTestStore(t)
	if got := renderPlanDagProgress(ts); got != "" {
		t.Fatalf("空 DAG 应返回空串，得到 %q", got)
	}
	if got := renderPlanDagProgress(nil); got != "" {
		t.Fatalf("nil store 应返回空串，得到 %q", got)
	}
}

func TestRenderPlanDagProgressSections(t *testing.T) {
	ts := newRenderTestStore(t)
	pg := ts.DB()
	ps := pg.Plan(ts.ID())

	iRunning, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "正在拿凭据"}, 5, "running", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	iReady, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "横向移动"}, 7, "open", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	iFailed, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "爆破失败"}, 3, "stopped", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	iBlocked, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "被前置挡住"}, 9, "open", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodeSummaries := map[int64]string{
		iRunning: "正在拿凭据",
		iReady:   "横向移动",
		iFailed:  "爆破失败",
		iBlocked: "被前置挡住",
	}
	t.Cleanup(func() {
		for _, id := range []int64{iRunning, iReady, iFailed, iBlocked} {
			_ = ts.SetNodeState(id, "deleted")
		}
	})
	for _, n := range []*db.PlanNode{
		{NodeID: iRunning, Priority: 5},
		{NodeID: iReady, Priority: 7},
		{NodeID: iFailed, Priority: 3},
		{NodeID: iBlocked, Priority: 9},
	} {
		// 镜像 payload 带摘要（生产路径由 addOneIntent 从意图 payload 带过来）。
		pl, merr := json.Marshal(map[string]any{"summary": nodeSummaries[n.NodeID]})
		if merr != nil {
			t.Fatalf("marshal: %v", merr)
		}
		n.Payload = json.RawMessage(pl)
		if err := ps.UpsertNode(n); err != nil {
			t.Fatalf("镜像写入: %v", err)
		}
	}
	// iBlocked 依赖 iRunning（未完成）→ 不进「可派」。边的两端是 plan_nodes
	// 代理 id（不是意图节点 id）——LoadPlan 建映射后连边。
	nodes, _, _, err := ps.LoadPlan()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	planID := map[int64]int64{}
	for _, n := range nodes {
		planID[n.NodeID] = n.ID
	}
	if err := ps.AddEdge(planID[iRunning], planID[iBlocked], "depends_on"); err != nil {
		t.Fatalf("边: %v", err)
	}
	// 每轮入口的对齐：把权威态灌进镜像（running/stopped → in_progress/failed）。
	if err := ps.RebuildAfterRestart(); err != nil {
		t.Fatalf("对齐: %v", err)
	}

	got := renderPlanDagProgress(ts)
	for _, want := range []string{"进行中", "下一步可派", "已失败", "正在拿凭据", "横向移动", "爆破失败"} {
		if !strings.Contains(got, want) {
			t.Fatalf("进度块缺 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "被前置挡住") {
		t.Fatalf("被前置挡住的节点不应出现在「可派」里:\n%s", got)
	}
}
