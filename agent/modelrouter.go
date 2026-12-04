package agent

// G-07 自适应模型路由——**角色档位层**（选择算法 + 可解释决策记录）。
//
// 与既有两层的分界（不碰结构，D-04-W4 停止条件继续有效）：
//   - 显式绑定优先由 taskLLMRuntime.current() 四级解析保证（server/task_llm.go：
//     agentBindingProvider 最先），llmpool order() 保证绑定排链首——本层不碰
//     order()、不改注入语义；
//   - agent/model_router.go（D-04-W4）是「失败分类驱动的换员/降档」选择层，
//     同样未接线；本文件是卡面 G-07 的**档位路由**：角色 → 能力要求（上下文
//     窗口/推理支持/单价上限），不是模型名，与 role_policy（server 侧 lane 档位）
//     是不同平面——role_policy 管运行期换员纪律，本层回答「这个角色需要什么
//     能力档」，供选型解释与 G-08 顾问消费。
//
// 三条铁律（卡面）：
//  1. 显式绑定是硬规则：explicitProfileID 非空时直接返回该绑定，不做任何替换
//     （用户指定的模型永不擅自换——绑定通道自身的熔断/失败由 llmpool 的执行
//     纪律处理，不在路由层越权改写）。
//  2. fail-closed 不降档：档位内无可用 profile（全部熔断/被单价上限排除/未
//     配置）时返回明确错误——不自动降到更弱模型「凑合跑」（弱模型可能漏判高危
//     发现；降档必须由 operator 显式改档位配置）。
//  3. 可解释：每次路由决策记一条决策记录（角色/候选/选中/原因/熔断排除名单），
//     进程内环形账 + RouteDecisionNotify 钩子（server 装配为审计链事件，G-08
//     顾问与审计页消费）。
//
// 卡面 Reason 词表是 explicit-binding / tier-match / failover-excluded 三个；
// 落地为 explicit-binding / tier-match / fail-closed 三个——「被熔断排除的候选」
// 不再是一种「选中的原因」，而是决策记录里的 Excluded 名单（结构性事实放字段，
// 不塞 reason 字符串）。词表差异留档。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// RoleTier 是角色档位：只描述能力要求，不写死模型名（模型名只在 llm_profiles
// 配置里，模型无关原则）。
type RoleTier struct {
	Role           string  `json:"role"`
	MinContextK    int     `json:"min_context_k"`     // 上下文窗口下限（K tokens）
	NeedsReasoning bool    `json:"needs_reasoning"`   // 是否要求推理支持
	MaxCostPerMTok float64 `json:"max_cost_per_mtok"` // CNY/百万 token 上限（输入+输出合计口径），0 = 不限
}

// defaultRoleTiers 是路由表本体（代码常量为准，operator 降档=显式改这里+评审）：
//   - planner 强推理档：长上下文（扫描面大）+ 必须支持推理；
//   - worker / mainagent 中档：64K 上下文，不强制推理；
//   - judge / tier_judge 便宜档：32K + 单价上限（judge 高频分类器，贵模型不进）——
//     judgeTierCostCap 是代码常量，调它=评审。
//   - chat 中档（对话面与 mainagent 同档）。
var defaultRoleTiers = map[string]RoleTier{
	"planner":    {Role: "planner", MinContextK: 128, NeedsReasoning: true},
	"worker":     {Role: "worker", MinContextK: 64},
	"judge":      {Role: "judge", MinContextK: 32, MaxCostPerMTok: judgeTierCostCap},
	"tier_judge": {Role: "tier_judge", MinContextK: 32, MaxCostPerMTok: judgeTierCostCap},
	"mainagent":  {Role: "mainagent", MinContextK: 64},
	"chat":       {Role: "chat", MinContextK: 32},
}

// judgeTierCostCap 是 judge/tier_judge 档的单价上限（CNY，输入+输出百万 token
// 合计口径；2 = 刻意低于 worker 中档常见的 3 档单价——judge 是高频分类器，
// 贵模型不进）。代码常量 + 评审纪律，不接受运行时热改。
const judgeTierCostCap = 2.0

// RouteProfile 是一个候选通道的档位画像（能力字段从 llm_profiles + 计价表读，
// 不硬编码模型名）。
type RouteProfile struct {
	ID             int64   `json:"id"`
	Name           string  `json:"name"`
	ContextWindowK int     `json:"context_window_k"` // 0 按 200K 计（与 LLMProfile 语义一致）
	Reasoning      bool    `json:"reasoning"`        // ThinkingType=enabled 或 ReasoningEffort 非空
	CostPerMTok    float64 `json:"cost_per_mtok"`    // PerMInput+PerMOutput（合计口径；缺价 = 0 即「单价未知」，档位上限校验跳过——缺价不挡路，与缺价记 0 的度量口径一致）
}

// RouteStore 是路由层的候选供给口（接口化——测试用替身，生产用 dbRouteStore）。
// 候选与健康是两个读：候选 = 可参与档位匹配的通道；open = 熔断中（仅用于
// 决策记录的 Excluded 名单，让「为什么没选它」可解释）。
type RouteStore interface {
	RouteCandidates(ctx context.Context) ([]RouteProfile, error)
	RouteOpenProfiles(ctx context.Context) ([]string, error)
	RouteProfileName(ctx context.Context, id int64) (string, error)
}

// RouteDecision 是一次可解释的路由决策。
type RouteDecision struct {
	Role            string   `json:"role"`
	ExplicitBinding *int64   `json:"explicit_binding,omitempty"` // 非空 = 直接返回绑定，不做任何替换
	ChosenProfile   string   `json:"chosen_profile"`             // 选中通道名（绑定不可解析时为 "#id" 占位）
	Reason          string   `json:"reason"`                     // explicit-binding | tier-match | fail-closed
	Excluded        []string `json:"excluded,omitempty"`         // 熔断中被排除的通道（可解释性）
	Err             string   `json:"err,omitempty"`              // fail-closed 时的错误原文
}

// 路由原因词表。
const (
	RouteReasonExplicitBinding = "explicit-binding"
	RouteReasonTierMatch       = "tier-match"
	RouteReasonFailClosed      = "fail-closed"
)

// ErrNoHealthyProfileForTier 是 fail-closed 信号：档位内无可用通道。调用方不得
// 把它降级成「用更弱模型凑合」——降档是 operator 的显式配置决策。
var ErrNoHealthyProfileForTier = errors.New("model route: 档位内无可用通道（fail-closed，不自动降档）")

// ErrUnknownRouteRole 是未知角色词表的信号（路由表外角色不猜档位）。
var ErrUnknownRouteRole = errors.New("model route: 未知角色（路由表无该档位）")

// ── 决策记录：进程内环形账（G-08 读）+ 持久化钩子（server 装配）─────────

const routeDecisionLogCap = 128

var (
	routeDecisionMu     sync.Mutex
	routeDecisionLog    []RouteDecision
	RouteDecisionNotify func(RouteDecision) // nil 时不持久化（测试/纯选择场景）
)

func recordRouteDecision(d RouteDecision) {
	routeDecisionMu.Lock()
	routeDecisionLog = append(routeDecisionLog, d)
	if len(routeDecisionLog) > routeDecisionLogCap {
		routeDecisionLog = routeDecisionLog[1:]
	}
	routeDecisionMu.Unlock()
	if RouteDecisionNotify != nil {
		RouteDecisionNotify(d)
	}
}

// SnapshotRouteDecisions 返回决策环形账的副本（最新在后，G-08 顾问消费）。
func SnapshotRouteDecisions() []RouteDecision {
	routeDecisionMu.Lock()
	defer routeDecisionMu.Unlock()
	out := make([]RouteDecision, len(routeDecisionLog))
	copy(out, routeDecisionLog)
	return out
}

// ── 路由本体 ──────────────────────────────────────────────────────────

// Route 选型：显式绑定优先（硬规则）；否则按角色档位在健康候选里选第一个
// 满足能力要求的通道（候选顺序 = store 给定序，db 实现按 failover 链优先级）；
// 无可用通道 fail-closed 返回错误（决策里同时带 Err 原文）。每次调用都记决策
// （含失败路径——「为什么没跑起来」与「为什么选它」同样可解释）。
func Route(ctx context.Context, store RouteStore, role string, explicitProfileID *int64) (RouteDecision, error) {
	d, err := routeOnce(ctx, store, role, explicitProfileID)
	recordRouteDecision(d)
	return d, err
}

func routeOnce(ctx context.Context, store RouteStore, role string, explicitProfileID *int64) (RouteDecision, error) {
	// ① 显式绑定：硬规则，直接返回，不做任何替换（绑定通道熔断与否由执行层
	// 处理——路由层越权换绑定 = 擅自换用户指定的模型，禁止）。
	if explicitProfileID != nil {
		d := RouteDecision{Role: role, ExplicitBinding: explicitProfileID, Reason: RouteReasonExplicitBinding}
		name, err := store.RouteProfileName(ctx, *explicitProfileID)
		if err != nil || name == "" {
			d.ChosenProfile = fmt.Sprintf("#%d", *explicitProfileID) // 名字不可解析不挡绑定返回
		} else {
			d.ChosenProfile = name
		}
		return d, nil
	}
	// ② 档位匹配。路由表外角色不猜档位。
	tier, ok := defaultRoleTiers[role]
	if !ok {
		d := RouteDecision{Role: role, Reason: RouteReasonFailClosed, Err: ErrUnknownRouteRole.Error()}
		return d, ErrUnknownRouteRole
	}
	candidates, err := store.RouteCandidates(ctx)
	if err != nil {
		d := RouteDecision{Role: role, Reason: RouteReasonFailClosed, Err: err.Error()}
		return d, err
	}
	open, _ := store.RouteOpenProfiles(ctx) // 排除名单取不到就空着（可解释性降级，不挡路由）
	for _, c := range candidates {
		if !tierMatches(tier, c) {
			continue
		}
		return RouteDecision{Role: role, ChosenProfile: c.Name, Reason: RouteReasonTierMatch, Excluded: open}, nil
	}
	// ③ fail-closed：不降档凑合。
	d := RouteDecision{Role: role, Reason: RouteReasonFailClosed,
		Err: ErrNoHealthyProfileForTier.Error(), Excluded: open}
	return d, ErrNoHealthyProfileForTier
}

// tierMatches 按「能力要求」匹配一个候选：上下文窗口（0 按 200K 计）、推理
// 支持、单价上限（候选缺价 = 单价未知，上限校验跳过——不因缺价挡路）。
func tierMatches(tier RoleTier, c RouteProfile) bool {
	ctxK := c.ContextWindowK
	if ctxK <= 0 {
		ctxK = 200
	}
	if ctxK < tier.MinContextK {
		return false
	}
	if tier.NeedsReasoning && !c.Reasoning {
		return false
	}
	if tier.MaxCostPerMTok > 0 && c.CostPerMTok > tier.MaxCostPerMTok {
		return false
	}
	return true
}

// ── db 实现的 RouteStore ──────────────────────────────────────────────

// DBRouteStore 用平台 PG 供给候选（llm_profiles + llm_profile_health 熔断面 +
// llm_profile_prices 单价）。pool_exclude=true 的通道不进候选——它是「显式绑定
// 专用」语义，档位路由属回退选择，不该捡起来（与 llmpool 的链纪律一致）。
type DBRouteStore struct{ DB *db.DB }

// RouteCandidates 候选 = 全部 profile − 熔断中 − pool_exclude，按 failover 链
// 优先级序（Priority 高在前，IsDefault 恒链首——与 order() 同一读法，但不改它）。
func (s DBRouteStore) RouteCandidates(ctx context.Context) ([]RouteProfile, error) {
	open := map[int64]bool{}
	health, err := s.DB.LoadLLMHealth()
	if err != nil {
		return nil, err
	}
	for _, h := range health {
		if h.OpenUntil != nil && h.OpenUntil.After(time.Now()) {
			open[h.ProfileID] = true
		}
	}
	prices := map[string]db.ProfilePrice{}
	if ps, err := s.DB.ProfilePrices(); err == nil {
		for _, p := range ps {
			prices[p.ProfileName] = p
		}
	}
	profiles, err := s.DB.ListProfiles()
	if err != nil {
		return nil, err
	}
	out := []RouteProfile{}
	for _, p := range profiles {
		if p.PoolExclude || open[p.ID] {
			continue
		}
		out = append(out, routeProfileOf(*p, prices))
	}
	return out, nil
}

// RouteOpenProfiles 返回熔断中的通道名（决策记录的 Excluded 名单）；名字取不到
// 用 "#id" 占位——名单是可解释性字段，解析失败不挡路由。
func (s DBRouteStore) RouteOpenProfiles(ctx context.Context) ([]string, error) {
	health, err := s.DB.LoadLLMHealth()
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, h := range health {
		if h.OpenUntil == nil || !h.OpenUntil.After(time.Now()) {
			continue
		}
		name, err := s.RouteProfileName(ctx, h.ProfileID)
		if err != nil || name == "" {
			name = fmt.Sprintf("#%d", h.ProfileID)
		}
		out = append(out, name)
	}
	return out, nil
}

// RouteProfileName 查一个绑定 id 的通道名。
func (s DBRouteStore) RouteProfileName(ctx context.Context, id int64) (string, error) {
	profiles, err := s.DB.ListProfiles()
	if err != nil {
		return "", err
	}
	for _, p := range profiles {
		if p.ID == id {
			return p.Name, nil
		}
	}
	return "", fmt.Errorf("profile #%d 不存在", id)
}

// routeProfileOf 把 LLMProfile + 计价表折成档位画像。
func routeProfileOf(p db.LLMProfile, prices map[string]db.ProfilePrice) RouteProfile {
	rp := RouteProfile{
		ID:             p.ID,
		Name:           p.Name,
		ContextWindowK: p.ContextWindowK,
		Reasoning:      p.ThinkingType == "enabled" || p.ReasoningEffort != "",
	}
	if price, ok := prices[p.Name]; ok {
		rp.CostPerMTok = price.PerMInput + price.PerMOutput // 合计口径（与 tier 上限同口径）
	}
	return rp
}
