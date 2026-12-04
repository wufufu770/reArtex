package agent

// G-09 worker 情境瘦身测试：
//  1. BuildWorkerRoundContext 只装四块最小情境（意图目标 / 同簇相关资产 Top-10 /
//     近期发现 Top-3 / 上一轮结论），超量被截断；
//  2. 各块独立降级（没有锚定资产 / nil 依赖不炸，只瘦掉该块）；
//  3. e2e：worker 启动 user 消息带瘦身上下文、不再整包下发全量态势，且落一条
//     context-slim meter（验收 1 的可观测面）；graph_overview 拉取记 meter
//     context-pull:graph_overview（验收 1 的按需拉取 meter）；
//  4. planner 聚类块 Top-N 可配（settings planner_cluster_topn），其余簇不进提示词。

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// wcFixture 铺「任务 + 范围 + 锚定资产 + 12 个同词干 site 资产（3 个技术栈轮转
// → 3 个簇）+ 意图 + findings」。
type wcFixture struct {
	d        *db.DB
	task     *db.Task
	intent   *db.Node
	anchorID int64
	siteIDs  []int64
}

func newWCFixture(t *testing.T) *wcFixture {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })

	stamp := time.Now().UnixNano()
	root := fmt.Sprintf("wc-slim-%d.example.test", stamp)
	task, err := d.CreateTask("worker slim ctx", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	seedTaskScope(t, d, task.ID, "root_domain", root)

	// 锚定资产：范围内 service(http)，栈 nginx、词干 /app —— 与伴随资产同簇键
	//（"nginx|app"）。URL 载体类型是 service（本仓库无 'site' 类型）。
	var anchorID int64
	if err := d.QueryRow(`INSERT INTO assets(type, service_type, service_name, url, root_domain, technologies, task_ids, last_seen)
VALUES ('service', 'http', 'http', $1, $2, ARRAY['nginx']::text[], ARRAY[$3]::bigint[], now()) RETURNING id`,
		fmt.Sprintf("https://gw.%s/app", root), root, task.ID).Scan(&anchorID); err != nil {
		t.Fatal(err)
	}

	// 20 个同词干伴随 service(http) 资产：12 个 nginx（与锚定同簇 → 摘要截
	// Top-10）+ 4 apache + 4 iis（planner 聚类块共 3 簇，供 Top-N 验证）。
	stacks := []string{}
	for i := 0; i < 12; i++ {
		stacks = append(stacks, "nginx")
	}
	for i := 0; i < 4; i++ {
		stacks = append(stacks, "apache", "iis")
	}
	siteIDs := make([]int64, 0, len(stacks))
	for i, st := range stacks {
		var id int64
		if err := d.QueryRow(`INSERT INTO assets(type, service_type, service_name, url, root_domain, technologies, task_ids, last_seen)
VALUES ('service', 'http', 'http', $1, $2, ARRAY[$4]::text[], ARRAY[$3]::bigint[], now()) RETURNING id`,
			fmt.Sprintf("https://svc%d.%s/app%d", i, root, i), root, task.ID, st).Scan(&id); err != nil {
			t.Fatal(err)
		}
		siteIDs = append(siteIDs, id)
	}
	t.Cleanup(func() {
		all := append([]int64{anchorID}, siteIDs...)
		d.Exec(`DELETE FROM assets WHERE id=ANY($1::bigint[])`, all)
	})

	// 意图节点：text + asset_ids=[anchor]。
	exp := d.Exploration(task.ExplorationID)
	intentID, err := exp.AddNode(db.KindIntent, map[string]any{
		"text": "探索 wc 目标", "asset_ids": []int64{anchorID},
	}, 5, "open", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := exp.GetNode(intentID)
	if err != nil {
		t.Fatal(err)
	}

	// 4 条 finding（验收 Top-3 截断：只回 3 条最新的）。finding 合法状态是
	// pending/confirmed/dismissed（ck_node_state），不是 open。
	for i := 0; i < 4; i++ {
		if _, err := exp.AddNode(db.KindFinding, map[string]any{
			"summary": fmt.Sprintf("wc-finding-%d", i),
		}, 5, "pending", "worker", nil); err != nil {
			t.Fatal(err)
		}
	}
	return &wcFixture{d: d, task: task, intent: intent, anchorID: anchorID, siteIDs: siteIDs}
}

func TestWorkerRoundContextSlimBlocks(t *testing.T) {
	fx := newWCFixture(t)
	tsx := NewToolSet(fx.d.Exploration(fx.task.ExplorationID), "worker")
	tsx.SetTaskID(fx.task.ID)
	tsx.SetAssetStore(fx.d.Assets(), fx.d.Companies())

	rc := BuildWorkerRoundContext(tsx, fx.d.Assets(), fx.task.ID, fx.intent)
	if rc.IntentGoal != "探索 wc 目标" {
		t.Fatalf("意图目标块: %q", rc.IntentGoal)
	}
	// 同簇相关资产：12 个伴随资产截到 Top-10，锚定资产本身不重复出现。
	if len(rc.RelevantAssets) != 10 {
		t.Fatalf("同簇资产应截到 Top-10: %d", len(rc.RelevantAssets))
	}
	for _, s := range rc.RelevantAssets {
		if !strings.HasPrefix(s, "#") || !strings.Contains(s, "/app") {
			t.Fatalf("摘要应是一行资产（id + URL 词干）: %s", s)
		}
		if strings.Contains(s, fmt.Sprintf("#%d ", fx.anchorID)) {
			t.Fatalf("锚定资产不应重复进摘要: %s", s)
		}
	}
	// 近期发现：4 条截到 Top-3（id 降序——最新的 3 条）。
	if len(rc.PriorFindings) != 3 {
		t.Fatalf("近期发现应截到 Top-3: %d", len(rc.PriorFindings))
	}
	// 渲染块带按需拉取的指引与原纪律段。
	rendered := renderWorkerSlimContext(rc)
	for _, want := range []string{"graph_overview", "发散是好事", "wc-finding-"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("瘦身上下文缺 %q: %s", want, rendered)
		}
	}
}

// TestWorkerRoundContextDegradesPerBlock 各块独立降级：意图无锚定资产 →
// RelevantAssets 空但不炸；nil 依赖 → 全空结构。
func TestWorkerRoundContextDegradesPerBlock(t *testing.T) {
	fx := newWCFixture(t)
	// 意图去锚：无 asset_ids ⇒ 只瘦掉同簇块。
	noAnchor, err := fx.d.Exploration(fx.task.ExplorationID).AddNode(db.KindIntent,
		map[string]any{"text": "无锚意图"}, 5, "open", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	node, err := fx.d.Exploration(fx.task.ExplorationID).GetNode(noAnchor)
	if err != nil {
		t.Fatal(err)
	}
	tsx := NewToolSet(fx.d.Exploration(fx.task.ExplorationID), "worker")
	tsx.SetTaskID(fx.task.ID)
	rc := BuildWorkerRoundContext(tsx, fx.d.Assets(), fx.task.ID, node)
	if rc.IntentGoal != "无锚意图" || len(rc.RelevantAssets) != 0 {
		t.Fatalf("无锚意图应只瘦掉同簇块: %+v", rc)
	}
	// nil ToolSet / nil intent：不炸，全空。
	empty := BuildWorkerRoundContext(nil, nil, 0, nil)
	if empty.IntentGoal != "" || len(empty.RelevantAssets) != 0 || len(empty.PriorFindings) != 0 {
		t.Fatalf("nil 依赖应全空降级: %+v", empty)
	}
	// 渲染对 nil/空结构也只出纪律段。
	if r := renderWorkerSlimContext(nil); !strings.Contains(r, "发散是好事") {
		t.Fatal("nil 结构渲染也应保留纪律段")
	}
}

// launchCaptureProvider 在 promptCaptureProvider 之上加记【最后一条 user 输入】
// —— 瘦身上下文走的是启动 user 消息（不是 system）。
type launchCaptureProvider struct {
	promptCaptureProvider
	inputs []string
}

func (p *launchCaptureProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.promptCaptureProvider.record(req)
	if len(req.Messages) > 0 {
		last := req.Messages[len(req.Messages)-1]
		var sb strings.Builder
		for _, b := range last.Content {
			sb.WriteString(b.Text)
		}
		p.inputs = append(p.inputs, sb.String())
	}
	return p.promptCaptureProvider.Stream(ctx, req)
}

func lastInput(t *testing.T, p *launchCaptureProvider) string {
	t.Helper()
	if len(p.inputs) == 0 {
		t.Fatal("provider 没收到 user 输入：worker 没有真正跑起来")
	}
	return p.inputs[len(p.inputs)-1]
}

// TestWorkerRoundContextSlimReplacesFullOverview e2e：启动 user 消息是瘦身影，
// 全量态势块不再整包出现；同时落 context-slim meter。
func TestWorkerRoundContextSlimReplacesFullOverview(t *testing.T) {
	fx := newWCFixture(t)
	prov := &launchCaptureProvider{}
	w := NewWorker(prov, "fixture-model", t.TempDir(), nil, 100000, 2)
	if _, _, err := w.Execute(context.Background(), "worker", fx.task.ID, fx.d.Assets(),
		fx.d.Exploration(fx.task.ExplorationID), fx.intent, nil, nil, nil, nil); err != nil {
		t.Fatalf("worker run: %v", err)
	}
	input := lastInput(t, prov)
	if !strings.Contains(input, "本轮工作情境") || !strings.Contains(input, "发散是好事") {
		t.Fatalf("启动消息应是瘦身上下文: %.200s", input)
	}
	if strings.Contains(input, "【全局探索态势") {
		t.Fatal("启动消息不应再整包下发全量态势（G-09 瘦身）")
	}
	// meter：context-slim 落 activity。
	var n int
	if err := fx.d.QueryRow(`SELECT count(*) FROM activity WHERE kind='meter' AND summary='context-slim'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatal("worker 启动应落 context-slim meter")
	}
}

// TestGraphOverviewPullMetered 按需拉取的读工具有 meter 记录（验收 1）。
func TestGraphOverviewPullMetered(t *testing.T) {
	fx := newWCFixture(t)
	tsx := NewToolSet(fx.d.Exploration(fx.task.ExplorationID), "worker")
	tsx.SetTaskID(fx.task.ID)
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: fx.task.ID})
	tool := tsx.graphOverview()
	if _, err := tool.Call(ctx, []byte("{}"), nil); err != nil {
		t.Fatalf("graph_overview: %v", err)
	}
	var n, m int
	if err := fx.d.QueryRow(`SELECT count(*) FROM activity WHERE kind='meter' AND summary='context-pull:graph_overview'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatal("graph_overview 拉取应记 meter")
	}
	// metadata 带体量（bytes），供「瘦身是否把成本转嫁成工具调用」审计。
	if err := fx.d.QueryRow(`SELECT count(*) FROM activity WHERE kind='meter' AND summary='context-pull:graph_overview' AND metadata::text LIKE '%bytes%'`).Scan(&m); err != nil {
		t.Fatal(err)
	}
	if m != n {
		t.Fatalf("meter 应带 bytes 体量: n=%d m=%d", n, m)
	}
}

// TestPlannerClusterBlockSettingsKey 验证 planner 聚类块的 Top-N 从 settings 读取
// （N 可配）：夹具 3 簇 → 默认出 3；配 2 后只出 2 簇（其余簇不进提示词）。
func TestPlannerClusterBlockSettingsKey(t *testing.T) {
	fx := newWCFixture(t)
	tsx := NewToolSet(fx.d.Exploration(fx.task.ExplorationID), "planner")
	tsx.SetTaskID(fx.task.ID)
	tsx.SetAssetStore(fx.d.Assets(), fx.d.Companies())

	// 未测资产 = 12 个 site（没有 fact 锚点覆盖）→ 3 簇（3 技术栈同词干）。
	block := tsx.plannerClusterBlock(fx.task.ID)
	if !strings.Contains(block, "Top-3 簇") {
		t.Fatalf("默认应出全量 3 簇: %s", block)
	}
	// N 可配：settings 配 2 → 只 2 簇渲染，第 3 簇不进提示词。
	if err := fx.d.SetSetting(clusterTopNSetting, "2"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fx.d.Exec(`DELETE FROM settings WHERE key=$1`, clusterTopNSetting) })
	block2 := tsx.plannerClusterBlock(fx.task.ID)
	if !strings.Contains(block2, "Top-2 簇") {
		t.Fatalf("settings 配 2 后应只出 Top-2: %s", block2)
	}
	// 坏值回落默认（0/负/非数字不炸、不空块）。
	for _, bad := range []string{"0", "-3", "abc"} {
		if err := fx.d.SetSetting(clusterTopNSetting, bad); err != nil {
			t.Fatal(err)
		}
		if b := tsx.plannerClusterBlock(fx.task.ID); !strings.Contains(b, "Top-") {
			t.Fatalf("坏配置 %q 应回落默认而不是空/异常块: %s", bad, b)
		}
	}
}
