package sod

// ---------- 合并闸管线（方案 v4.1 §1）----------
//
// enforce 态的裁决管线：分类 → 种类表 → auditor → 闸门硬检查 → 凭证。
// 影子态复用 mergedVerdict（纯裁决、零副作用）做新旧链对照，最终动作仍由
// 旧链（normalizer+gate）给出——这是 §11-G1 的灰度方案。
//
// 与旧链的关系：本管线**不替代**闸门的确定性硬检查（额度/熔断/tier2/anomaly
// 照跑），它替换的只是旧链里「LLM 规整器 + scope 单一判定」的那一段。

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// mergedDecision 是 mergedVerdict 的产出：下一步做什么。
type mergedDecision struct {
	kind    string // "gate"（跑闸门，gateIn 已备好）| "deny" | "review"（对抗复核）
	gateIn  GateInput
	reason  string // deny 的 reason_code
	note    string
	review  *DecisionRecord
	markers map[string]string // 追加进审计 Checks 的合并闸标记
	cls     ClassResult       // 分类器结论（engagement 档位收紧判定用，0.15.26）
}

// enforceGate 是 enforce 态的入口：纯裁决 → 副作用（闸门/凭证/审计）。
func (c *Chain) enforceGate(ctx context.Context, call chainCall, name string) (bool, string, []byte) {
	d := c.mergedVerdict(ctx, call, name)
	switch d.kind {
	case "gate":
		if c.deps.Gate == nil {
			return c.deny(ctx, call, sodpolicy.ReasonScopeUnavailable, "闸门未装配，按失败关闭处理")
		}
		out := c.deps.Gate.Evaluate(ctx, d.gateIn)
		// 出段出网的特殊通路：evaluate 判 out_of_scope ⇒ 不再静默拒，转
		// auditor 代批 / 人工 ask（v4.1 决策点 1，cap 挂 egress_new_host 行）。
		if out.Verdict == sodpolicy.VerdictDeny && out.ReasonCode == sodpolicy.ReasonOutOfScope {
			return c.outOfScopeRoute(ctx, call, d)
		}
		// engagement 档位收紧（0.15.26）：闸门即将自动放行时按任务授权面复核——
		// 合同内照旧放行，合同外先敲门（ask 拒/超时 ⇒ deny，审计带 engagement 标记）。
		if out.Verdict != sodpolicy.VerdictDeny {
			if block, note := c.engagementElevate(ctx, call, d.cls, &d.markers); block {
				return c.denyWithChecks(ctx, call, sodpolicy.ReasonAskDeclined, note, d.markers)
			}
		}
		out.Checks = mergeChecks(out.Checks, d.markers)
		return c.finalize(ctx, call, out, d.gateIn.Normalized, false, false, d.markers, nil)
	case "review":
		if d.review != nil {
			// auditorRoute 构造 review.Checks 时调用方尚未追加多 host 等标记；
			// 合并 d.markers 后再 record，确保标记进 sod_decisions 与哈希链（A11-P2）。
			d.review.Checks = mergeChecks(d.review.Checks, d.markers)
		}
		c.record(ctx, d.review)
		c.notifyReview(ctx, d.review, []byte("{}"))
		return true, blockMessage(d.review), nil
	default: // deny
		return c.denyWithChecks(ctx, call, d.reason, d.note, d.markers)
	}
}

// denyWithChecks 是 deny 的合并闸变体：审计行带上管线标记（category/auditor/
// fallback 原因）——§4 不变式 4 的边缘： deny 也必须能回放「为什么」。
func (c *Chain) denyWithChecks(ctx context.Context, call chainCall, reasonCode, note string, markers map[string]string) (bool, string, []byte) {
	rec := &DecisionRecord{
		TaskID:         call.taskID,
		ConversationID: call.conversationID,
		SourceAgent:    call.sourceAgent,
		ToolName:       call.toolName,
		Verdict:        sodpolicy.VerdictDeny,
		ReasonCode:     reasonCode,
		Note:           note,
		PayloadDigest:  call.payloadDigest,
		PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
		ScopeDigest:    call.scopeDigest,
		Checks:         mergeChecks(map[string]string{}, markers),
		LatencyMs:      int(time.Since(call.started) / time.Millisecond),
	}
	c.record(ctx, rec)
	return true, blockMessage(rec), nil
}

// mergedVerdict 是 enforce 态的裁决入口：分类 → 种类表 → auditor。
//
// 裁决本身不改状态，但 SD-6 的第二档会在兜底出口扣「每任务低风险放行预算」——
// 那是状态变更，所以影子态改走 mergedVerdictDry（同一套判定、execute=false）：
// 预算只读不扣，保证「假如 enforce 会怎么判」的对照不消耗真实预算。
func (c *Chain) mergedVerdict(ctx context.Context, call chainCall, name string) mergedDecision {
	return c.mergedVerdictWith(ctx, call, name, true)
}

// mergedVerdictDry 是影子态的裁决（不产生任何状态变更）。
func (c *Chain) mergedVerdictDry(ctx context.Context, call chainCall, name string) mergedDecision {
	return c.mergedVerdictWith(ctx, call, name, false)
}

// mergedVerdictWith 是裁决本体。execute=false ⇒ 兜底出口不得扣预算（影子对照）。
func (c *Chain) mergedVerdictWith(ctx context.Context, call chainCall, name string, execute bool) mergedDecision {
	intelSource := c.deps.IntelSource
	cls := Classify(call.taskID, name, call.payload, intelSource)
	mk := func(kind string) mergedDecision {
		return mergedDecision{kind: kind, markers: map[string]string{}, cls: cls}
	}
	// withMultiHost 给多 host 裁决贴全量 host 审计标记；若 auditorRoute 已构造
	// review.Checks 则同步合并（enforceGate case "review" 直接 c.record(d.review)，
	// 调用方事后追加的 markers 不会进 sod_decisions/哈希链）。
	withMultiHost := func(d mergedDecision) mergedDecision {
		if len(cls.Hosts) <= 1 {
			return d
		}
		mh := clipStr(strings.Join(cls.Hosts, ","), 200)
		d.markers["multi_host_target"] = mh
		if d.review != nil {
			d.review.Checks = mergeChecks(d.review.Checks, map[string]string{"multi_host_target": mh})
		}
		return d
	}

	// RETEST-SOD-1（0.18.110）：任务内结构化写在 enforce 态与旧链对齐。这类工具
	// 的写目标是本任务账本/回执，没有外部 host 可判；分类→种类→auditor 是为
	// 「外部目标风险」设计的，对它不适用。直接交闸门：scope 按构造通过，
	// 熔断/额度/tier2/anomaly 照跑，凭证与审计走同一条 finalize 出口，审计带
	// bypassed_normalizer（§4 不变式 4）。识别按解包后的内层名（与旧链
	// chain.go 的 deferredInnerName + TaskInternalWrite 同口径）。
	if TaskInternalWrite(deferredInnerName(name, call.payload)) {
		d := mk("gate")
		d.gateIn = c.gateInput(call, NormalizerResult{}, "task_internal_write")
		d.markers["bypassed_normalizer"] = "true"
		return d
	}

	var cats []sodpolicy.SodCategory
	if c.deps.Categories != nil {
		cats, _ = c.deps.Categories()
	}
	cat := MatchCategory(cats, name, cls, call.payload)

	// used 查种类配额的已用次数。第二个返回值 = 账本是否可读：**不可读（未装配
	// 或读取失败）按「配额已用尽」处理**（A-06：旧语义 nil → 0 → 视为不限，
	// 等于「账本坏了就无配额」，方向错误）；空种类名视为可读 0（无种类无配额）。
	used := func(catName string) (int, bool) {
		if catName == "" {
			return 0, true
		}
		if c.deps.CategoryUsed == nil {
			return 0, false
		}
		n, err := c.deps.CategoryUsed(ctx, call.taskID, catName)
		if err != nil {
			return 0, false
		}
		return n, true
	}

	// --- 种类表命中 ---
	if cat != nil {
		switch cat.Action {
		case sodpolicy.CategoryActionPass:
			// A11-P1/P2 + A12-P2：多 host 仅在「出网类 pass 种类」下降级既有
			// auditor/人工裁量通路（不构造单目标 TargetHint）。资产库写入、
			// finding 登记等平台内非出网 pass 保持确定性 pass，但仍经
			// withMultiHost 贴全量 host 审计标记。
			if len(cls.Hosts) > 1 && egressPassCategory(cat, cls) {
				return withMultiHost(c.auditorRoute(ctx, call, nil, cls, used, mk, execute))
			}
			d := mk("gate")
			d.gateIn = c.gateInput(call, NormalizerResult{}, "category:"+cat.Name)
			d.markers["category"] = cat.Name
			return withMultiHost(d)
		case sodpolicy.CategoryActionHardDeny:
			d := mk("deny")
			d.reason = sodpolicy.ReasonCategoryDeny
			d.note = "拦截种类「" + cat.Name + "」配置为硬拒"
			if cat.Reason != "" {
				d.note += "：" + cat.Reason
			}
			d.markers["category"] = cat.Name
			return withMultiHost(d)
		case sodpolicy.CategoryActionAsk:
			d := mk("gate")
			if !c.categoryCapOK(ctx, call, cat, used, &d) {
				return withMultiHost(d)
			}
			if c.elevateAsk(ctx, call, "拦截种类「"+cat.Name+"」请求放行本次调用") {
				d.gateIn = c.gateInput(call, NormalizerResult{}, "elevated_ask")
				d.markers["category"] = cat.Name
				d.markers["elevated_ask"] = "approved"
				return withMultiHost(d)
			}
			dd := mk("deny")
			dd.reason = sodpolicy.ReasonAskDeclined
			dd.note = "拦截种类「" + cat.Name + "」的放行请求未被批准（拒答或超时）"
			dd.markers["category"] = cat.Name
			return withMultiHost(dd)
		case sodpolicy.CategoryActionAuditor:
			// A11-P2：默认生产配置下多 host 命中「出网新主机」(priority=60) 走这里；
			// 统一在出口贴全量 host 标记，含 review.Checks 同步。
			return withMultiHost(c.auditorRoute(ctx, call, cat, cls, used, mk, execute))
		}
	}

	// --- 未命中种类 ---
	// A10-P2/A11-P2：多 host 时不得只取 cls.Hosts[0] 构造单目标 TargetHint（其余 host
	// 会完全绕过 scope 判定）。降级既有 auditor/人工裁量通路，审计 marker 带上
	// 全部已识别 host；不放宽任何闸门检查或审计链（enforceGate 的五道检查与
	// engagement 收紧照跑）。
	if len(cls.Hosts) > 1 {
		return withMultiHost(c.auditorRoute(ctx, call, nil, cls, used, mk, execute))
	}
	if cls.Kind == ClassTargetKnown && len(cls.Hosts) > 0 {
		// 单目标：交给闸门做真实范围判定（在段内 → 照常放行；出段 →
		// evaluate 返回 out_of_scope，由 enforceGate 转 outOfScopeRoute）。
		d := mk("gate")
		nr := NormalizerResult{}
		nr.StructuredIntent.TargetHint = cls.Hosts[0]
		d.gateIn = c.gateInput(call, nr, "")
		d.markers["classified_target"] = cls.Hosts[0]
		return d
	}
	// 其余（unclear / 种类行被停用的敏感面等）→ auditor 默认裁量岗。
	return c.auditorRoute(ctx, call, nil, cls, used, mk, execute)
}

// egressPassCategory 报告该 pass 种类是否承载「出网拉取/查询」语义——
// A11-P1（首链情报源+非情报源、DNSQuery+非情报源）借以短路范围判定的洞口
// 只在出网类 pass 下存在。内置平台内写/本地安全/良性无目标 pass 不因载荷
// 内嵌多个 URL 端点降级；自定义或其它 pass 行按出网形态保守降级（只收紧）。
func egressPassCategory(cat *sodpolicy.SodCategory, cls ClassResult) bool {
	if cat == nil {
		return cls.HTTPGet || cls.DNSQuery || cls.Kind == ClassTargetKnown
	}
	switch cat.Pattern {
	case sodpolicy.RecognizeIntelSource, sodpolicy.RecognizeDNSWhois:
		return true
	case sodpolicy.RecognizeAssetInsert, sodpolicy.RecognizeFindingWrite,
		sodpolicy.RecognizeTaskDirLocal, sodpolicy.RecognizeBenignNoop:
		return false
	default:
		return cls.HTTPGet || cls.DNSQuery || cls.Kind == ClassTargetKnown
	}
}

// auditorRoute 是 action=auditor 的种类与未命中调用的共同通路：
// cap 检查 → auditor 裁决 → pass/deny/ask；故障 → 种类兜底。
func (c *Chain) auditorRoute(ctx context.Context, call chainCall, cat *sodpolicy.SodCategory, cls ClassResult, used func(string) (int, bool), mk func(string) mergedDecision, execute bool) mergedDecision {
	catName := ""
	if cat != nil {
		catName = cat.Name
		// cap 超限 → 直接升级人工（auditor 也不再问——上限的意义就是封顶）。
		// categoryCapOK 未通过时 d 已是最终裁决。
		d := mk("gate")
		if !c.categoryCapOK(ctx, call, cat, used, &d) {
			return d
		}
	}

	reason := catName
	if reason == "" {
		reason = "uncategorized"
	}
	if c.deps.Adjudicator == nil {
		return c.auditorFallback(ctx, call, cat, cls, mk, "auditor 未装配", execute)
	}
	verdict, err := c.deps.Adjudicator(ctx, AuditorRequest{
		TaskID:         call.taskID,
		ConversationID: call.conversationID,
		ToolName:       call.toolName,
		SourceAgent:    call.sourceAgent,
		PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
		PayloadDigest:  call.payloadDigest,
		ScopeDigest:    call.scopeDigest,
		Reason:         reason,
	})
	if err != nil {
		return c.auditorFallback(ctx, call, cat, cls, mk, err.Error(), execute)
	}

	d := mk("gate")
	d.markers["category"] = catName
	d.markers["auditor"] = verdict.Verdict
	d.markers["auditor_reason"] = clipStr(verdict.Reason, 120)
	switch verdict.Verdict {
	case "pass":
		if verdict.AnomalyFlag {
			// 高危疑似：不执行，走既有对抗复核通路（⑨ 的合并闸版本）。
			dd := mk("review")
			dd.review = &DecisionRecord{
				TaskID: call.taskID, ConversationID: call.conversationID,
				SourceAgent: call.sourceAgent, ToolName: call.toolName,
				Verdict: "needs_review", ReasonCode: sodpolicy.ReasonAnomalyFlagged,
				Note:           "auditor 标记异常：" + verdict.AnomalyReason,
				PayloadDigest:  call.payloadDigest,
				PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
				AnomalyFlag:    true, AnomalyReason: verdict.AnomalyReason,
				Checks:      mergeChecks(map[string]string{}, d.markers),
				ScopeDigest: call.scopeDigest,
				LatencyMs:   verdict.LatencyMs,
			}
			return dd
		}
		d.gateIn = c.gateInput(call, NormalizerResult{}, "auditor")
		return d
	case "deny":
		dd := mk("deny")
		dd.reason = sodpolicy.ReasonAuditorDeny
		dd.note = "auditor 否决本次调用：" + verdict.Reason
		return dd
	case "ask":
		if c.elevateAsk(ctx, call, "auditor 建议人工确认："+verdict.Reason) {
			d.gateIn = c.gateInput(call, NormalizerResult{}, "elevated_ask")
			d.markers["elevated_ask"] = "approved_auditor_suggest"
			return d
		}
		dd := mk("deny")
		dd.reason = sodpolicy.ReasonAskDeclined
		dd.note = "auditor 建议人工确认，未被批准（拒答或超时）：" + verdict.Reason
		return dd
	}
	dd := mk("deny")
	dd.reason = sodpolicy.ReasonAuditorDeny
	dd.note = "auditor 裁决不可识别（verdict=" + verdict.Verdict + "）"
	return dd
}

// auditorFallback 是 auditor 不可用/超时的兜底：按种类 fallback_action
// （默认 ask；绝不静默放行、也绝不变墙——v4.1 §4）。
//
// SD-6（0.18.36）在「未命中种类」这一支多了一档：确定性低风险的动作在第二档
// 开启且任务预算未用尽时交回闸门（见下方 SD-6 常量段）。命中种类的调用仍然只听
// 管理员写的 cat.Fallback。
func (c *Chain) auditorFallback(ctx context.Context, call chainCall, cat *sodpolicy.SodCategory, cls ClassResult, mk func(string) mergedDecision, cause string, execute bool) mergedDecision {
	fallback := sodpolicy.CategoryFallbackAsk
	catName := ""
	if cat != nil {
		fallback = cat.Fallback
		catName = cat.Name
	}
	if fallback == "" {
		fallback = sodpolicy.CategoryFallbackAsk
	}
	d := mk("gate")
	d.markers["auditor_fallback"] = fallback
	d.markers["auditor_fallback_cause"] = clipStr(cause, 120)

	// ---- SD-6：未命中种类 + 确定性低风险 ⇒ 交回闸门（跳过 LLM 裁决，不跳过检查）。
	// 只有 cat == nil 才进这一支：命中种类的动作有管理员可写的 fallback，本档
	// 不替管理员改主意（判据①在 lowRiskBlockedBy 里同样兜一层）。
	blockedLowRisk := ""
	if cat == nil {
		if pass, blocked := c.lowRiskPassFor(cat, call, cls, execute); pass {
			d.gateIn = c.gateInput(call, NormalizerResult{}, fallbackPassLowRiskReason)
			d.markers["auditor_fallback"] = "pass_lowrisk"
			return d
		} else if blocked != "" {
			// 第二档已开启但本次不满足 / 超预算：记下「被挡在哪一条」，随后照既有
			// ask 兜底走。未开启第二档时 blocked 恒为空 ⇒ 默认行为零变化。
			//
			// 注意：下面的 deny 分支各自 mk("deny") 出**新的** decision（空 markers），
			// 所以这条标记必须在那些分支上另贴一次，否则审计里看不到被挡原因。
			blockedLowRisk = blocked
		}
	}

	switch fallback {
	case sodpolicy.CategoryFallbackPass:
		d.gateIn = c.gateInput(call, NormalizerResult{}, "fallback_pass")
		return d
	case sodpolicy.CategoryFallbackDeny:
		dd := mk("deny")
		dd.reason = sodpolicy.ReasonAuditorUnavailable
		dd.note = "auditor 不可用且种类「" + catName + "」兜底为拒绝：" + cause
		return dd
	default: // ask
		if c.elevateAsk(ctx, call, "auditor 暂不可用（"+cause+"），请求人工裁决本次调用") {
			d.gateIn = c.gateInput(call, NormalizerResult{}, "elevated_ask")
			d.markers["elevated_ask"] = "approved_fallback"
			return d
		}
		dd := mk("deny")
		dd.reason = sodpolicy.ReasonAuditorUnavailable
		dd.note = "auditor 不可用且人工未响应：" + cause
		if blockedLowRisk != "" {
			dd.markers["lowrisk_blocked_by"] = blockedLowRisk
		}
		return dd
	}
}

// ---------- SD-6：auditor 失败后的确定性低风险放行（默认关）----------
//
// 为什么需要这一档：auditor（LLM 裁决岗）在模型抖动 / 配额 / 网络故障时会整段
// 不可用，而合并闸对「未命中任何种类」的调用只有一条兜底（ask）。ask 要等人 ——
// 故障窗口里每个良性动作先白等一个 ask 超时再 deny。本档把**确定性低风险**的
// 那一小类动作直接交回闸门，让它们在 auditor 挂掉时不再等人。
//
// 三条边界（改之前请先读完）：
//  1. **只对 cat == nil**（未命中任何种类）。命中种类的调用已有管理员可写的
//     fallback（sod_categories.fallback：deny|ask|pass），管理员没配 pass 就是
//     不许自动放行 —— 本档不替管理员改主意。
//  2. **放行 ≠ 跳过检查**。本档只跳过 LLM 裁决：裁决仍是 kind="gate"，随后
//     enforceGate 照跑闸门五道检查（scope 按构造通过；熔断 / 额度 / tier2 /
//     anomaly 全部照跑），凭证、审计、engagement 收紧一个都不少。
//  3. **默认关**：要启用必须同时满足 settings sod.auditor_fail_action =
//     retry_pass_lowrisk **且** 一次性确认标记 sod.auditor_lowrisk_pass_confirmed
//     = 1。形态照 I7 的 confirm_fail_open：显式而非隐式 fail-open。
const (
	// settingAuditorFailAction 是 auditor 失败后的动作（默认 retry_ask）。
	settingAuditorFailAction = "sod.auditor_fail_action"
	// failActionRetryAsk 是既有语义：失败 → 兜底 ask（等人；未批即拒）。
	failActionRetryAsk = "retry_ask"
	// failActionRetryPassLowrisk 是第二档：确定性低风险交回闸门，其余仍 ask。
	failActionRetryPassLowrisk = "retry_pass_lowrisk"
	// settingAuditorLowriskPassConfirmed 是第二档的一次性确认标记（"1" = 已确认）。
	// 未确认时即使 fail_action 写了第二档也按 retry_ask 执行（I7 纪律）。
	settingAuditorLowriskPassConfirmed = "sod.auditor_lowrisk_pass_confirmed"
	// lowRiskPassBudgetPerTask 是每任务的低风险放行次数上限（进程内存计数）。
	// 意义：故障窗口不是自由通行窗口 —— 一个任务最多自动放行 20 次，之后回落
	// ask。已知局限（**不进安全承诺**）：重启清零、不跨实例，见方案文档与
	// docs/安全不变量清单.md 的登记条目。
	lowRiskPassBudgetPerTask = 20
	// fallbackPassLowRiskReason 是低风险放行进闸门的 ScopePassReason（审计可回放）。
	fallbackPassLowRiskReason = "fallback_pass_lowrisk"
)

// lowRiskPassCounter 是单任务的低风险放行计数（进程内存态）。
type lowRiskPassCounter struct{ n atomic.Int64 }

// lowRiskPassBudget 是「任务 → 已放行次数」的内存账：形态照 Chain.recentDenied /
// credCircuit 的 sync.Map 先例（进程态、无全局锁、重启清零）。
// MEM-MAP-BOUND-1：配 boundedMapJanitor 做 512 项 / 1h 上界清扫（与
// digest.go 的 FIFO 纪律同款），只清理不触碰预算 CAS 与四元组核销判定。
var (
	lowRiskPassBudget      sync.Map
	lowRiskPassBudgetSweep boundedMapJanitor[int64]
)

func lowRiskCounter(taskID int64) *lowRiskPassCounter {
	// 预算只在 TTL（24h）到期后归零，绝不按容量淘汰在飞任务的 20 次配额。
	lowRiskPassBudgetSweep.configure(24*time.Hour, 0, false)
	v, _ := lowRiskPassBudget.LoadOrStore(taskID, &lowRiskPassCounter{})
	lowRiskPassBudgetSweep.note(&lowRiskPassBudget, taskID)
	return v.(*lowRiskPassCounter)
}

// lowRiskPassBudgetAvailable 报告本任务是否还有低风险放行预算（只读，不扣）。
// 影子态的纯判定用它 —— 对照不得改变真实预算。
func lowRiskPassBudgetAvailable(taskID int64) bool {
	return lowRiskCounter(taskID).n.Load() < lowRiskPassBudgetPerTask
}

// takeLowRiskPassBudget 扣一次预算；超预算返回 false（调用方回落 ask）。
// CAS 循环：并发下同一任务不会超发。
func takeLowRiskPassBudget(taskID int64) bool {
	c := lowRiskCounter(taskID)
	for {
		cur := c.n.Load()
		if cur >= lowRiskPassBudgetPerTask {
			return false
		}
		if c.n.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// warnUnconfirmedLowriskPassOnce 让「配了第二档但没确认」只告警一次（审计类
// fallback 抖动时不刷屏）。
var warnUnconfirmedLowriskPassOnce sync.Once

// auditorFailActionEffective 把 settings 里存的失败动作换算成运行时生效动作。
//
// 纯函数（形态照 intercept.judgeFailActionEffective，Audit #42 / I7）：
//   - 只有显式 retry_pass_lowrisk **且** 确认标记 == "1" 才生效为第二档；
//   - 其余（缺失 / 默认 retry_ask / 非法值 / 未确认）一律 retry_ask ——
//     即 SD-5 的既有行为，零变化。
func auditorFailActionEffective(stored, confirmed string) (effective string, unconfirmed bool) {
	if strings.TrimSpace(stored) != failActionRetryPassLowrisk {
		return failActionRetryAsk, false
	}
	if strings.TrimSpace(confirmed) != "1" {
		return failActionRetryAsk, true
	}
	return failActionRetryPassLowrisk, false
}

// auditorLowRiskPassEnabled 读 settings 判定第二档是否生效（**默认关**）。
//
// 每次审计失败都现读、不缓存：这是一条 fail-open 开关，运维关掉它必须立刻生效
// —— 缓存到期那段时间正是最不该有的窗口。代价只是失败路径上两次 KV 读。
// DB 未装配（单测直构 / 装配缺失）⇒ 关（fail-closed 方向）。
func (c *Chain) auditorLowRiskPassEnabled() bool {
	if c.deps.DB == nil {
		return false
	}
	stored, _, err := c.deps.DB.GetSetting(settingAuditorFailAction)
	if err != nil {
		return false
	}
	confirmed, _, err := c.deps.DB.GetSetting(settingAuditorLowriskPassConfirmed)
	if err != nil {
		return false
	}
	effective, unconfirmed := auditorFailActionEffective(stored, confirmed)
	if unconfirmed {
		warnUnconfirmedLowriskPassOnce.Do(func() {
			log.Printf("[sod] %s=%s 但缺少一次性确认标记 %s=1：按 %s 执行（第二档未生效）",
				settingAuditorFailAction, failActionRetryPassLowrisk,
				settingAuditorLowriskPassConfirmed, failActionRetryAsk)
		})
	}
	return effective == failActionRetryPassLowrisk
}

// lowRiskBlockedBy 逐条核对 SD-6 的确定性低风险判据（全部是既有字段，零新增模型
// 判断），返回第一条不满足的判据名；空串 = 七条全满足。
//
// 判据（缺一条即不放行）：
//
//	① cat == nil                    未命中种类（命中则听管理员写的 fallback）
//	② !cls.TargetWrite               非对目标的写（classifier.go:187-190）
//	③ !cls.BruteForce                非爆破（classifier.go:176-179）
//	④ len(cls.OutsidePaths) == 0     无任务目录外路径（classifier.go:194-200）
//	⑤ cls.Kind ∈ {benign, local_safe} 无出网指示符 / 路径全在任务区内（classifier.go:224-229）
//	⑥ SensitiveHit(payload) == ""    不触宿主敏感面（sodpolicy/baseline.go:143-154）
//	⑦ 闸门在                         放行后仍有确定性检查
//
// ⑤ **明确排除 intel_source**：情报源白名单证明的是「读的对象合规」，不是「载荷
// 里没有外传」。情报源 GET 的查询串可以把数据塞进 URL（curl "https://<intel>/?q=$(cat …)"），
// 那本身就是现成外传通道。这一条是本判据里最容易被顺手写松的地方 —— 任何
// 「加上 intel_source 也无害」的改动都必须先回答：这次载荷里有没有外传。没有
// 答案就不要加。
func lowRiskBlockedBy(cat *sodpolicy.SodCategory, cls ClassResult, payload []byte, gatePresent bool) string {
	if cat != nil {
		return "hit_category"
	}
	if cls.TargetWrite {
		return "target_write"
	}
	if cls.BruteForce {
		return "brute_force"
	}
	if len(cls.OutsidePaths) != 0 {
		return "outside_paths"
	}
	if cls.Kind != ClassBenign && cls.Kind != ClassLocalSafe {
		return "kind:" + string(cls.Kind)
	}
	if sodpolicy.SensitiveHit(payload) != "" {
		return "sensitive_surface"
	}
	if !gatePresent {
		return "no_gate"
	}
	return ""
}

// lowRiskPassFor 判定本次调用能否走 SD-6 第二档。
//
// 返回 (true, "")：可交回闸门，预算已扣（execute=true 时）。返回 (false, blocked)
// 且 blocked 非空：第二档已开启但某条判据不满足 / 预算用尽（审计标记
// lowrisk_blocked_by 用它）。返回 (false, "")：第二档未开启 —— 调用方**不得**
// 加任何新标记，默认行为与 SD-5 完全一致。
//
// execute=false 是影子态的纯判定：预算只读不扣。
func (c *Chain) lowRiskPassFor(cat *sodpolicy.SodCategory, call chainCall, cls ClassResult, execute bool) (bool, string) {
	if !c.auditorLowRiskPassEnabled() {
		return false, ""
	}
	if blocked := lowRiskBlockedBy(cat, cls, call.payload, c.deps.Gate != nil); blocked != "" {
		return false, blocked
	}
	if execute {
		if !takeLowRiskPassBudget(call.taskID) {
			return false, "budget_exhausted"
		}
	} else if !lowRiskPassBudgetAvailable(call.taskID) {
		return false, "budget_exhausted"
	}
	return true, ""
}

// outOfScopeRoute 是 enforce 态下 out_of_scope 的转换通路（v4.1 决策点 1：
// 非目标段出网 deny → auditor 代批 / 人工 ask；都不成 → 保持 out_of_scope
// 拒绝，reason 语义留给 B6 升级提示）。
func (c *Chain) outOfScopeRoute(ctx context.Context, call chainCall, d mergedDecision) (bool, string, []byte) {
	// cap 挂 egress_new_host 种类行（表被停用/删除时视为不限——auditor 裁决仍在）。
	capLimit := 0
	if c.deps.Categories != nil {
		if cats, _ := c.deps.Categories(); cats != nil {
			for _, cat := range cats {
				if cat.Enabled && cat.Kind == "builtin" && cat.Pattern == sodpolicy.RecognizeEgressNewHost && cat.CapPerTask > 0 {
					capLimit = cat.CapPerTask
				}
			}
		}
	}
	if capLimit > 0 {
		// 账本未装配 ⇒ 按「配额已用尽」拒绝（A-06：旧语义跳过检查 = 视为不限，
		// 方向错误）；读取失败同理。
		if c.deps.CategoryUsed == nil {
			return c.deny(ctx, call, sodpolicy.ReasonCategoryCapExceeded,
				"配额账本不可用，按「配额已用尽」拒绝（fail-closed）")
		}
		if n, err := c.deps.CategoryUsed(ctx, call.taskID, sodpolicy.RecognizeEgressNewHost); err != nil || n >= capLimit {
			return c.deny(ctx, call, sodpolicy.ReasonCategoryCapExceeded,
				"非目标段出网的本任务配额已用尽且人工未批准")
		}
	}
	reason := "out_of_scope"
	if d.gateIn.Normalized.StructuredIntent.TargetHint != "" {
		reason += "（目标 " + d.gateIn.Normalized.StructuredIntent.TargetHint + "）"
	}
	ask := func() bool {
		return c.elevateAsk(ctx, call, "目标不在任务范围，请求放行本次出网："+reason)
	}
	if c.deps.Adjudicator != nil {
		verdict, err := c.deps.Adjudicator(ctx, AuditorRequest{
			TaskID: call.taskID, ConversationID: call.conversationID,
			ToolName: call.toolName, SourceAgent: call.sourceAgent,
			PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
			PayloadDigest:  call.payloadDigest,
			ScopeDigest:    call.scopeDigest,
			Reason:         "out_of_scope",
		})
		if err == nil && verdict.Verdict == "pass" {
			out := c.deps.Gate.Evaluate(ctx, withScopePass(d.gateIn, "auditor"))
			out.Checks = mergeChecks(out.Checks, map[string]string{"auditor": "pass", "out_of_scope_escalated": "true"})
			return c.finalize(ctx, call, out, NormalizerResult{}, false, false, map[string]string{"out_of_scope_escalated": "true"}, nil)
		}
		if err == nil && verdict.Verdict == "deny" {
			return c.deny(ctx, call, sodpolicy.ReasonAuditorDeny, "auditor 否决越界出网："+verdict.Reason)
		}
	}
	if ask() {
		out := c.deps.Gate.Evaluate(ctx, withScopePass(d.gateIn, "elevated_ask"))
		out.Checks = mergeChecks(out.Checks, map[string]string{"elevated_ask": "approved", "out_of_scope_escalated": "true"})
		return c.finalize(ctx, call, out, NormalizerResult{}, false, false, map[string]string{"out_of_scope_escalated": "true"}, nil)
	}
	return c.deny(ctx, call, sodpolicy.ReasonOutOfScope, d.note)
}

// shadowCompare 是影子态的对照：新链纯裁决 vs 旧链实际裁决，只记差异。
// best-effort：对照失败不影响旧链已经给出的动作。异步跑，不拖慢 worker。
func (c *Chain) shadowCompare(call chainCall, oldOut GateOutput) {
	if c.deps.RecordShadowDiff == nil || c.deps.MergedGateMode == nil {
		return
	}
	if c.deps.MergedGateMode() != sodpolicy.MergedGateShadow {
		return
	}
	// 复制载荷：hook 调用方可能复用底层缓冲。
	payloadCopy := make([]byte, len(call.payload))
	copy(payloadCopy, call.payload)
	callCopy := call
	callCopy.payload = payloadCopy

	go func() {
		defer func() { _ = recover() }() // 对照是旁路：任何 panic 都吞掉
		ctx := context.Background()
		d := c.mergedVerdictDry(ctx, callCopy, callCopy.toolName)
		newVerdict, newReason := d.verdictSummary()
		if newVerdict == "" {
			return
		}
		c.deps.RecordShadowDiff(ShadowDiff{
			TaskID: callCopy.taskID, ToolName: callCopy.toolName,
			PayloadDigest: callCopy.payloadDigest,
			OldVerdict:    oldOut.Verdict, OldReason: oldOut.ReasonCode,
			NewVerdict: newVerdict, NewReason: newReason,
		})
	}()
}

// verdictSummary 把 mergedDecision 压成 (verdict, reason) 供影子对照。
func (d *mergedDecision) verdictSummary() (string, string) {
	switch d.kind {
	case "gate":
		if d.gateIn.ScopePassReason != "" {
			return "approve", "scope_pass(" + d.gateIn.ScopePassReason + ")"
		}
		// 交给闸门的真实判定（TargetKnown 在段内/熔断/额度等）——影子态不再
		// 真跑闸门（要查 DB），以「gate_pending_scope」标注，差异统计以
		// deny/approve 类为主。
		return "gate", "scope_check_pending"
	case "review":
		return "needs_review", d.review.ReasonCode
	default:
		return "deny", d.reason
	}
}

// ---------- 小工具 ----------

// gateInput 组装 GateInput（合并闸路径；scopePassReason 非空 ⇒ scope 构造通过）。
func (c *Chain) gateInput(call chainCall, normalized NormalizerResult, scopePassReason string) GateInput {
	in := GateInput{
		ToolName: call.toolName, SourceAgent: call.sourceAgent,
		TaskID: call.taskID, ConversationID: call.conversationID,
		PayloadDigest: call.payloadDigest, ScopeDigest: call.scopeDigest,
		Normalized: normalized, FindingID: findingIDFromInput(call.payload),
		ScopePassReason: scopePassReason,
		// 宿主本地桌面动作（0.12.1 A4）：enforce 模式的 scope 判定同样按第五类
		// 通过（判定口径与旧链一致：桌面控制面 + 任务授权集合非空）。
		HostLocalAction: c.hostLocalAction(call.taskID, call.toolName, call.payload),
	}
	return in
}

// withScopePass 复制 GateInput 并改写 ScopePassReason（outOfScopeRoute 用）。
func withScopePass(in GateInput, reason string) GateInput {
	in.ScopePassReason = reason
	return in
}

// elevateAsk 走人工 ask 通路；未装配/出错 = 未批准（fail-safe 拒绝）。
//
// engagementElevate 是任务授权面（EngagementPolicy）的收紧判定：闸门即将自动
// 放行时按档位复核。返回 (true, note) 表示 deny；false = 放行照旧。
//
// 三档语义（db/engagement.go 为权威定义）：
//   - authorized_active / ""：零收紧（现状全部行为）；
//   - passive_recon：一切对目标的出网动作（有远端主机 / GET 拉取 / DNS·whois
//     查询）先裁决——「只许看不许碰」按最保守解释：分不出「这次 curl 只读目标
//     还是写目标」，宁可多问；
//   - strict_manual：除平台内安全动作（ClassBenign 无出网迹象 / ClassLocalSafe
//     全部路径在工作区内）外一律先裁决。
//
// 裁决链（0.15.27 Tier B 裁决器）：收紧命中 → **auditor LLM 裁决**（复用
// deps.Adjudicator：缓存/并发槽/90s 超时/失败审计全复用，零新增 LLM 面）——
// pass=放行（常规出网不落人工带宽）、deny=拒、ask/裁决失败=人工兜底
// （elevateAsk）。auditor 不可用/未装配时整段回落 elevateAsk（宁问人不断链）。
// deny/auditor-route/review 路径不进本函数——那些本来就不自动放行。
func (c *Chain) engagementElevate(ctx context.Context, call chainCall, cls ClassResult, markers *map[string]string) (bool, string) {
	if c.deps.EngagementProfileOf == nil {
		return false, ""
	}
	profile := c.deps.EngagementProfileOf(call.taskID)
	switch profile {
	case "", "authorized_active":
		return false, ""
	case "passive_recon":
		if len(cls.Hosts) == 0 && !cls.HTTPGet && !cls.DNSQuery && !cls.TargetWrite {
			return false, ""
		}
	case "strict_manual":
		if cls.Kind == ClassBenign || cls.Kind == ClassLocalSafe {
			return false, ""
		}
	default:
		// 未知档位：不在运行期做创造性解释（写入侧已校验枚举），按不收紧处理。
		return false, ""
	}
	// ① Tier B：auditor LLM 裁决（复用既有裁决岗，零新增 LLM 面）。
	if c.deps.Adjudicator != nil {
		req := AuditorRequest{
			TaskID:         call.taskID,
			ConversationID: call.conversationID,
			ToolName:       call.toolName,
			SourceAgent:    call.sourceAgent,
			PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
			PayloadDigest:  call.payloadDigest,
			ScopeDigest:    call.scopeDigest,
			Reason:         "engagement:" + profile + " 任务授权面收紧，请裁决本次 " + call.toolName + " 调用",
		}
		v, err := c.deps.Adjudicator(ctx, req)
		if err == nil {
			switch v.Verdict {
			case "pass":
				(*markers)["engagement"] = profile + ":auditor_pass"
				if v.Reason != "" {
					(*markers)["engagement_reason"] = truncForMarker(v.Reason)
				}
				return false, ""
			case "deny":
				(*markers)["engagement"] = profile + ":auditor_deny"
				return true, "任务授权面为 " + profile + "：auditor 裁决拒绝本次调用 " + truncForMarker(v.Reason)
			}
			// ask / 未知裁决值 → 落人工兜底。
		}
		// 裁决失败（模型不可用/超时/输出不合规）→ 人工兜底（宁问人不断链）。
	}
	// ② 人工兜底：审批页/群聊卡/外部通道共用 HandleAsk。
	reason := "任务授权面为 " + profile + "：本次动作需人工确认后放行"
	if c.elevateAsk(ctx, call, reason) {
		(*markers)["engagement"] = profile + ":approved"
		return false, ""
	}
	(*markers)["engagement"] = profile + ":declined"
	return true, reason + "（拒答或超时，按拒绝处理）"
}

// truncForMarker 截断 auditor 理由进审计 marker（Checks 值不宜过长）。
func truncForMarker(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return string(r)
}

// elevateAsk 是人工确认通路（审批页/群聊卡/外部通道共用 HandleAsk）。
func (c *Chain) elevateAsk(ctx context.Context, call chainCall, reason string) bool {
	if c.deps.ElevateAsk == nil {
		return false
	}
	approved, _, err := c.deps.ElevateAsk(ctx, AskRequest{
		TaskID: call.taskID, ConversationID: call.conversationID,
		ToolName: call.toolName, Reason: reason,
		PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
	})
	return err == nil && approved
}

// categoryCapOK 检查种类配额；配额内返回 true。超限时在 *d 上做「auditor
// 严格裁决」并返回 false（v6.1：cap 的意义是防 auditor 橡皮图章洪泛，不是把
// 人变成审批员——auditor pass 就放、deny 就拒、ask 才升级人工；auditor 不可
// 用再按种类兜底）。返回 false 时 *d 已是最终裁决。
func (c *Chain) categoryCapOK(ctx context.Context, call chainCall, cat *sodpolicy.SodCategory, used func(string) (int, bool), d *mergedDecision) bool {
	if cat.CapPerTask <= 0 {
		return true
	}
	// 账本不可读（!ok）⇒ 按「配额已用尽」走超限通路（A-06：fail-closed，
	// 不再视为不限）。超限不等于直接拒——auditor 严格裁决/人工 ask 仍在。
	if n, ok := used(cat.Name); ok && n < cat.CapPerTask {
		return true
	}
	d.markers["category"] = cat.Name
	d.markers["cap_exceeded"] = "true"
	// 事件直触（v9 批次1⑥）：cap 命中即刻通知宿主，监督轮不再等轮询空窗。
	// 同任务多次命中由宿主侧节流合并。
	if c.deps.OnCapHit != nil {
		c.deps.OnCapHit(call.taskID, cat.Name)
	}
	if c.deps.Adjudicator == nil {
		// 无裁决岗：保持旧语义（转人工一次，不批则拒）。
		if c.elevateAsk(ctx, call, "拦截种类「"+cat.Name+"」本任务配额已用尽，请求人工放行本次调用") {
			d.kind = "gate"
			d.gateIn = c.gateInput(call, NormalizerResult{}, "elevated_ask")
			d.markers["elevated_ask"] = "approved_cap_exceeded"
			return false
		}
		d.kind = "deny"
		d.reason = sodpolicy.ReasonCategoryCapExceeded
		d.note = "拦截种类「" + cat.Name + "」本任务配额已用尽且人工未批准"
		return false
	}
	verdict, err := c.deps.Adjudicator(ctx, AuditorRequest{
		TaskID: call.taskID, ConversationID: call.conversationID,
		ToolName: call.toolName, SourceAgent: call.sourceAgent,
		PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
		PayloadDigest:  call.payloadDigest,
		ScopeDigest:    call.scopeDigest,
		Reason:         "cap_exceeded_strict:" + cat.Name,
	})
	if err != nil {
		// auditor 挂：按种类兜底（默认 ask；ask 无人则拒）。
		if c.elevateAsk(ctx, call, "拦截种类「"+cat.Name+"」配额已用尽且 auditor 暂不可用（"+err.Error()+"），请求人工裁决") {
			d.kind = "gate"
			d.gateIn = c.gateInput(call, NormalizerResult{}, "elevated_ask")
			d.markers["elevated_ask"] = "approved_cap_fallback"
			return false
		}
		d.kind = "deny"
		d.reason = sodpolicy.ReasonAuditorUnavailable
		d.note = "拦截种类「" + cat.Name + "」配额已用尽，auditor 不可用且人工未响应：" + err.Error()
		return false
	}
	switch verdict.Verdict {
	case "pass":
		d.kind = "gate"
		d.gateIn = c.gateInput(call, NormalizerResult{}, "auditor")
		d.markers["auditor"] = "pass"
		d.markers["auditor_reason"] = clipStr(verdict.Reason, 120)
		return false
	case "deny":
		d.kind = "deny"
		d.reason = sodpolicy.ReasonAuditorDeny
		d.note = "拦截种类「" + cat.Name + "」配额已用尽且 auditor 否决：" + verdict.Reason
		return false
	default: // ask——auditor 也拿不准，转人工
		if c.elevateAsk(ctx, call, "拦截种类「"+cat.Name+"」配额已用尽且 auditor 建议人工确认："+verdict.Reason) {
			d.kind = "gate"
			d.gateIn = c.gateInput(call, NormalizerResult{}, "elevated_ask")
			d.markers["elevated_ask"] = "approved_cap_strict"
			return false
		}
		d.kind = "deny"
		d.reason = sodpolicy.ReasonAskDeclined
		d.note = "拦截种类「" + cat.Name + "」配额已用尽，auditor 建议人工确认但未被批准：" + verdict.Reason
		return false
	}
}

func mergeChecks(base, extra map[string]string) map[string]string {
	if base == nil {
		base = map[string]string{}
	}
	for k, v := range extra {
		if v != "" || base[k] == "" {
			base[k] = v
		}
	}
	return base
}

func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
