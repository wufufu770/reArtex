package server

// 自适应算力扩缩决策器（D-13-W1，0.15.157）。
//
// 职责：
//   - DecideScaling(signals, cur, lastScaleAt, now) 纯函数：基于滞回（升档需连续
//     2 轮、降档需连续 3 轮）、单次一档、最小冷却间隔（2 分钟防震荡）给出
//     scale_up / scale_down / hold 决策。
//   - 接入 Supervisor 事件消费面（SupEventPlanRoundDone）：仅消费 C-02 既有三档
//     （fast / balanced / super_heavy），通过既有 tasks.execution_mode PATCH 通道
//     落库，只影响后续派发的并发与预算上限，绝不改动 scope、策略包（policy_sha256
//     不变）、SoD 或 Tier 安全控制。
//   - 每次扩缩落审计（compute.scaled，含信号快照+决策+生效档位）并 t.Notify()。

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const (
	// ScalingUpHysteresisRounds 升档滞回：连续 2 轮满足升档条件才动作。
	ScalingUpHysteresisRounds = 2
	// ScalingDownHysteresisRounds 降档滞回：连续 3 轮满足降档条件才动作。
	ScalingDownHysteresisRounds = 3
	// DefaultScalingCooldown 两次扩缩之间的最小间隔（防震荡）。
	DefaultScalingCooldown = 2 * time.Minute
	// ScalingTokenRatioThreshold 触发降档的预算消耗近似比例（80%）。
	ScalingTokenRatioThreshold = 0.80
	// computeScaleCooldownTTL 是每任务 lastScaleAt 条目的存活时长：
	// 远超冷却窗，已结束任务的水位靠它淘汰，避免 map 无界增长。
	computeScaleCooldownTTL = time.Hour
)

// ScalingAction 是扩缩决策方向。
type ScalingAction string

const (
	ScaleHold ScalingAction = "hold"
	ScaleUp   ScalingAction = "scale_up"
	ScaleDown ScalingAction = "scale_down"
)

// ScalingSignals 是单轮评估输入信号快照（全部为确定性信号，模型不可写入）。
type ScalingSignals struct {
	// 升档信号（连续轮次由调用方或状态机累计）
	ZeroIntentWithFrontierRounds int  `json:"zero_intent_with_frontier_rounds"`
	ConsecutiveTimeoutRounds     int  `json:"consecutive_timeout_rounds"`
	HighValueFindingConfirmed    bool `json:"high_value_finding_confirmed"`
	ConsecutiveHighValueRounds   int  `json:"consecutive_high_value_rounds"`

	// 降档信号
	NoNewFactOrFindingRounds int     `json:"no_new_fact_or_finding_rounds"`
	TokenUsageRatio          float64 `json:"token_usage_ratio"`
	HighTokenRatioRounds     int     `json:"high_token_ratio_rounds"`
	InClosingPhase           bool    `json:"in_closing_phase"`
	ClosingPhaseRounds       int     `json:"closing_phase_rounds"`
}

// ScalingDecision 是 DecideScaling 的纯函数输出。
type ScalingDecision struct {
	Action   ScalingAction       `json:"action"`
	FromMode agent.ExecutionMode `json:"from_mode"`
	ToMode   agent.ExecutionMode `json:"to_mode"`
	Reason   string              `json:"reason"`
}

func normalizeScalingMode(m agent.ExecutionMode) agent.ExecutionMode {
	switch agent.ExecutionMode(strings.TrimSpace(string(m))) {
	case agent.ModeFast:
		return agent.ModeFast
	case agent.ModeSuperHeavy:
		return agent.ModeSuperHeavy
	default:
		return agent.ModeBalanced
	}
}

func stepModeUp(m agent.ExecutionMode) (agent.ExecutionMode, bool) {
	switch normalizeScalingMode(m) {
	case agent.ModeFast:
		return agent.ModeBalanced, true
	case agent.ModeBalanced:
		return agent.ModeSuperHeavy, true
	default:
		return agent.ModeSuperHeavy, false
	}
}

func stepModeDown(m agent.ExecutionMode) (agent.ExecutionMode, bool) {
	switch normalizeScalingMode(m) {
	case agent.ModeSuperHeavy:
		return agent.ModeBalanced, true
	case agent.ModeBalanced:
		return agent.ModeFast, true
	default:
		return agent.ModeFast, false
	}
}

// DecideScaling 是 D-13-W1 核心纯函数：严格执行滞回、单次一档与冷却间隔。
func DecideScaling(sig ScalingSignals, cur agent.ExecutionMode, lastScaleAt, now time.Time) ScalingDecision {
	from := normalizeScalingMode(cur)
	if !lastScaleAt.IsZero() && now.Sub(lastScaleAt) < DefaultScalingCooldown {
		return ScalingDecision{Action: ScaleHold, FromMode: from, ToMode: from, Reason: "cooldown"}
	}

	// 降档优先检查硬性预算/收尾信号（成本与收尾安全优先于升档）。
	downReason := ""
	switch {
	case sig.InClosingPhase && sig.ClosingPhaseRounds >= ScalingDownHysteresisRounds:
		downReason = "closing_phase"
	case sig.TokenUsageRatio >= ScalingTokenRatioThreshold && sig.HighTokenRatioRounds >= ScalingDownHysteresisRounds:
		downReason = "token_budget_over_80pct"
	case sig.NoNewFactOrFindingRounds >= ScalingDownHysteresisRounds:
		downReason = "no_new_fact_or_finding"
	}
	if downReason != "" {
		next, ok := stepModeDown(from)
		if !ok {
			return ScalingDecision{Action: ScaleHold, FromMode: from, ToMode: from, Reason: "already_min"}
		}
		return ScalingDecision{Action: ScaleDown, FromMode: from, ToMode: next, Reason: downReason}
	}

	// 升档信号（需连续 >= 2 轮成立）。
	upReason := ""
	switch {
	case sig.ZeroIntentWithFrontierRounds >= ScalingUpHysteresisRounds:
		upReason = "zero_intent_with_frontier"
	case sig.ConsecutiveTimeoutRounds >= ScalingUpHysteresisRounds:
		upReason = "consecutive_timeout"
	case sig.HighValueFindingConfirmed && sig.ConsecutiveHighValueRounds >= ScalingUpHysteresisRounds:
		upReason = "high_value_finding_confirmed"
	}
	if upReason != "" {
		next, ok := stepModeUp(from)
		if !ok {
			return ScalingDecision{Action: ScaleHold, FromMode: from, ToMode: from, Reason: "already_max"}
		}
		return ScalingDecision{Action: ScaleUp, FromMode: from, ToMode: next, Reason: upReason}
	}

	return ScalingDecision{Action: ScaleHold, FromMode: from, ToMode: from, Reason: "steady"}
}

// ComputeSelector 管理每任务的冷却水位与扩缩落库/审计/通知。
type ComputeSelector struct {
	PG  *db.DB
	Now func() time.Time

	mu          sync.Mutex
	lastScaleAt map[string]time.Time
}

func NewComputeSelector(pg *db.DB) *ComputeSelector {
	return &ComputeSelector{
		PG:          pg,
		Now:         time.Now,
		lastScaleAt: map[string]time.Time{},
	}
}

func (c *ComputeSelector) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// pruneLastScaleAtLocked 按 TTL 清扫过期的每任务扩缩水位（调用方须持 c.mu）。
func (c *ComputeSelector) pruneLastScaleAtLocked(now time.Time) {
	for id, at := range c.lastScaleAt {
		if now.Sub(at) > computeScaleCooldownTTL {
			delete(c.lastScaleAt, id)
		}
	}
}

// EvaluateAndApply 评估单任务信号并在触发升/降档时通过既有 tasks.execution_mode
// 通道落库、写 compute.scaled 审计并 Notify。绝不触碰 scope 与策略包。
func (c *ComputeSelector) EvaluateAndApply(_ context.Context, t *Task, cur agent.ExecutionMode, sig ScalingSignals) (ScalingDecision, error) {
	if c == nil || t == nil {
		return ScalingDecision{Action: ScaleHold, FromMode: normalizeScalingMode(cur), ToMode: normalizeScalingMode(cur), Reason: "unconfigured"}, nil
	}
	now := c.now()
	c.mu.Lock()
	c.pruneLastScaleAtLocked(now)
	last := c.lastScaleAt[t.ID]
	c.mu.Unlock()

	dec := DecideScaling(sig, cur, last, now)
	if dec.Action == ScaleHold {
		return dec, nil
	}

	if c.PG != nil {
		tid, err := strconv.ParseInt(t.ID, 10, 64)
		if err != nil || tid <= 0 {
			return dec, fmt.Errorf("无效任务 id %q", t.ID)
		}
		if _, err := c.PG.Exec(`UPDATE tasks SET execution_mode=$1 WHERE id=$2`, string(dec.ToMode), tid); err != nil {
			return dec, fmt.Errorf("更新 execution_mode 失败: %w", err)
		}
		payload, _ := json.Marshal(map[string]any{
			"task_id":   t.ID,
			"exp_id":    t.ExpID,
			"action":    dec.Action,
			"from_mode": dec.FromMode,
			"to_mode":   dec.ToMode,
			"reason":    dec.Reason,
			"signals":   sig,
		})
		if _, err := c.PG.AppendAuditEvent(db.AuditEvent{
			Action:  "compute.scaled",
			Actor:   "supervisor",
			Source:  "compute_selector",
			Payload: payload,
		}); err != nil {
			return dec, fmt.Errorf("写入 compute.scaled 审计失败: %w", err)
		}
	}

	c.mu.Lock()
	c.pruneLastScaleAtLocked(now)
	c.lastScaleAt[t.ID] = now
	c.mu.Unlock()
	t.Notify()
	return dec, nil
}

// evaluateComputeScaling 在 Supervisor 消费 SupEventPlanRoundDone 时评估预算近似信号。
func (e *Engine) evaluateComputeScaling(taskID string) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	t, ok := e.m.Task(taskID)
	if !ok || t == nil {
		return
	}
	// 读取当前 execution_mode 与 llm_usage 近似预算比例（H-05 缺失降级口径）。
	var curMode string
	if tid, err := strconv.ParseInt(t.ID, 10, 64); err == nil && tid > 0 {
		_ = e.m.pg.QueryRow(`SELECT COALESCE(execution_mode,'') FROM tasks WHERE id=$1`, tid).Scan(&curMode)
	}
	var sig ScalingSignals
	if v, ok, err := e.m.pg.GetSetting(TaskBudgetTokensSettingKey); err == nil && ok {
		if limit, perr := strconv.ParseInt(strings.TrimSpace(v), 10, 64); perr == nil && limit > 0 {
			if used, uerr := e.m.pg.TotalTokensForTask(t.ID); uerr == nil {
				sig.TokenUsageRatio = float64(used) / float64(limit)
			}
		}
	}
	_, _ = NewComputeSelector(e.m.pg).EvaluateAndApply(context.Background(), t, agent.ExecutionMode(curMode), sig)
}
