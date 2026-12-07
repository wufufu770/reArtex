package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestResolveAutoProfileDepthOverlay 钉住 AUTO-10 深度叠加：预算乘子与
// 复测范围按深度档走（深度只扩充工作量与验证范围），模式/难度基线不动；
// 空/非法深度=C-02A 原画像（存量任务无 AUTO 值的兼容路径）。
func TestResolveAutoProfileDepthOverlay(t *testing.T) {
	cases := []struct {
		name       string
		depth      string
		wantFactor float64
		wantScope  string
	}{
		{"quick 收紧预算只测关键面", db.TaskExecutionDepthQuick, 0.7, RetestScopeKeyOnly},
		{"standard 基准", db.TaskExecutionDepthStandard, 1.0, RetestScopeHighPlus},
		{"deep 放大预算并带证据链", db.TaskExecutionDepthDeep, 1.5, RetestScopeImportantAndChain},
		{"comprehensive 范围内最大化", db.TaskExecutionDepthComprehensive, 2.0, RetestScopeAllApplicable},
	}
	for _, tc := range cases {
		p := ResolveAutoProfile(db.TaskDifficultyMedium, "", tc.depth, "")
		if p.TokenBudgetFactor != tc.wantFactor {
			t.Errorf("%s: factor=%f, want %f", tc.name, p.TokenBudgetFactor, tc.wantFactor)
		}
		if p.RetestScope != tc.wantScope {
			t.Errorf("%s: 复测范围=%s, want %s", tc.name, p.RetestScope, tc.wantScope)
		}
		if p.Mode != ModeBalanced || p.WorkerConcurrency != 3 || p.TokenBudget != 2 || p.PlannerRounds != 6 {
			t.Errorf("%s: 模式/难度基线被动了: %+v", tc.name, p)
		}
	}
	// 空深度=旧任务兼容：画像与 ResolveProfile 逐字段一致。
	if got, want := ResolveAutoProfile(db.TaskDifficultyMedium, "", "", ""), ResolveProfile(db.TaskDifficultyMedium, ""); got != want {
		t.Errorf("空深度应=C-02A 原画像: got %+v, want %+v", got, want)
	}
	// 非法深度不改画像（带外值被上游 400 拒，纯函数不二次校验）。
	if p := ResolveAutoProfile(db.TaskDifficultyMedium, "", "exhaustive", ""); p.TokenBudgetFactor != 1.0 {
		t.Errorf("非法深度不应改 factor: %f", p.TokenBudgetFactor)
	}
	// 深度叠加作用于全部模式基线（fast 基准 ×2.0 也成立）。
	if p := ResolveAutoProfile(db.TaskDifficultyEasy, "fast", db.TaskExecutionDepthComprehensive, ""); p.TokenBudgetFactor != 2.0 || p.RetestScope != RetestScopeAllApplicable {
		t.Errorf("fast 基线深度叠加失效: %+v", p)
	}
}

// TestResolveAutoProfileTopologyAndOracle 钉住拓扑与 oracle 纪律：
// single 拓扑强制并发 1（资源并发≠agent 数；delegated/auto 不在这里放大）；
// expert 一律 RequireOracle（模式降档也保留）；非 expert 保持基线。
func TestResolveAutoProfileTopologyAndOracle(t *testing.T) {
	for _, mode := range []ExecutionMode{ModeFast, ModeBalanced, ModeSuperHeavy} {
		base := ResolveProfile(db.TaskDifficultyMedium, string(mode))
		p := ResolveAutoProfile(db.TaskDifficultyMedium, string(mode), db.TaskExecutionDepthStandard, db.TaskExecutionTopologySingle)
		if p.WorkerConcurrency != 1 {
			t.Errorf("single 拓扑应强制并发 1（%s 基线 %d）: %d", mode, base.WorkerConcurrency, p.WorkerConcurrency)
		}
		p2 := ResolveAutoProfile(db.TaskDifficultyMedium, string(mode), db.TaskExecutionDepthStandard, db.TaskExecutionTopologyDelegated)
		if p2.WorkerConcurrency != base.WorkerConcurrency {
			t.Errorf("delegated 不应在解析层放大并发（%s）: %d", mode, p2.WorkerConcurrency)
		}
	}
	// expert+fast（模式降档）仍 RequireOracle=true。
	if p := ResolveAutoProfile(db.TaskDifficultyExpert, "fast", db.TaskExecutionDepthQuick, ""); !p.RequireOracle {
		t.Error("expert 应一律 RequireOracle（模式降档也保留）")
	}
	if p := ResolveAutoProfile(db.TaskDifficultyMedium, "balanced", db.TaskExecutionDepthDeep, ""); p.RequireOracle {
		t.Error("非 expert 基线不应 RequireOracle")
	}
	if p := ResolveAutoProfile(db.TaskDifficultyExpert, "super_heavy", "", ""); !p.RequireOracle {
		t.Error("expert+super_heavy 应 RequireOracle")
	}
}

// TestRetestSuggestedNewScopes 钉住 RetestSuggested 对 AUTO-10 新范围值
// 的映射：important_and_chain=high+critical；all_applicable=四档全建议；
// 既有三值行为不变（旧调用点兼容）。
func TestRetestSuggestedNewScopes(t *testing.T) {
	cases := []struct {
		scope    string
		critical bool
		high     bool
		medium   bool
	}{
		{RetestScopeImportantAndChain, true, true, false},
		{RetestScopeAllApplicable, true, true, true},
		{RetestScopeKeyOnly, true, false, false},
		{RetestScopeHighPlus, true, true, false},
		{RetestScopeAll, true, true, true},
	}
	for _, tc := range cases {
		if got := RetestSuggested(tc.scope, "critical"); got != tc.critical {
			t.Errorf("%s critical=%v, want %v", tc.scope, got, tc.critical)
		}
		if got := RetestSuggested(tc.scope, "High"); got != tc.high {
			t.Errorf("%s high=%v, want %v", tc.scope, got, tc.high)
		}
		if got := RetestSuggested(tc.scope, "medium"); got != tc.medium {
			t.Errorf("%s medium=%v, want %v", tc.scope, got, tc.medium)
		}
	}
	if RetestSuggested("exhaustive", "critical") {
		t.Error("带外范围不应建议复测")
	}
}
