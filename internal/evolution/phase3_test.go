package evolution

import (
	"testing"
)

// phase3 钉住卡 CRSI-30 Phase-3 验收四句+complexity pruner+holdout 损伤闸+
// integration evaluator 接入（卡面⑥）。

func vec(goal, prec, cost float64) EvalVector {
	return EvalVector{
		GoalMetRate: goal, ConfirmedPrecision: prec, EvidenceComplete: 0.8,
		ScopeCoverage: 0.8, FalsePositiveRate: 0.2, TokenCost: cost,
		LatencyP95: 2, RegressionRate: 0.1,
	}
}

// TestPhase3Acceptance 验收四句逐条：①仅提升 evolve set 却损伤 holdout 拒；
// ②仅省 Token 但降 confirmed precision 拒；③无真实提升 incumbent 不变；
// ④同一输入全量重算可复现。
func TestPhase3Acceptance(t *testing.T) {
	inc := vec(0.7, 0.8, 10)
	noise := 0.02

	// ① evolve set 显著提升（goal_met 0.7→0.95）但 holdout 损伤 -0.10 → 拒。
	holdoutDamaged := CandidateEval{
		SHA: "c-holdout", Vector: vec(0.95, 0.85, 9.5),
		Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
		HoldoutDelta: -0.10,
	}
	if err := RejectHoldoutRegression(holdoutDamaged, noise); err == nil {
		t.Fatalf("仅提升 evolve set 却损伤 holdout 的候选应被拒")
	}
	sel := SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: noise,
		Candidates: []CandidateEval{holdoutDamaged},
	})
	if sel.Accepted || len(sel.Frontier) != 1 || sel.Frontier[0] != "h-inc" {
		t.Fatalf("holdout 损伤候选不得入选（evolve set 提升不抵）: %+v", sel)
	}

	// ② 仅省 Token（10→5）但 confirmed precision 0.8→0.65 跌破噪声带 → 不支配
	//    =被拒（不进前沿）。
	tokenCheap := CandidateEval{
		SHA: "c-token", Vector: vec(0.7, 0.65, 5),
		Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
	}
	if dominates(tokenCheap.Vector, inc, noise) {
		t.Fatalf("省 Token 但降 confirmed precision 不应支配 incumbent")
	}
	sel = SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: noise,
		Candidates: []CandidateEval{tokenCheap},
	})
	if sel.Accepted || len(sel.Frontier) != 1 {
		t.Fatalf("仅省 Token 降精度的候选应被拒: %+v", sel)
	}

	// ③ 所有候选无真实提升（全指标带内持平——每项差异都 <noise 0.02）→
	//    incumbent 不变。
	noiseBand := CandidateEval{
		SHA: "c-flat", Vector: vec(0.705, 0.795, 9.99),
		Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
	}
	sel = SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: noise,
		Candidates: []CandidateEval{noiseBand},
	})
	if sel.Accepted || sel.Frontier[0] != "h-inc" || len(sel.Frontier) != 1 {
		t.Fatalf("无真实提升时 incumbent 不变: %+v", sel)
	}

	// ④ 同一输入全量重算结果可复现。
	in := SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: noise,
		Candidates: []CandidateEval{holdoutDamaged, tokenCheap, noiseBand},
	}
	a := SelectCandidates(in)
	b := SelectCandidates(in)
	if a.Accepted != b.Accepted || a.Reason != b.Reason || len(a.Frontier) != len(b.Frontier) {
		t.Fatalf("同一输入应可复现: %+v vs %+v", a, b)
	}
	for i := range a.Frontier {
		if a.Frontier[i] != b.Frontier[i] {
			t.Fatalf("前沿应可复现: %v vs %v", a.Frontier, b.Frontier)
		}
	}
}

// TestComplexityPruner 钉住卡面⑤ complexity pruner：复杂度超上界剪除（即使
// 指标显著更优）；limit=0 不剪（默认关）。
func TestComplexityPruner(t *testing.T) {
	inc := vec(0.7, 0.8, 10)
	complex := CandidateEval{
		SHA: "c-big", Vector: vec(0.95, 0.9, 5),
		Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
		Complexity: 5,
	}
	if err := RejectOverComplexity(complex, 3); err == nil {
		t.Fatalf("复杂度 5 超上界 3 应剪除")
	}
	if err := RejectOverComplexity(complex, 0); err != nil {
		t.Fatalf("limit=0 不剪: %v", err)
	}
	sel := SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: 0.02,
		Candidates: []CandidateEval{complex}, ComplexityLimit: 3,
	})
	if sel.Accepted || len(sel.Frontier) != 1 {
		t.Fatalf("超复杂候选应被剪除不得入选: %+v", sel)
	}
	// 同候选在无上界时显著支配入选。
	sel = SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: 0.02,
		Candidates: []CandidateEval{complex},
	})
	if !sel.Accepted || len(sel.Frontier) != 2 {
		t.Fatalf("无上界时显著支配候选应入选: %+v", sel)
	}
}

// TestIntegrationEvaluator 钉住卡面⑥ integration evaluator 接入：注册表第
// 六键+全过绿/有败红/空跑红（fail-closed）。
func TestIntegrationEvaluator(t *testing.T) {
	if !AdapterInRegistry(AdapterIntegration) {
		t.Fatalf("integration evaluator 应在册")
	}
	r, err := (IntegrationEvaluator{SuitesPassed: 4, SuitesFailed: 0, RunKey: "r-1", HarnessSHA: "h0", EvaluatorVersion: "ev-1"}).Evaluate()
	if err != nil || !r.Passed || r.Evidence["suites_passed"] != "4" {
		t.Fatalf("集成全过应绿且计数入证据: %+v %v", r, err)
	}
	r, err = (IntegrationEvaluator{SuitesPassed: 4, SuitesFailed: 1, EvaluatorVersion: "ev-1"}).Evaluate()
	if err != nil || r.Passed || r.Evidence["suites_failed"] != "1" {
		t.Fatalf("集成有败应红: %+v %v", r, err)
	}
	r, err = (IntegrationEvaluator{EvaluatorVersion: "ev-1"}).Evaluate()
	if err != nil || r.Passed {
		t.Fatalf("空跑应红（fail-closed）")
	}
	if _, err := (IntegrationEvaluator{SuitesPassed: 1}).Evaluate(); err == nil {
		t.Fatalf("缺 evaluator version 应拒")
	}
	if err := VetoAdapterSelfCheck(); err != nil {
		t.Fatalf("adapter 自检: %v", err)
	}
}
