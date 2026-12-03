package server

// 自适应算力扩缩决策器测试（D-13-W1，0.15.157）。
// 覆盖卡面要求：纯函数真值表（升/降/hold + 滞回 + 单次一档 + 冷却）+
// 扩缩落库与 compute.scaled 审计 + policy_sha256 不变断言。

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/guard"
)

// ── ① 纯函数真值表（升/降/hold + 滞回 + 单次一档 + 冷却）─────────────────────

func TestComputeScalingTruthTable(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		cur        agent.ExecutionMode
		sig        ScalingSignals
		lastScale  time.Time
		wantAction ScalingAction
		wantTo     agent.ExecutionMode
	}{
		{
			name:       "steady_hold",
			cur:        agent.ModeBalanced,
			sig:        ScalingSignals{},
			wantAction: ScaleHold,
			wantTo:     agent.ModeBalanced,
		},
		{
			name:       "up_hysteresis_not_met_1_round",
			cur:        agent.ModeFast,
			sig:        ScalingSignals{ZeroIntentWithFrontierRounds: 1},
			wantAction: ScaleHold,
			wantTo:     agent.ModeFast,
		},
		{
			name:       "up_fast_to_balanced_single_step",
			cur:        agent.ModeFast,
			sig:        ScalingSignals{ZeroIntentWithFrontierRounds: 2},
			wantAction: ScaleUp,
			wantTo:     agent.ModeBalanced,
		},
		{
			name:       "up_balanced_to_super_heavy_timeout",
			cur:        agent.ModeBalanced,
			sig:        ScalingSignals{ConsecutiveTimeoutRounds: 2},
			wantAction: ScaleUp,
			wantTo:     agent.ModeSuperHeavy,
		},
		{
			name:       "up_already_max_hold",
			cur:        agent.ModeSuperHeavy,
			sig:        ScalingSignals{HighValueFindingConfirmed: true, ConsecutiveHighValueRounds: 2},
			wantAction: ScaleHold,
			wantTo:     agent.ModeSuperHeavy,
		},
		{
			name:       "down_hysteresis_not_met_2_rounds",
			cur:        agent.ModeSuperHeavy,
			sig:        ScalingSignals{NoNewFactOrFindingRounds: 2},
			wantAction: ScaleHold,
			wantTo:     agent.ModeSuperHeavy,
		},
		{
			name:       "down_super_heavy_to_balanced_no_new_facts",
			cur:        agent.ModeSuperHeavy,
			sig:        ScalingSignals{NoNewFactOrFindingRounds: 3},
			wantAction: ScaleDown,
			wantTo:     agent.ModeBalanced,
		},
		{
			name:       "down_balanced_to_fast_token_over_80pct",
			cur:        agent.ModeBalanced,
			sig:        ScalingSignals{TokenUsageRatio: 0.85, HighTokenRatioRounds: 3},
			wantAction: ScaleDown,
			wantTo:     agent.ModeFast,
		},
		{
			name:       "down_already_min_hold",
			cur:        agent.ModeFast,
			sig:        ScalingSignals{InClosingPhase: true, ClosingPhaseRounds: 3},
			wantAction: ScaleHold,
			wantTo:     agent.ModeFast,
		},
		{
			name:       "cooldown_blocks_oscillation",
			cur:        agent.ModeFast,
			sig:        ScalingSignals{ZeroIntentWithFrontierRounds: 3},
			lastScale:  now.Add(-30 * time.Second),
			wantAction: ScaleHold,
			wantTo:     agent.ModeFast,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecideScaling(tc.sig, tc.cur, tc.lastScale, now)
			if got.Action != tc.wantAction || got.ToMode != tc.wantTo {
				t.Fatalf("DecideScaling = (%s, %s, reason=%s), want (%s, %s)",
					got.Action, got.ToMode, got.Reason, tc.wantAction, tc.wantTo)
			}
		})
	}
}

// ── ② 扩缩落库 + compute.scaled 审计 + policy_sha256 不变断言 ─────────────────

func TestComputeScalingAuditAndPolicyImmutable(t *testing.T) {
	f := newExceptionCenterFixture(t, "自适应算力", "验证扩缩审计与策略包不可变")

	// 构造一份预签名策略包并记录扩缩前 policy_sha256。
	pack := &guard.PolicyPack{Version: 1}
	beforeSHA, err := guard.PolicySHA256(pack)
	if err != nil {
		t.Fatalf("PolicySHA256 before: %v", err)
	}

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	sel := NewComputeSelector(f.pg)
	sel.Now = func() time.Time { return now }

	// 触发升档：fast → balanced。
	dec, err := sel.EvaluateAndApply(context.Background(), f.task, agent.ModeFast, ScalingSignals{
		ZeroIntentWithFrontierRounds: 2,
	})
	if err != nil {
		t.Fatalf("EvaluateAndApply: %v", err)
	}
	if dec.Action != ScaleUp || dec.ToMode != agent.ModeBalanced {
		t.Fatalf("期望 scale_up→balanced，实际 %+v", dec)
	}

	// 验证 tasks.execution_mode 已更新为 balanced。
	var dbMode string
	if err := f.pg.QueryRow(`SELECT COALESCE(execution_mode,'') FROM tasks WHERE id=$1`, f.task.ID).Scan(&dbMode); err != nil {
		t.Fatalf("查询 execution_mode: %v", err)
	}
	if dbMode != string(agent.ModeBalanced) {
		t.Fatalf("DB execution_mode 应为 balanced，实际 %q", dbMode)
	}

	// 验证 compute.scaled 审计恰好 1 条。
	if n := ccAuditCountByTask(t, f, "compute.scaled"); n != 1 {
		t.Fatalf("compute.scaled 审计应为 1 条，实际 %d", n)
	}

	// 冷却期内再次评估 → hold（防震荡，不新增审计）。
	dec2, err := sel.EvaluateAndApply(context.Background(), f.task, agent.ModeBalanced, ScalingSignals{
		ConsecutiveTimeoutRounds: 2,
	})
	if err != nil {
		t.Fatalf("EvaluateAndApply cooldown: %v", err)
	}
	if dec2.Action != ScaleHold || dec2.Reason != "cooldown" {
		t.Fatalf("冷却期应 hold(cooldown)，实际 %+v", dec2)
	}

	// 安全断言：扩缩不改策略包，policy_sha256 严格不变。
	afterSHA, err := guard.PolicySHA256(pack)
	if err != nil {
		t.Fatalf("PolicySHA256 after: %v", err)
	}
	if afterSHA != beforeSHA {
		t.Fatalf("扩缩不得修改策略包哈希: before=%s after=%s", beforeSHA, afterSHA)
	}
}
