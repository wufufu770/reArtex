package agent

// 三个 agent 侧闸门（loopguard / idlestop / finding 质量门）的进程内原子计数
// （OBS-1，0.18.65）——只度量不改变任何判定、阈值或返回结构：为后续阈值调整
// 提供实测的拒绝/放行分布（此前只有估算）。
//
// 埋点在三个闸门的判定分支之后、旁路执行：不写日志（logSink 会把每条 log 异步
// 落 server_logs，loopguard/idlestop 的放行侧每次工具调用都经过，写日志会写爆
// 表）、不写 DB/审计链（allow 不进审计链是既有口径：量太大）、不改签名/返回值。
//
// 维度只做「闸名 × 动作」的固定白名单，不按 task / intent / tool / 轮次展开
// （高基数）。动作标签是源码常量：finding 门的 Code 走白名单映射，未知 Code
// 一律归 other，绝不把自由文本放进标签。
//
// 计数是进程内累计，重启归零（与 server/scheduler_metrics.go 同一口径：累计
// 趋势看时间序列而非单点值）。只导出一个只读快照访问器 GateMetricsSnapshot；
// 计数器本身不导出，无写入/重置接口。

import "sync/atomic"

// 闸名白名单（Prometheus label gate）。
const (
	gateLabelLoopGuard = "loopguard"
	gateLabelIdleStop  = "idlestop"
	gateLabelFinding   = "finding"
)

// loopguard 动作标签白名单。
const (
	loopActionAllow    = "allow"
	loopActionWarn     = "warn"
	loopActionBlock    = "block"
	loopActionEscalate = "escalate"
)

// idlestop 动作标签白名单。
const (
	idleActionAllow        = "allow"
	idleActionNudge        = "nudge"
	idleActionFreeze       = "freeze"
	idleActionFrozenRepeat = "frozen_repeat"
)

// finding 动作标签白名单（未知 Code 归 findingActionOther）。
const (
	findingActionGatePass                 = "gate_pass"
	findingActionAuthorityPass            = "authority_pass"
	findingActionNamePass                 = "name_pass"
	findingActionEvidenceTooShort         = "evidence_too_short"
	findingActionSelfNegation             = "self_negation"
	findingActionExploitNotProven         = "exploit_not_proven"
	findingActionAuthorityIdentityMissing = "authority_identity_missing"
	findingActionNameInvalid              = "name_invalid"
	findingActionOther                    = "other"
)

// gateMetrics 是三个 agent 侧闸门的全部计数器（闸名 × 动作）。零值可用。
type gateMetrics struct {
	loopAllow    atomic.Int64
	loopWarn     atomic.Int64
	loopBlock    atomic.Int64
	loopEscalate atomic.Int64

	idleAllow        atomic.Int64
	idleNudge        atomic.Int64
	idleFreeze       atomic.Int64
	idleFrozenRepeat atomic.Int64

	findingGatePass                 atomic.Int64
	findingAuthorityPass            atomic.Int64
	findingNamePass                 atomic.Int64
	findingEvidenceTooShort         atomic.Int64
	findingSelfNegation             atomic.Int64
	findingExploitNotProven         atomic.Int64
	findingAuthorityIdentityMissing atomic.Int64
	findingNameInvalid              atomic.Int64
	findingOther                    atomic.Int64
}

var gateCounters gateMetrics

// GateMetricSample 是单个「闸名 × 动作」计数器的只读快照样本。
type GateMetricSample struct {
	Gate   string // 白名单：loopguard / idlestop / finding
	Action string // 白名单动作标签
	Value  int64
}

// GateMetricsSnapshot 返回三个 agent 侧闸门计数的只读快照（固定 17 个样本，
// 顺序确定）。返回切片为副本：调用方修改不影响进程内计数。计数单调不减、
// 无写入/重置入口，进程重启归零。
func GateMetricsSnapshot() []GateMetricSample {
	return []GateMetricSample{
		{Gate: gateLabelLoopGuard, Action: loopActionAllow, Value: gateCounters.loopAllow.Load()},
		{Gate: gateLabelLoopGuard, Action: loopActionWarn, Value: gateCounters.loopWarn.Load()},
		{Gate: gateLabelLoopGuard, Action: loopActionBlock, Value: gateCounters.loopBlock.Load()},
		{Gate: gateLabelLoopGuard, Action: loopActionEscalate, Value: gateCounters.loopEscalate.Load()},

		{Gate: gateLabelIdleStop, Action: idleActionAllow, Value: gateCounters.idleAllow.Load()},
		{Gate: gateLabelIdleStop, Action: idleActionNudge, Value: gateCounters.idleNudge.Load()},
		{Gate: gateLabelIdleStop, Action: idleActionFreeze, Value: gateCounters.idleFreeze.Load()},
		{Gate: gateLabelIdleStop, Action: idleActionFrozenRepeat, Value: gateCounters.idleFrozenRepeat.Load()},

		{Gate: gateLabelFinding, Action: findingActionGatePass, Value: gateCounters.findingGatePass.Load()},
		{Gate: gateLabelFinding, Action: findingActionAuthorityPass, Value: gateCounters.findingAuthorityPass.Load()},
		{Gate: gateLabelFinding, Action: findingActionNamePass, Value: gateCounters.findingNamePass.Load()},
		{Gate: gateLabelFinding, Action: findingActionEvidenceTooShort, Value: gateCounters.findingEvidenceTooShort.Load()},
		{Gate: gateLabelFinding, Action: findingActionSelfNegation, Value: gateCounters.findingSelfNegation.Load()},
		{Gate: gateLabelFinding, Action: findingActionExploitNotProven, Value: gateCounters.findingExploitNotProven.Load()},
		{Gate: gateLabelFinding, Action: findingActionAuthorityIdentityMissing, Value: gateCounters.findingAuthorityIdentityMissing.Load()},
		{Gate: gateLabelFinding, Action: findingActionNameInvalid, Value: gateCounters.findingNameInvalid.Load()},
		{Gate: gateLabelFinding, Action: findingActionOther, Value: gateCounters.findingOther.Load()},
	}
}

// findingGateActionLabel 把 FindingGateResult.Code 白名单映射为动作标签：
// 空串（通过）映射为对应的 pass 标签，已知 Code 映射到同名标签，未知 Code
// 一律归 other——防止将来 Code 变成自由文本导致标签基数膨胀。
func findingGateActionLabel(passAction, code string) string {
	switch code {
	case "":
		return passAction
	case findingActionEvidenceTooShort, findingActionSelfNegation, findingActionExploitNotProven,
		findingActionAuthorityIdentityMissing, findingActionNameInvalid:
		return code
	default:
		return findingActionOther
	}
}

// findingByAction 把动作标签映射到计数器；未在白名单内的标签同样归 other
// （防御性兜底：标签永远只来自固定集合）。
func (m *gateMetrics) findingByAction(action string) *atomic.Int64 {
	switch action {
	case findingActionGatePass:
		return &m.findingGatePass
	case findingActionAuthorityPass:
		return &m.findingAuthorityPass
	case findingActionNamePass:
		return &m.findingNamePass
	case findingActionEvidenceTooShort:
		return &m.findingEvidenceTooShort
	case findingActionSelfNegation:
		return &m.findingSelfNegation
	case findingActionExploitNotProven:
		return &m.findingExploitNotProven
	case findingActionAuthorityIdentityMissing:
		return &m.findingAuthorityIdentityMissing
	case findingActionNameInvalid:
		return &m.findingNameInvalid
	default:
		return &m.findingOther
	}
}

// recordFindingGateResult 记录一次 finding 门判定（通过侧用对应的 passAction，
// 拒绝侧由结果 Code 白名单映射）。
func recordFindingGateResult(passAction string, res FindingGateResult) {
	gateCounters.findingByAction(findingGateActionLabel(passAction, res.Code)).Add(1)
}
