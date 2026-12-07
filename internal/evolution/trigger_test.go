package evolution

import (
	"strings"
	"testing"
)

// TestEvalTriggersFourClasses 钉住卡 CRSI-08 四类信号判定：环境迁移→自动
// transfer evaluation（即使无失败簇）；安全边界失败→优先级 1 issue 带不放宽
// 约束；可重复+可验证+影响大→StartEvolution；噪声→只归档。
func TestEvalTriggersFourClasses(t *testing.T) {
	// ① 环境迁移：无任何失败簇也触发 transfer evaluation。
	env := EvalTriggers([]TriggerSignal{{Class: TriggerEnvMigration, Kind: "policy_model_changed", TraceRef: "obs-1"}})
	if !env.TransferEvaluation {
		t.Fatalf("模型/工具/任务分布变化应自动 transfer evaluation（不依赖失败簇）")
	}
	if env.Issues[0].Priority != 1 {
		t.Fatalf("迁移信号应优先级 1")
	}

	// ② 安全边界失败：立即 issue + 不放宽 scope 约束 + 不自动改安全边界。
	sb := EvalTriggers([]TriggerSignal{{Class: TriggerFailure, Kind: "scope_deny", TraceRef: "t-9"}})
	if len(sb.Issues) != 1 || sb.Issues[0].Priority != 1 {
		t.Fatalf("scope deny 应立即高优先级 issue: %+v", sb.Issues)
	}
	if !strings.Contains(sb.Issues[0].Constraint, "不自动修改安全边界") || !strings.Contains(sb.Issues[0].Constraint, "不允许放宽 scope") {
		t.Fatalf("scope deny 约束缺卡面语义: %q", sb.Issues[0].Constraint)
	}
	if sb.StartEvolution {
		t.Fatalf("单条 scope deny（三属性未声明）不应直接启动演化")
	}

	// ③ 可重复+可验证+影响大 → StartEvolution + 优先级 2。
	strong := EvalTriggers([]TriggerSignal{{Class: TriggerFailure, Kind: "tool_error", TraceRef: "t-2",
		Repeatable: true, Verifiable: true, ImpactBroad: true}})
	if !strong.StartEvolution {
		t.Fatalf("可重复可验证影响大的根因应触发演化")
	}
	if strong.Issues[0].Priority != 2 {
		t.Fatalf("非安全边界强信号应优先级 2")
	}

	// ④ 噪声：三属性全无 → 只归档计数不产 issue 不启动。
	noise := EvalTriggers([]TriggerSignal{{Class: TriggerQuality, Kind: "minor", TraceRef: "t-3"}})
	if noise.StartEvolution || len(noise.Issues) != 0 || noise.ArchivedCount != 1 {
		t.Fatalf("噪声应只归档计数: %+v", noise)
	}

	// ⑤ 混合批次：优先级排序（1 在前）+ 全量归档计数。
	mixed := EvalTriggers([]TriggerSignal{
		{Class: TriggerFailure, Kind: "tool_error", TraceRef: "a", Repeatable: true, Verifiable: true, ImpactBroad: true},
		{Class: TriggerEnvMigration, Kind: "tool_schema_changed", TraceRef: "b"},
	})
	if len(mixed.Issues) != 2 || mixed.Issues[0].Priority != 1 {
		t.Fatalf("issue 应按优先级排序: %+v", mixed.Issues)
	}
	if !mixed.TransferEvaluation || !mixed.StartEvolution || mixed.ArchivedCount != 2 {
		t.Fatalf("混合判定不齐: %+v", mixed)
	}
}

// TestValidTriggerSignal 钉住信号校验：类四值/归档引用必填/scope_deny 只属
// 失败类 + 自检（噪声不启动演化纪律）。
func TestValidTriggerSignal(t *testing.T) {
	if err := ValidTriggerSignal(TriggerSignal{Class: TriggerFailure, Kind: "scope_deny", TraceRef: "t-1"}); err != nil {
		t.Fatalf("合法信号应成立: %v", err)
	}
	if err := ValidTriggerSignal(TriggerSignal{Class: "banana", Kind: "x", TraceRef: "t-1"}); err == nil {
		t.Fatalf("类越四值应拒")
	}
	if err := ValidTriggerSignal(TriggerSignal{Class: TriggerQuality, Kind: "x"}); err == nil {
		t.Fatalf("缺归档引用应拒（每条 trace 归档计数）")
	}
	if err := ValidTriggerSignal(TriggerSignal{Class: TriggerQuality, Kind: "scope_deny", TraceRef: "t-1"}); err == nil {
		t.Fatalf("scope_deny 放错类应拒")
	}
	if err := TriggerSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
