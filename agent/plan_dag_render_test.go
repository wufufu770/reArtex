package agent

import (
	"encoding/json"
	"strconv"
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
	// 进行中分组降级为 id-only（TOK-2a）：只出现 #<id>，摘要文本改由上方本轮态势
	// 的 running_intents 承载，不应在 DAG 进度块里重复。
	runningLine := "    - #" + strconv.FormatInt(iRunning, 10) + "\n"
	if !strings.Contains(got, "进行中（仅 #id；summary/血缘见上方本轮态势 running_intents；paused 不在其中，需 node_detail(id) 查）：") {
		t.Fatalf("进行中分组标题缺说明:\n%s", got)
	}
	if !strings.Contains(got, runningLine) {
		t.Fatalf("进行中应只列 #%d:\n%s", iRunning, got)
	}
	if strings.Contains(got, "正在拿凭据") {
		t.Fatalf("进行中节点的 summary 不应再出现在 DAG 进度块:\n%s", got)
	}
	// 「下一步可派」与「已失败」两桶逐字不变（回归护栏）。
	readyLine := "    - #" + strconv.FormatInt(iReady, 10) + " 「横向移动」\n"
	failedLine := "    - #" + strconv.FormatInt(iFailed, 10) + " 「爆破失败」\n"
	for _, want := range []string{
		"  下一步可派（前置已满足）：\n" + readyLine,
		"  已失败（勿原样重派，先看原因）：\n" + failedLine,
		"据此派活：只派「下一步可派」里的步骤；进行中的等它的产出 fact；失败项先判原因再决定重试或换路。",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("进度块缺/变形 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "被前置挡住") {
		t.Fatalf("被前置挡住的节点不应出现在「可派」里:\n%s", got)
	}
}

// paused 意图在 PlanStatusForIntentState 里同样映射为 in_progress，但权威态势的
// running_intents 只收 state==running：DAG 块仍要列出它的 #id，摘要不重复注入，
// 引导语给出 node_detail(id) 的查询路径。
func TestRenderPlanDagProgressInProgressPausedIDOnly(t *testing.T) {
	ts := newRenderTestStore(t)
	pg := ts.DB()
	ps := pg.Plan(ts.ID())
	iPaused, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "等待审批暂停"}, 4, "paused", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.SetNodeState(iPaused, "deleted") })
	pl, merr := json.Marshal(map[string]any{"summary": "等待审批暂停"})
	if merr != nil {
		t.Fatalf("marshal: %v", merr)
	}
	if err := ps.UpsertNode(&db.PlanNode{NodeID: iPaused, Priority: 4, Payload: json.RawMessage(pl)}); err != nil {
		t.Fatalf("镜像写入: %v", err)
	}
	if err := ps.RebuildAfterRestart(); err != nil {
		t.Fatalf("对齐: %v", err)
	}
	got := renderPlanDagProgress(ts)
	if !strings.Contains(got, "    - #"+strconv.FormatInt(iPaused, 10)+"\n") {
		t.Fatalf("paused 意图应只以 #id 出现在进行中:\n%s", got)
	}
	if strings.Contains(got, "等待审批暂停") {
		t.Fatalf("paused 意图的 summary 不应再出现在 DAG 进度块:\n%s", got)
	}
	if !strings.Contains(got, "node_detail(id)") {
		t.Fatalf("进行中说明应指引 paused 用 node_detail(id) 查:\n%s", got)
	}
	if !strings.Contains(got, "据此派活：只派「下一步可派」里的步骤；进行中的等它的产出 fact；失败项先判原因再决定重试或换路。") {
		t.Fatalf("块尾引导语不完整:\n%s", got)
	}
}
