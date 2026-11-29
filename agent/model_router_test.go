package agent

import (
	"errors"
	"testing"

	"github.com/Autumn-27/artex/llmpool"
)

// D-04-W4（0.15.136）：角色模型路由——纯选择层四路径真值表。
// Pool 用测试桩成员（Router 只做选择，从不执行 Prov——成员的 Prov 字段保持
// nil 以钉住「选择层不执行」的边界：任何误用（调 Prov）都会 nil-deref 暴露）。

// routerMembers 造一条四成员三级链：
//
//	m1(ID1) ─┐ 同级（链头档，RankActive）
//	m1b(ID2) ┘
//	m2(ID3)      中档（RankActive-1）
//	m3(ID4)      底档（RankActive-2）
func routerMembers() []*llmpool.Member {
	head := llmpool.RankActive
	return []*llmpool.Member{
		{ID: 1, Name: "head-a", Model: "m-head-a", Rank: head},
		{ID: 2, Name: "head-b", Model: "m-head-b", Rank: head},
		{ID: 3, Name: "mid", Model: "m-mid", Rank: head - 1},
		{ID: 4, Name: "bottom", Model: "m-bottom", Rank: head - 2},
	}
}

func routerByName(t *testing.T, r *ModelRouter, role ModelRole) *llmpool.Member {
	t.Helper()
	m, err := r.Pick(role)
	if err != nil {
		t.Fatalf("Pick(%s): %v", role, err)
	}
	return m
}

// TestModelRouterBasePickHead：无绑定无失败 → 链头（现有顺序第一位）。
func TestModelRouterBasePickHead(t *testing.T) {
	r := NewModelRouter(llmpool.New(routerMembers(), nil, nil), nil)
	if got := routerByName(t, r, RoleWorker); got.Name != "head-a" {
		t.Errorf("基线应选链头 head-a，实际 %s", got.Name)
	}
}

// TestModelRouterBindingNeverSwitches：显式绑定永不换（G-07 同款硬规则）——
// 失败记录（429）不得改写绑定角色；绑定指向不存在的 profile 时 fail-closed。
func TestModelRouterBindingNeverSwitches(t *testing.T) {
	r := NewModelRouter(llmpool.New(routerMembers(), nil, nil), map[ModelRole]int64{RoleWorker: 4})
	if got := routerByName(t, r, RoleWorker); got.ID != 4 {
		t.Fatalf("绑定 worker→#4 应恒选 #4，实际 #%d", got.ID)
	}
	// 429 失败也不换（绑定优先于失败策略）。
	r.Report(RoleWorker, WorkerFailure{Kind: ErrRateLimited, Retryable: true, Next: NextRetryOtherModel})
	if got := routerByName(t, r, RoleWorker); got.ID != 4 {
		t.Errorf("绑定角色失败后仍应选 #4，实际 #%d", got.ID)
	}
	// 绑定指向链外 profile：fail-closed 报错，不静默顶默认。
	bad := NewModelRouter(llmpool.New(routerMembers(), nil, nil), map[ModelRole]int64{RoleJudge: 99})
	if _, err := bad.Pick(RoleJudge); !errors.Is(err, ErrNoRouteMember) {
		t.Errorf("绑定 profile 不在链中应 ErrNoRouteMember，实际 %v", err)
	}
}

// TestModelRouterRateLimitedSameRankSwitch：RATE_LIMITED → 同级换员——链头档
// 的两个同级成员互换；同级无人时顺延往下。
func TestModelRouterRateLimitedSameRankSwitch(t *testing.T) {
	r := NewModelRouter(llmpool.New(routerMembers(), nil, nil), nil)
	first := routerByName(t, r, RolePlanner)
	if first.Name != "head-a" {
		t.Fatalf("首选应 head-a，实际 %s", first.Name)
	}
	r.Report(RolePlanner, WorkerFailure{Kind: ErrRateLimited, Retryable: true, Next: NextRetryOtherModel})
	second := routerByName(t, r, RolePlanner)
	if second.Name != "head-b" {
		t.Errorf("429 后应同级换员 head-b，实际 %s", second.Name)
	}
	// 链尾无同级、无顺延 → fail-closed。
	tail := NewModelRouter(llmpool.New([]*llmpool.Member{
		{ID: 4, Name: "bottom", Rank: llmpool.RankActive - 2},
	}, nil, nil), nil)
	routerByName(t, tail, RolePlanner)
	tail.Report(RolePlanner, WorkerFailure{Kind: ErrRateLimited, Retryable: true})
	if _, err := tail.Pick(RolePlanner); !errors.Is(err, ErrNoRouteMember) {
		t.Errorf("单成员 429 应 fail-closed，实际 %v", err)
	}
}

// TestModelRouterModelErrDowngrade：MODEL_ERROR 软失败 → 降一档——逐级下探，
// 到底 fail-closed；硬失败（Retryable=false）不换员直接 fail-closed。
func TestModelRouterModelErrDowngrade(t *testing.T) {
	r := NewModelRouter(llmpool.New(routerMembers(), nil, nil), nil)
	soft := WorkerFailure{Kind: ErrModelError, Retryable: true, Next: NextRetryOtherModel}
	routerByName(t, r, RolePlanner) // head-a
	r.Report(RolePlanner, soft)
	if got := routerByName(t, r, RolePlanner); got.Name != "mid" {
		t.Errorf("模型软失败应降一档到 mid，实际 %s", got.Name)
	}
	r.Report(RolePlanner, soft)
	if got := routerByName(t, r, RolePlanner); got.Name != "bottom" {
		t.Errorf("再降一档应到 bottom，实际 %s", got.Name)
	}
	r.Report(RolePlanner, soft)
	if _, err := r.Pick(RolePlanner); !errors.Is(err, ErrNoRouteMember) {
		t.Errorf("降到底应 fail-closed，实际 %v", err)
	}
	// 硬失败（401/400 形态）：Retryable=false → 不得再选成员。
	hard := NewModelRouter(llmpool.New(routerMembers(), nil, nil), nil)
	routerByName(t, hard, RolePlanner)
	hard.Report(RolePlanner, WorkerFailure{Kind: ErrModelError, Retryable: false, Next: NextFail})
	if _, err := hard.Pick(RolePlanner); !errors.Is(err, ErrNoRouteMember) {
		t.Errorf("不可重试失败应 fail-closed，实际 %v", err)
	}
}

// TestModelRouterOtherRetryableSequential：其它可重试失败（TIMEOUT——检查点
// 续跑）顺延换员；Clear 后回基线链头。
func TestModelRouterOtherRetryableSequential(t *testing.T) {
	r := NewModelRouter(llmpool.New(routerMembers(), nil, nil), nil)
	routerByName(t, r, RolePlanner)
	r.Report(RolePlanner, WorkerFailure{Kind: ErrTimeout, Retryable: true, Next: NextRetryCheckpoint})
	if got := routerByName(t, r, RolePlanner); got.Name != "head-b" {
		t.Errorf("TIMEOUT 顺延应到 head-b，实际 %s", got.Name)
	}
	// 成功清账 → 回基线链头。
	r.Clear(RolePlanner)
	if got := routerByName(t, r, RolePlanner); got.Name != "head-a" {
		t.Errorf("Clear 后应回链头 head-a，实际 %s", got.Name)
	}
}

// TestModelRouterFailClosedNilPool：nil Pool / 空链一律 fail-closed（卡面④：
// 返回 error 不静默顶默认）。
func TestModelRouterFailClosedNilPool(t *testing.T) {
	if _, err := NewModelRouter(nil, nil).Pick(RoleWorker); !errors.Is(err, ErrNoRouteMember) {
		t.Errorf("nil pool 应 ErrNoRouteMember，实际 %v", err)
	}
	if _, err := NewModelRouter(llmpool.New(nil, nil, nil), nil).Pick(RoleWorker); !errors.Is(err, ErrNoRouteMember) {
		t.Errorf("空链（New 返回 nil pool）应 ErrNoRouteMember，实际 %v", err)
	}
}
