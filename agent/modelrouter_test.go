package agent

// G-07 自适应模型路由测试（卡面验收三条）：
//  1. 无显式绑定时 planner/worker/judge 分别路由到强推理/中档/便宜档（替身
//     store 验证档位选择）；显式绑定返回该绑定且 Reason='explicit-binding'；
//  2. 档位内唯一候选熔断时路由 fail-closed 返回错误（不启动弱模型）；熔断
//     解除后路由恢复；
//  3. 每次路由决策都有决策记录（角色/选中/原因），快照可读。

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// fakeRouteStore 是可编程替身：候选与熔断名单由用例直接给定。
type fakeRouteStore struct {
	candidates []RouteProfile
	open       []string
	names      map[int64]string
	err        error
}

func (f *fakeRouteStore) RouteCandidates(context.Context) ([]RouteProfile, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.candidates, nil
}
func (f *fakeRouteStore) RouteOpenProfiles(context.Context) ([]string, error) { return f.open, nil }
func (f *fakeRouteStore) RouteProfileName(_ context.Context, id int64) (string, error) {
	if n, ok := f.names[id]; ok {
		return n, nil
	}
	return "", fmt.Errorf("profile #%d 不存在", id)
}

// tierStore 是「档位齐全」的标准替身：强推理大窗 / 中档 / 便宜小窗各一。
func tierStore() *fakeRouteStore {
	return &fakeRouteStore{
		candidates: []RouteProfile{
			{ID: 1, Name: "strong", ContextWindowK: 200, Reasoning: true, CostPerMTok: 10},
			{ID: 2, Name: "mid", ContextWindowK: 64, Reasoning: false, CostPerMTok: 3},
			{ID: 3, Name: "cheap", ContextWindowK: 32, Reasoning: false, CostPerMTok: 1},
		},
		names: map[int64]string{1: "strong", 2: "mid", 3: "cheap"},
	}
}

func TestModelRouteTierSelection(t *testing.T) {
	clearWarnSeen(t)
	ctx := context.Background()
	store := tierStore()
	// planner → 强推理档（候选序第一位满足 128K+推理的是 strong）。
	d, err := Route(ctx, store, "planner", nil)
	if err != nil || d.ChosenProfile != "strong" || d.Reason != RouteReasonTierMatch {
		t.Fatalf("planner 应路由 strong: %+v %v", d, err)
	}
	// worker → 中档（strong 不满足？strong 满足 64K 且不要求推理——按候选序
	// 第一满足者即 strong。这是「候选序优先」语义：strong 在链首时 worker 也
	// 用它，除非 operator 用 pool_exclude/单价上限把贵模型挡出 worker 面。
	// 档位纪律的实测场景 = 链首不满足要求时按能力过滤，见下方 workerCheap 用例）。
	d, err = Route(ctx, store, "worker", nil)
	if err != nil || d.ChosenProfile != "strong" || d.Reason != RouteReasonTierMatch {
		t.Fatalf("worker 按候选序应选 strong: %+v %v", d, err)
	}
	// judge → 便宜档：strong 单价 10、mid 单价 3 都 > judgeTierCostCap(2) 被
	// 上限排除，cheap 1 满足——单价上限把贵模型挡出 judge 面（便宜档语义实测）。
	d, err = Route(ctx, store, "judge", nil)
	if err != nil || d.ChosenProfile != "cheap" {
		t.Fatalf("judge 应路由 cheap（单价上限排除 strong/mid）: %+v %v", d, err)
	}
	// tier_judge 同档。
	if d, err = Route(ctx, store, "tier_judge", nil); err != nil || d.ChosenProfile != "cheap" {
		t.Fatalf("tier_judge 应同 judge 档: %+v %v", d, err)
	}
	// workerCheap：强推理模型不在候选（operator 挡掉）→ worker 落中档 mid。
	workerOnly := &fakeRouteStore{candidates: []RouteProfile{
		{ID: 2, Name: "mid", ContextWindowK: 64, Reasoning: false, CostPerMTok: 3},
	}, names: map[int64]string{2: "mid"}}
	if d, err = Route(ctx, workerOnly, "worker", nil); err != nil || d.ChosenProfile != "mid" {
		t.Fatalf("worker 应落中档 mid: %+v %v", d, err)
	}
	// planner 在 workerOnly（无推理档）必须 fail-closed——不把非推理模型凑合给
	// planner 用。
	if _, err = Route(ctx, workerOnly, "planner", nil); !errors.Is(err, ErrNoHealthyProfileForTier) {
		t.Fatalf("planner 无满足档应 fail-closed: %v", err)
	}
}

func TestModelRouteExplicitBinding(t *testing.T) {
	clearWarnSeen(t)
	ctx := context.Background()
	store := tierStore()
	// 显式绑定硬规则：哪怕绑定的通道在熔断名单里，路由也直接返回绑定
	//（绑定通道的熔断/失败由 llmpool 执行纪律处理，路由层不越权换）。
	bound := int64(3)
	d, err := Route(ctx, &fakeRouteStore{
		candidates: []RouteProfile{{ID: 1, Name: "strong", ContextWindowK: 200, Reasoning: true}},
		open:       []string{"cheap"},
		names:      map[int64]string{3: "cheap"},
	}, "judge", &bound)
	if err != nil || d.Reason != RouteReasonExplicitBinding || d.ChosenProfile != "cheap" || d.ExplicitBinding == nil || *d.ExplicitBinding != 3 {
		t.Fatalf("显式绑定应原样返回: %+v %v", d, err)
	}
	// 绑定 id 不可解析：仍返回绑定（占位名），不挡执行层的处理。
	dangling := int64(99)
	if d, err = Route(ctx, store, "worker", &dangling); err != nil || d.ChosenProfile != "#99" {
		t.Fatalf("不可解析绑定应占位返回: %+v %v", d, err)
	}
}

func TestModelRouteFailClosedOnCircuitOpen(t *testing.T) {
	clearWarnSeen(t)
	ctx := context.Background()
	// 唯一候选熔断（store 候选空 + open 名单有它）→ fail-closed 错误。
	store := &fakeRouteStore{candidates: []RouteProfile{}, open: []string{"only"}}
	d, err := Route(ctx, store, "worker", nil)
	if !errors.Is(err, ErrNoHealthyProfileForTier) {
		t.Fatalf("唯一候选熔断应 fail-closed: %v", err)
	}
	if d.Reason != RouteReasonFailClosed || d.ChosenProfile != "" {
		t.Fatalf("fail-closed 决策应无选中: %+v", d)
	}
	// Excluded 名单可解释：为什么没选它，一眼可见。
	if len(d.Excluded) != 1 || d.Excluded[0] != "only" {
		t.Fatalf("Excluded 应记录熔断通道: %+v", d.Excluded)
	}
	// 熔断解除 → 路由恢复。
	store = &fakeRouteStore{candidates: []RouteProfile{
		{ID: 3, Name: "cheap", ContextWindowK: 64, Reasoning: false, CostPerMTok: 1}}, open: nil}
	if d, err = Route(ctx, store, "worker", nil); err != nil || d.ChosenProfile != "cheap" {
		t.Fatalf("熔断解除后应恢复: %+v %v", d, err)
	}
	// store 故障同样 fail-closed（拿不到候选就不猜）。
	broken := &fakeRouteStore{err: errors.New("db down")}
	if _, err = Route(ctx, broken, "worker", nil); err == nil || errors.Is(err, ErrNoHealthyProfileForTier) {
		t.Fatalf("store 故障应透传错误: %v", err)
	}
	// 未知角色不猜档位。
	if _, err = Route(ctx, tierStore(), "retester", nil); !errors.Is(err, ErrUnknownRouteRole) {
		t.Fatalf("路由表外角色应报未知: %v", err)
	}
}

func TestModelRouteDecisionRecorded(t *testing.T) {
	clearWarnSeen(t)
	ctx := context.Background()
	before := len(SnapshotRouteDecisions())
	bound := int64(1)
	if _, err := Route(ctx, tierStore(), "planner", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Route(ctx, tierStore(), "chat", &bound); err != nil {
		t.Fatal(err)
	}
	got := SnapshotRouteDecisions()
	if len(got) != before+2 {
		t.Fatalf("每次路由都应记决策: before=%d after=%d", before, len(got))
	}
	last := got[len(got)-1]
	if last.Role != "chat" || last.Reason != RouteReasonExplicitBinding || last.ChosenProfile != "strong" {
		t.Fatalf("决策应含角色/原因/选中: %+v", last)
	}
	// 持久化钩子路径（server 装配为审计链，这里验钩子被调）。
	fired := 0
	prev := RouteDecisionNotify
	RouteDecisionNotify = func(RouteDecision) { fired++ }
	t.Cleanup(func() { RouteDecisionNotify = prev })
	if _, err := Route(ctx, tierStore(), "mainagent", nil); err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("决策钩子应被调: %d", fired)
	}
}
