package agent

import (
	"errors"
	"fmt"
	"sync"

	"github.com/Autumn-27/artex/llmpool"
)

// 角色模型路由（D-04-W4，0.15.136）：角色 → Pool 成员的选择层。
//
// ══ 就位状态声明（卡面停止条件的核对结论，2026-11-29）══
//
// 本 Router 按「新增选择层」交付，【未接线】。核对证据：
//  1. 现有 Provider 注入语义是 taskLLMRuntime.current() 的四级解析
//     （server/task_llm.go:119）：agentBindingProvider（显式绑定）→ role_policy
//     lane → 任务链 → 全局。任何 Router 接线都必须改这个函数的解析序与结构
//     ——卡面停止条件明示「若接线点需要改 Provider 注入语义（而非新增选择层），
//     停止报告——那是结构变更，需拆独立评审」，本批按此停止接线。
//  2. role_policy（server/role_policy.go，P2 分层经济）已实现「角色→档位 +
//     按失败分类换员/重派」（lane 游标、重派上限、决策槽位结构性禁止降级）。
//     Router 若并行接线会形成双选择权威——违反单一真相源纪律。
//  3. Router 选出的成员若被调用方直接执行（member.Prov）会绕开 Pool 的
//     health/凭据熔断/窗口过滤纪律（order()）——绕开现有安全管道，禁止。
//     未来接线评审必须决定执行纪律归属（如 llmpool 提供「从指定成员起」的
//     受控入口），那是 llmpool 侧的结构变更。
//
// 因此本文件只交付选择算法本体：纯选择、不改 llmpool/、不改注入语义、
// 不就位时零影响。消费方（未来接线评审）参考文件头的三条证据。

// ModelRole 是路由的角色词表（卡面：planner/worker/judge/retester）。
// 词汇错位如实登记：代码库既有 lane 词表是 planner/worker/mainagent/
// normalizer/auditor（rolePolicyLanes），judge/retester 在现状代码里没有对应
// lane——映射（judge→auditor? retester→?）属于就位评审的决策项，本层不擅自定。
type ModelRole string

const (
	RolePlanner  ModelRole = "planner"
	RoleWorker   ModelRole = "worker"
	RoleJudge    ModelRole = "judge"
	RoleRetester ModelRole = "retester"
)

// ErrNoRouteMember 是 fail-closed 信号：无可用成员可选（卡面④：返回 error，
// 不静默顶默认）。调用方不得把它降级成「用默认成员」。
var ErrNoRouteMember = errors.New("model router: 无可用成员（fail-closed）")

// ModelRouter 按角色做成员选择。只做选择：不执行请求、不改 Pool 的内置
// failover（p.health.Pass/Fail 与 order() 全归 llmpool 本体）。
//   - 绑定优先是硬规则（G-07 同款）：bindings 里的角色永远拿绑定的成员，
//     失败记录与降档策略都不得改写它——用户显式绑定永不擅自换。
//   - 无绑定：候选 = Pool.Members() 按现有顺序（卡面②「按现有顺序截取角色
//     段」的现状读法：Pool 没有 per-role 分段结构，候选=全链现有顺序；角色段
//     若未来引入属于结构变更，归就位评审）。
//   - 上次失败按 WorkerFailure（D-04-W1 分类器输出）决定本次选择：
//     RATE_LIMITED→同级换员、MODEL_ERROR 软失败→降一档、其它可重试→顺延、
//     不可重试→fail-closed 报错（不可重试的失败不该再选成员）。
type ModelRouter struct {
	pool     *llmpool.Pool
	bindings map[ModelRole]int64 // profile id → 显式绑定（G-07 同款硬规则）

	mu       sync.Mutex
	lastPick map[ModelRole]*llmpool.Member // 每角色上次选中的成员（换员/降档的基准）
	lastFail map[ModelRole]*WorkerFailure  // 每角色上次失败分类（Report 写入）
}

// NewModelRouter 构造路由。pool 可为 nil（全部 Pick 返回 ErrNoRouteMember）；
// bindings 可为 nil（无绑定，全走候选链）。
func NewModelRouter(pool *llmpool.Pool, bindings map[ModelRole]int64) *ModelRouter {
	return &ModelRouter{
		pool:     pool,
		bindings: bindings,
		lastPick: make(map[ModelRole]*llmpool.Member),
		lastFail: make(map[ModelRole]*WorkerFailure),
	}
}

// Pick 选出该角色本次应使用的成员。失败分类经 Report 注入；成功后请 Report
// 清账（回基线=链头）。错误只返回 ErrNoRouteMember（fail-closed），调用方
// 不得静默降级到默认成员。
func (r *ModelRouter) Pick(role ModelRole) (*llmpool.Member, error) {
	if r == nil || r.pool == nil || len(r.pool.Members()) == 0 {
		return nil, ErrNoRouteMember
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// ① 显式绑定：永不换（G-07 同款硬规则——失败记录不影响绑定角色）。
	if id, ok := r.bindings[role]; ok {
		for _, m := range r.pool.Members() {
			if m.ID == id {
				r.lastPick[role] = m
				return m, nil
			}
		}
		return nil, fmt.Errorf("%w: 角色 %s 绑定的 profile #%d 不在成员链中", ErrNoRouteMember, role, id)
	}
	// ② 无绑定：按上次失败分类选择。
	members := r.pool.Members()
	last := r.lastPick[role]
	fail := r.lastFail[role]
	var picked *llmpool.Member
	switch {
	case fail == nil || last == nil:
		// 基线：链头（现有顺序第一位）。
		picked = members[0]
	case !fail.Retryable:
		// 不可重试失败（硬模型失败/工具面/scope 拒绝/取消）：不该再选成员。
		return nil, fmt.Errorf("%w: 角色 %s 上次失败不可重试（%s）", ErrNoRouteMember, role, fail.Kind)
	case fail.Kind == ErrRateLimited:
		// 同级换员：先找同 Rank 的其他成员（现有顺序）；同级无人再顺延往下。
		picked = nextSameRank(members, last)
		if picked == nil {
			picked = nextAfter(members, last)
		}
	case fail.Kind == ErrModelError:
		// 降一档：严格更低 Rank 的第一个成员（现有顺序内）；到底即 fail-closed。
		picked = firstBelow(members, last)
	default:
		// 其它可重试失败（TIMEOUT 等）：顺延（排除刚失败者）。
		picked = nextAfter(members, last)
	}
	if picked == nil {
		return nil, fmt.Errorf("%w: 角色 %s 在成员链中已无可降换的成员", ErrNoRouteMember, role)
	}
	r.lastPick[role] = picked
	return picked, nil
}

// Report 记录一次失败分类（D-04-W1 ClassifyWorkerFailure 的输出），作为下次
// Pick 的换员/降档依据。卡面③：RATE_LIMITED→同级换员、MODEL_ERROR→降一档。
func (r *ModelRouter) Report(role ModelRole, f WorkerFailure) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastFail[role] = &f
}

// Clear 清除角色的失败记录（调用成功后回基线：下次 Pick 从链头开始）。
// 清账是必须的：成功意味着当前成员可用，失败驱动的降档不该跨成功累积。
func (r *ModelRouter) Clear(role ModelRole) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.lastFail, role)
}

// nextSameRank 返回 members 里与 ref 同 Rank 的下一个成员（现有顺序，排除
// ref 自身）；无同级成员返回 nil。
func nextSameRank(members []*llmpool.Member, ref *llmpool.Member) *llmpool.Member {
	if ref == nil {
		return nil
	}
	for _, m := range members {
		if m != ref && m.Rank == ref.Rank {
			return m
		}
	}
	return nil
}

// nextAfter 返回现有顺序里 ref 之后的第一个成员（换员/顺延的兜底）；ref 是
// 链尾或不存在时返回 nil。
func nextAfter(members []*llmpool.Member, ref *llmpool.Member) *llmpool.Member {
	if ref == nil {
		return nil
	}
	for i, m := range members {
		if m == ref && i+1 < len(members) {
			return members[i+1]
		}
	}
	return nil
}

// firstBelow 返回现有顺序里 Rank 严格低于 ref 的第一个成员（降一档）；
// ref 已在最低档时返回 nil（fail-closed 由调用方处理）。
func firstBelow(members []*llmpool.Member, ref *llmpool.Member) *llmpool.Member {
	if ref == nil {
		return nil
	}
	for _, m := range members {
		if m.Rank < ref.Rank {
			return m
		}
	}
	return nil
}
