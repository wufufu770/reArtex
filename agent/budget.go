package agent

// budget（H-05，0.15.201）—— 每意图运行时软 token 预算（执行层）。
//
// 与 G-06 的唯一分界（卡面原话）：G-06 拥有 token_budgets 配置与归因/告警
// （度量层，三档只告警不拦截）；本文件是**执行层**——只读 G-06 的表（任务级
// 优先、无则全局兜底，EvaluateTokenBudget 同口径），在意图执行中做事中控制。
// 不写归因统计、不拥有预算配置。
//
// 口径（与 G-06 完全一致）：总量 = input + output（cache_read 已含在 input，
// 不重复加）；**拦截判定只看 token**，不看成本——缺价模型成本记 0 不构成
// 「永不拦截」的漏洞（卡面点名的漏洞，结构性排除：本文件不读价目表）。
//
// 80%/100% 语义与注入通道（norma 分发器放行分支不透传 message，Tier-0）：
//   - 80%：下一次工具调用边界 block 一次注入 wrap-up hint（模型重规划收尾，
//     与 steer/loopguard 同通道），仅一次；
//   - 100%：冻结——新工具调用一律确定性拒绝；Stop 边界注入最终综合指令
//     （blocking error 强制续一轮产出结论）；终态由 engine 结算改写为
//     exhausted（不是 done 也不是 timeout，见 server/engine.go budgetSettle）。
//
// turn 维度差异登记：token_budgets 无 turn_limit 列，本仓 MaxTurns→exhausted
// 机器已有（engine 终态分流 + Settlement 收尾）——H-05 只补 token 维。

import (
	"context"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// budgetCheckInterval 限制 PreToolUse 路径的用量回查频率（每次工具调用都聚合
// llm_usage 太热；30s 内沿用上次读数——软预算的精度需求是「轮」级不是毫秒级）。
const budgetCheckInterval = 30 * time.Second

// IntentBudget 是单意图的运行时预算（只读 token_budgets，不拥有配置）。
type IntentBudget struct {
	TaskID     string  // 任务 registry id（字符串，与 token_budgets.task_id 同形）
	TokenLimit int64   // 0 = 不限（无预算行时整个 runner 不挂）
	WarnRatio  float64 // 默认 0.8，与 token_budgets.warn_ratio 同值
	UsedTokens int64   // 本意图窗口已用（IntentUsageSince，input+output 口径）
	UsedTurns  int
	// TaskScoped 表示限额来自任务级来源（执行档位硬预算）：此时用量必须按
	// 任务累计（TotalTokensForTask），否则同一任务里每个意图都会重新拿到全额。
	TaskScoped bool // BUDGET-1（0.18.105）

	mu            sync.Mutex
	Warned        bool // 80% 提示已触发（待交付）
	WarnDelivered bool // 提示已在工具边界交付过（仅一次）
	Frozen        bool // 100% 冻结
}

// LoadIntentBudget 读 G-06 的 token_budgets（per_task 口径：任务级优先、全局
// 兜底）。任务未配置任何预算 ⇒ nil（runner 不挂，零开销）。pg/任务号非法同 nil。
func LoadIntentBudget(pg *db.DB, taskID int64) *IntentBudget {
	if pg == nil || taskID <= 0 {
		return nil
	}
	u, err := pg.EvaluateTokenBudget(strconv.FormatInt(taskID, 10))
	if err != nil || u == nil {
		return nil
	}
	b := &IntentBudget{TaskID: u.TaskID, WarnRatio: u.WarnRatio}
	if b.WarnRatio <= 0 || b.WarnRatio > 1 {
		b.WarnRatio = 0.8
	}
	if u.TokenLimit != nil && *u.TokenLimit > 0 {
		b.TokenLimit = *u.TokenLimit
	}
	return b
}

// resolveRunBudget 是运行时预算限额的单源选择（BUDGET-1）：
// token_budgets（任务级或全局，已由 EvaluateTokenBudget 合并）有值则用它；
// 否则用执行档位的硬预算兜底（super_heavy=800K）。第二个返回值表示该限额
// 是否为任务级口径（来自档位兜底时为 true）。
func resolveRunBudget(budgetLimit, profileHardLimit int64) (int64, bool) {
	if budgetLimit > 0 {
		return budgetLimit, false
	}
	if profileHardLimit > 0 {
		return profileHardLimit, true
	}
	return 0, false
}

// LoadIntentBudgetWithFallback 在 token_budgets 无可用限额时回退到执行档位的
// 硬预算。仅当限额来自档位时改用任务累计口径（见 TaskScoped）。
func LoadIntentBudgetWithFallback(pg *db.DB, taskID int64, profileHardLimit int64) *IntentBudget {
	b := LoadIntentBudget(pg, taskID)
	var budgetLimit int64
	if b != nil {
		budgetLimit = b.TokenLimit
	}
	limit, scoped := resolveRunBudget(budgetLimit, profileHardLimit)
	if limit <= 0 {
		return nil
	}
	if b == nil {
		b = &IntentBudget{TaskID: strconv.FormatInt(taskID, 10), WarnRatio: 0.8}
	}
	b.TokenLimit = limit
	b.TaskScoped = scoped
	return b
}

// Refresh 重查本意图窗口用量（读失败沿用上次读数——软预算不因故障变严）。
func (b *IntentBudget) Refresh(pg *db.DB, explorationID int64, since time.Time) {
	if b == nil || pg == nil {
		return
	}
	if b.TaskScoped {
		// BUDGET-1：任务级预算按任务累计读（同一任务的全部意图共享一份额度）。
		used, err := pg.TotalTokensForTask(b.TaskID)
		if err != nil {
			log.Printf("[budget] 任务用量回查失败（沿用上次读数 %d）: %v", b.UsedTokens, err)
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.UsedTokens = used
		return
	}
	used, turns, err := pg.IntentUsageSince(explorationID, since)
	if err != nil {
		log.Printf("[budget] 意图用量回查失败（沿用上次读数 %d）: %v", b.UsedTokens, err)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.UsedTokens, b.UsedTurns = used, turns
}

// ratio 是 token 使用率（不限 ⇒ 0，永不告警——与 db.tokenUsageRatio 同口径）。
func (b *IntentBudget) ratio() float64 {
	if b.TokenLimit <= 0 {
		return 0
	}
	return float64(b.UsedTokens) / float64(b.TokenLimit)
}

// SettleState 是预算冻结的终态改写：done ⇒ exhausted（卡面「预算耗尽 ≠ 完成」
// 与 C-05 goal_met 闸门衔接；timeout 维度本仓另有语义，不占用）。其余终态不动
// （blocked 是故障、max_turns/timeout 本就映射 exhausted）。
func (b *IntentBudget) SettleState(state string) string {
	if b != nil && b.Frozen && state == "done" {
		return "exhausted"
	}
	return state
}

// secondaryExpansionTools 是「派生新意图/子任务/联动」的二级扩展工具集合。
// 全局可用池扣 10% 收尾缓冲后剩余 <25% 时冻结（任务 1.6），终态总结/证据整理
// 等收尾路径不在集合内，仍由独立缓冲池保障。
var secondaryExpansionTools = map[string]bool{
	"add_intent":               true,
	"propose_intent":           true,
	"propose_task_escalation":  true,
	"spawn_task":               true,
	"edge_run":                 true,
	"edge_dispatch":            true,
	"propose_strategy":         true,
	"propose_scenario_feature": true,
	// ARCH-3.2：高成本外部联动（CVE 情报检索、WebFuzz 主动发包）同样纳入二级扩展门槛，
	// 默认 strict_manual 下只允许人工显式触发。
	"cve_lookup":          true,
	"cve_search":          true,
	"cve_match_component": true,
	"webfuzz_replay":      true,
}

// BudgetRunner 把 IntentBudget 包成 harness.HookRunner（worker 意图链的最外层：
// budget → loopguard → idlestop → guard——卡面顺序「先算 budget」）。
type BudgetRunner struct {
	Inner harness.HookRunner
	B     *IntentBudget

	pg    *db.DB
	expID int64
	since time.Time // 意图窗口起点（claimed_at）

	lastCheck time.Time

	globalFreezeCheck time.Time
	globalFrozen      bool

	// NoProgress 可选：由宿主注入 per-run LoopGuard.NoProgressReached，作为
	// ARCH-3.2 guarded_auto 档的「连续无进展门槛」信号；nil 视为未达门槛。
	NoProgress func() bool
}

// NewBudgetRunner 组装。budget 为 nil（无预算）或 pg 为 nil ⇒ 全透传（零开销）。
func NewBudgetRunner(inner harness.HookRunner, pg *db.DB, budget *IntentBudget, explorationID int64, since time.Time) *BudgetRunner {
	return &BudgetRunner{Inner: inner, B: budget, pg: pg, expID: explorationID, since: since}
}

// Frozen 报告是否已冻结（engine 结算消费）。
func (r *BudgetRunner) Frozen() bool { return r.B != nil && r.B.Frozen }

// maybeRefresh 节流回查（PreToolUse 路径）。
func (r *BudgetRunner) maybeRefresh() {
	if r.B == nil || r.pg == nil {
		return
	}
	r.B.mu.Lock()
	need := time.Since(r.lastCheck) >= budgetCheckInterval
	if need {
		r.lastCheck = time.Now()
	}
	r.B.mu.Unlock()
	if need {
		r.B.Refresh(r.pg, r.expID, r.since)
	}
}

// maybeRefreshGlobalFreeze 节流回查全局二级扩展冻结闸（与预算用量同一 30s 节流）。
func (r *BudgetRunner) maybeRefreshGlobalFreeze() {
	if r.pg == nil || time.Since(r.globalFreezeCheck) < budgetCheckInterval {
		return
	}
	r.globalFreezeCheck = time.Now()
	frozen, err := r.pg.GlobalExpansionFrozen()
	if err != nil {
		log.Printf("[budget] 全局扩展冻结回查失败（沿用上次读数 %v）: %v", r.globalFrozen, err)
		return
	}
	r.globalFrozen = frozen
}

// PreToolUse：冻结 ⇒ 全拒；80% 提示待交付 ⇒ block 一次注入；全局可用池不足 ⇒
// 冻结二级扩展；ARCH-3.2 三档门槛逐级放宽自动二级扩展；其余透传内层。
func (r *BudgetRunner) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if r.pg != nil && secondaryExpansionTools[name] {
		r.maybeRefreshGlobalFreeze()
		if r.globalFrozen {
			return true, "[budget] 全局可用池（已预留 10% 收尾缓冲）剩余低于 25%——二级扩展已冻结。" +
				"不再派生新意图/子任务/联动；请综合已有发现收尾，终态总结与证据整理仍由收尾缓冲保障。", nil
		}
		if ok, reason := r.expansionGateAllowed(name, input); !ok {
			return true, "[arch32] 三档门槛（" + db.CachedExpansionTier() + "）拒绝自动二级扩展/高成本联动 " + name +
				"：" + reason + "；如需执行请人工显式触发或由管理员调整门槛档位。", nil
		}
	}
	if r.B != nil {
		r.maybeRefresh()
		r.B.mu.Lock()
		frozen := r.B.Frozen
		warnPending := r.B.Warned && !r.B.WarnDelivered
		if warnPending {
			r.B.WarnDelivered = true
		}
		used, limit := r.B.UsedTokens, r.B.TokenLimit
		r.B.mu.Unlock()
		if frozen {
			return true, "[budget] 本意图 token 预算已耗尽（已用 " +
				strconv.FormatInt(used, 10) + "/" + strconv.FormatInt(limit, 10) +
				"）——不再执行新工具调用。请直接综合已有发现给出结论，结束本轮。", nil
		}
		if warnPending {
			return true, "[budget] 本意图已用 token 达预算 80%（已用 " +
				strconv.FormatInt(used, 10) + "/" + strconv.FormatInt(limit, 10) +
				"）。本次调用未执行：请开始收尾——综合已有发现，不要开新分支。", nil
		}
	}
	if r.Inner != nil {
		return r.Inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

// expansionGateAllowed 按 ARCH-3.2 启动快照/热更新档位判定自动二级扩展：
// strict_manual 默认全拒；guarded_auto 需四项条件同时满足；full_auto 仍受上游
// 1.6 冻结与既有硬上限约束。读库失败一律拒绝（fail-closed）。
func (r *BudgetRunner) expansionGateAllowed(name string, input []byte) (bool, string) {
	// P1-20：分功能独立开关先于全局 tier 生效；非法值 fail-closed 关闭。
	if !db.FeatureEnabled(name) {
		return false, "feature_disabled:" + name
	}
	tier := db.CachedExpansionTier()
	if tier == db.ExpansionTierStrictManual {
		return db.EvaluateExpansionGate(db.ExpansionGateInput{Tier: tier})
	}
	if tier == db.ExpansionTierFullAuto {
		return db.EvaluateExpansionGate(db.ExpansionGateInput{Tier: tier, GlobalFrozen: r.globalFrozen})
	}
	// guarded_auto：预算充足 + 无进展门槛 + 共享缓存未命中 + 高价值门，缺一不可。
	taskID := ""
	if r.B != nil {
		taskID = r.B.TaskID
	}
	budgetOK, err := r.pg.ExpansionBudgetSufficient(taskID)
	if err != nil {
		return false, "budget_read_failed"
	}
	cacheMiss, err := r.pg.ExpansionSharedCacheMiss(name, input)
	if err != nil {
		return false, "shared_cache_read_failed"
	}
	return db.EvaluateExpansionGate(db.ExpansionGateInput{
		Tier:              tier,
		GlobalFrozen:      r.globalFrozen,
		BudgetSufficient:  budgetOK,
		NoProgressReached: r.NoProgress != nil && r.NoProgress(),
		SharedCacheMiss:   cacheMiss,
		HighValue:         db.ExpansionHighValue(name, input),
	})
}

// PostToolUse 透传内层（预算无后置逻辑）。
func (r *BudgetRunner) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if r.Inner != nil {
		r.Inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

// Stop：轮边界回查用量。首次 ≥100% ⇒ 冻结并注入最终综合指令（blocking 强制
// 续一轮产出结论）；已冻结 ⇒ 放行自然收场（模型的综合文本就是 run 结果）。
// 80% 线只置位（交付在工具边界——Stop 是「模型想停」的边界，不该在 80% 强留）。
func (r *BudgetRunner) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	if r.B != nil {
		r.B.Refresh(r.pg, r.expID, r.since)
		r.B.mu.Lock()
		wasFrozen := r.B.Frozen
		over := r.B.TokenLimit > 0 && r.B.UsedTokens >= r.B.TokenLimit
		if over && !wasFrozen {
			r.B.Frozen = true
		}
		if !r.B.Warned && !over && r.B.TokenLimit > 0 && r.B.ratio() >= r.B.WarnRatio {
			r.B.Warned = true
		}
		// 只在【首次】越线时注入最终综合指令：已冻结的后续 Stop 放行自然收场
		//（模型综合文本就是 run 结果；反复注入会强制续轮成死循环）。
		justFrozen := over && !wasFrozen
		taskID := r.B.TaskID
		r.B.mu.Unlock()
		if justFrozen {
			log.Printf("[budget] 意图预算 100%%（task %s）——冻结新工具调用，注入最终综合指令", taskID)
			return false, []string{"[budget] 本意图 token 预算已耗尽——请做【最终综合】：只输出已有发现与结论的收尾总结，不要再调用任何工具。"},
				""
		}
	}
	if r.Inner != nil {
		return r.Inner.Stop(ctx, messages)
	}
	return false, nil, ""
}
