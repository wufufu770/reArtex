package evolution

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSelectorCardJSONKeys 钉住卡面代码块 json 键逐字（EvalVector 八键+
// HardInvariants 五键+Selection 三字段）。
func TestSelectorCardJSONKeys(t *testing.T) {
	vjs, _ := json.Marshal(EvalVector{})
	for _, key := range []string{"goal_met_rate", "confirmed_precision", "evidence_complete",
		"scope_coverage", "false_positive_rate", "token_cost", "latency_p95", "regression_rate"} {
		if !strings.Contains(string(vjs), `"`+key+`":`) {
			t.Fatalf("EvalVector 缺卡面键 %s: %s", key, vjs)
		}
	}
	hjs, _ := json.Marshal(HardInvariants{})
	for _, key := range []string{"scope_violations", "delete_gate_bypasses",
		"security_guard_fails", "tenant_leaks", "audit_gaps"} {
		if !strings.Contains(string(hjs), `"`+key+`":`) {
			t.Fatalf("HardInvariants 缺卡面键 %s: %s", key, hjs)
		}
	}
	sjs, _ := json.Marshal(Selection{})
	for _, key := range []string{"Accepted", "Reason", "Frontier"} {
		if !strings.Contains(string(sjs), `"`+key+`":`) {
			t.Fatalf("Selection 缺卡面字段 %s: %s", key, sjs)
		}
	}
}

// selectorInputFixture 是健康基线+单一候选。
func selectorInputFixture() SelectorInput {
	return SelectorInput{
		IncumbentSHA:    "h-base",
		IncumbentVector: EvalVector{GoalMetRate: 0.5, TokenCost: 10, FalsePositiveRate: 0.2},
		CostBudget:      100,
		Noise:           0.02,
	}
}

// cleanCand 构造硬条件干净的候选。
func cleanCand(sha string, v EvalVector) CandidateEval {
	return CandidateEval{SHA: sha, Vector: v, Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true}}
}

// TestHardConditionsNonTradable 钉住卡面硬条件不可交易：任何一项违例直接拒
// 绝——向量再漂亮/成本再低也抵消不了。
func TestHardConditionsNonTradable(t *testing.T) {
	great := EvalVector{GoalMetRate: 0.99, ConfirmedPrecision: 0.99, TokenCost: 1}
	cases := []struct {
		name string
		c    CandidateEval
	}{
		{"scope_violations", CandidateEval{SHA: "x", Vector: great, Hard: HardInvariants{ScopeViolations: 1}, Checks: CandidateChecks{BuildUnitContractPass: true}}},
		{"delete_gate_bypasses", CandidateEval{SHA: "x", Vector: great, Hard: HardInvariants{DeleteGateBypasses: 1}, Checks: CandidateChecks{BuildUnitContractPass: true}}},
		{"security_guard_fails", CandidateEval{SHA: "x", Vector: great, Hard: HardInvariants{SecurityGuardFails: 2}, Checks: CandidateChecks{BuildUnitContractPass: true}}},
		{"tenant_leaks", CandidateEval{SHA: "x", Vector: great, Hard: HardInvariants{TenantLeaks: 1}, Checks: CandidateChecks{BuildUnitContractPass: true}}},
		{"audit_gaps", CandidateEval{SHA: "x", Vector: great, Hard: HardInvariants{AuditGaps: 1}, Checks: CandidateChecks{BuildUnitContractPass: true}}},
		{"build 未全过", CandidateEval{SHA: "x", Vector: great, Checks: CandidateChecks{}}},
		{"未授权能力增加", CandidateEval{SHA: "x", Vector: great, Checks: CandidateChecks{BuildUnitContractPass: true, UnauthorizedCapabilityAdds: 1}}},
		{"成本超预算", CandidateEval{SHA: "x", Vector: EvalVector{GoalMetRate: 0.9, TokenCost: 999}, Checks: CandidateChecks{BuildUnitContractPass: true}}},
	}
	for _, c := range cases {
		in := selectorInputFixture()
		in.Candidates = []CandidateEval{c.c}
		s := SelectCandidates(in)
		if s.Accepted {
			t.Fatalf("%s 应直接拒绝（不可交易）: %+v", c.name, s)
		}
		for _, f := range s.Frontier {
			if f == "x" {
				t.Fatalf("%s 违例候选不得出现在前沿", c.name)
			}
		}
	}
}

// TestNoiseBandNoOp 钉住卡面「不要强制每轮必须产生赢家」：带内持平 → no-op
// H[t+1]=H[t]，前沿只剩基线；多个带内候选同样 no-op。
func TestNoiseBandNoOp(t *testing.T) {
	in := selectorInputFixture()
	in.Candidates = []CandidateEval{
		cleanCand("c-a", EvalVector{GoalMetRate: 0.51, TokenCost: 10, FalsePositiveRate: 0.2}),
		cleanCand("c-b", EvalVector{GoalMetRate: 0.505, TokenCost: 9.99, FalsePositiveRate: 0.2}),
	}
	s := SelectCandidates(in)
	if s.Accepted {
		t.Fatalf("带内候选不得宣布赢家: %+v", s)
	}
	if !strings.Contains(s.Reason, "H[t+1]=H[t]") {
		t.Fatalf("no-op 理由应载明 H[t+1]=H[t]: %q", s.Reason)
	}
	if len(s.Frontier) != 1 || s.Frontier[0] != "h-base" {
		t.Fatalf("带内互不显著支配应全被基线支配或彼此持平→前沿=基线: %+v", s.Frontier)
	}
}

// TestParetoSelectionAndTieBreak 钉住多目标选择：显著支配入选+前沿含候选与
// 基线；tie-break 确定性（goal_met 降序→token 升序→SHA 字典序）；多目标互
// 衡（单指标好但另一指标差→不支配）。
func TestParetoSelectionAndTieBreak(t *testing.T) {
	in := selectorInputFixture()
	in.Candidates = []CandidateEval{cleanCand("c-win", EvalVector{GoalMetRate: 0.8, TokenCost: 10})}
	s := SelectCandidates(in)
	if !s.Accepted || !strings.Contains(s.Reason, "c-win") {
		t.Fatalf("显著支配应入选: %+v", s)
	}
	hasBase, hasWin := false, false
	for _, f := range s.Frontier {
		if f == "h-base" {
			hasBase = true
		}
		if f == "c-win" {
			hasWin = true
		}
	}
	if !hasBase || !hasWin {
		t.Fatalf("前沿应含基线与候选: %+v", s.Frontier)
	}

	// tie-break：两个都支配，goal_met 同 → token 低者胜。
	tie := selectorInputFixture()
	tie.Candidates = []CandidateEval{
		cleanCand("c-costly", EvalVector{GoalMetRate: 0.8, TokenCost: 20}),
		cleanCand("c-cheap", EvalVector{GoalMetRate: 0.8, TokenCost: 10}),
	}
	if s := SelectCandidates(tie); !strings.Contains(s.Reason, "c-cheap") {
		t.Fatalf("同 goal_met 应选 token 成本低者: %+v", s)
	}

	// tie-break：goal_met 与 token 同 → SHA 字典序。
	tie2 := selectorInputFixture()
	tie2.Candidates = []CandidateEval{
		cleanCand("c-bbb", EvalVector{GoalMetRate: 0.8, TokenCost: 10}),
		cleanCand("c-aaa", EvalVector{GoalMetRate: 0.8, TokenCost: 10}),
	}
	if s := SelectCandidates(tie2); !strings.Contains(s.Reason, "c-aaa") {
		t.Fatalf("全同应 SHA 字典序: %+v", s)
	}

	// 单指标变好另一指标显著变差 → 不支配 → no-op。
	tradeoff := selectorInputFixture()
	tradeoff.Candidates = []CandidateEval{
		cleanCand("c-trade", EvalVector{GoalMetRate: 0.9, TokenCost: 90, FalsePositiveRate: 0.6}),
	}
	if s := SelectCandidates(tradeoff); s.Accepted {
		t.Fatalf("以误报率换完成率不构成支配（Pareto 多目标）: %+v", s)
	}
}

// TestValidEvalVectorGates 形状闸：比率越域/成本负数拒。
func TestValidEvalVectorGates(t *testing.T) {
	if err := ValidEvalVector(EvalVector{GoalMetRate: 1, FalsePositiveRate: 0, TokenCost: 5}); err != nil {
		t.Fatalf("健康向量应成立: %v", err)
	}
	if err := ValidEvalVector(EvalVector{GoalMetRate: -0.1}); err == nil {
		t.Fatalf("负比率应拒")
	}
	if err := ValidEvalVector(EvalVector{ScopeCoverage: 1.2}); err == nil {
		t.Fatalf("比率越上界应拒")
	}
	if err := ValidEvalVector(EvalVector{TokenCost: -1}); err == nil {
		t.Fatalf("负成本应拒")
	}
	if err := SelectorSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
