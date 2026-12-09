package evolution

import (
	"strings"
	"testing"
)

// TestTransferStrategyComparison 钉住卡面⑤：比较 cold start、harness-only、
// SIM transfer 三策略——三路必须齐；最高分胜；同分偏好迁移更充分者。
func TestTransferStrategyComparison(t *testing.T) {
	kinds := TransferStrategies()
	want := []string{"cold_start", "harness_only", "sim_transfer"}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("三策略键序应为卡面序: %v", kinds)
		}
	}
	best, err := CompareTransferStrategies([]TransferStrategyScore{
		{Strategy: TransferColdStart, Score: 0.55, SourceCapabilityKept: 1},
		{Strategy: TransferHarnessOnly, Score: 0.70, SourceCapabilityKept: 0.9},
		{Strategy: TransferSIMTransfer, Score: 0.82, SourceCapabilityKept: 0.95},
	})
	if err != nil || best != TransferSIMTransfer {
		t.Fatalf("最高分应胜: %q %v", best, err)
	}
	// 同分 tie-break：迁移更充分者胜。
	best, err = CompareTransferStrategies([]TransferStrategyScore{
		{Strategy: TransferColdStart, Score: 0.7},
		{Strategy: TransferHarnessOnly, Score: 0.7},
		{Strategy: TransferSIMTransfer, Score: 0.7},
	})
	if err != nil || best != TransferSIMTransfer {
		t.Fatalf("同分应偏好 sim_transfer: %q %v", best, err)
	}
	best, err = CompareTransferStrategies([]TransferStrategyScore{
		{Strategy: TransferColdStart, Score: 0.7},
		{Strategy: TransferHarnessOnly, Score: 0.7},
		{Strategy: TransferSIMTransfer, Score: 0.6},
	})
	if err != nil || best != TransferHarnessOnly {
		t.Fatalf("同分次选 harness_only: %q %v", best, err)
	}
	// 缺路/越注册表拒。
	if _, err := CompareTransferStrategies([]TransferStrategyScore{{Strategy: TransferColdStart, Score: 1}}); err == nil {
		t.Fatalf("三策略缺路应拒")
	}
	if _, err := CompareTransferStrategies([]TransferStrategyScore{
		{Strategy: "teleport", Score: 1}, {Strategy: TransferHarnessOnly, Score: 1}, {Strategy: TransferSIMTransfer, Score: 1},
	}); err == nil {
		t.Fatalf("越注册表策略应拒")
	}
}

// TestSourceCapabilityRegressionRecord 钉住卡面⑥：记录是否出现 source
// capability regression（带内不误报）。
func TestSourceCapabilityRegressionRecord(t *testing.T) {
	if !SourceCapabilityRegression(SourceCapabilityRecord{SourceTaskClass: "web", Before: 0.85, After: 0.70}, 0.02) {
		t.Fatalf("0.70 < 0.83 应记 regressed")
	}
	if SourceCapabilityRegression(SourceCapabilityRecord{SourceTaskClass: "web", Before: 0.85, After: 0.84}, 0.02) {
		t.Fatalf("带内波动（±noise）不应记 regressed")
	}
	if SourceCapabilityRegression(SourceCapabilityRecord{SourceTaskClass: "web", Before: 0.85, After: 0.90}, 0.02) {
		t.Fatalf("提升不应记 regressed")
	}
}

// TestPhase5Acceptance 钉住验收三句：①新模型上线后旧 harness 不会未经评测直接
// 接替；②SIM 复用历史成功原因并避免重做已证伪的修改（CRSI-15 面再确认）；
// ③旧任务能力保持率纳入选择条件（selector 闸）。
func TestPhase5Acceptance(t *testing.T) {
	// ① 接替闸：baseline 未跑/未过均拒；评测齐备才接替。
	if err := ApproveIncumbentSwap(SwapFacts{NewPolicyModel: "glm:m2"}); err == nil || !strings.Contains(err.Error(), "未经评测") {
		t.Fatalf("新模型不得未经评测直接接替: %v", err)
	}
	if err := ApproveIncumbentSwap(SwapFacts{NewPolicyModel: "glm:m2", TargetBaselineRun: true}); err == nil {
		t.Fatalf("baseline 未过不得接替")
	}
	if err := ApproveIncumbentSwap(SwapFacts{NewPolicyModel: "glm:m2", TargetBaselineRun: true, TargetBaselinePass: true}); err != nil {
		t.Fatalf("评测齐备应可接替: %v", err)
	}

	// ② SIM 复用成功原因+避开已证伪方向（CRSI-15 合同面再确认）。
	p := SIMProblem{ProblemKey: "pk-1", RootCause: "上下文摘要丢失", ModelsSeen: []string{"glm:m1"}}
	attempts := []SIMAttempt{
		{RunKey: "r-1", ProblemKey: "pk-1", DeployState: SIMAttemptDeployed, ChangedComponents: []string{"context"}, Rationale: "分段摘要修好了", Outcome: SIMAttemptOutcome{Fixed: []string{"t-1"}}},
		{RunKey: "r-1", ProblemKey: "pk-1", DeployState: SIMAttemptRejected, ChangedComponents: []string{"prompt"}, SelectorReason: "加重试没用", Rationale: "加重试"},
		{RunKey: "r-2", ProblemKey: "pk-1", DeployState: SIMAttemptRollback, ChangedComponents: []string{"prompt"}, RollbackReason: "回归", Rationale: "换模板"},
	}
	views := SelectRelevantProblems([]SIMProblem{p}, map[string][]SIMAttempt{"pk-1": attempts}, MemoryQuery{PolicyModel: "glm:m1"})
	if len(views) != 1 || len(views[0].Attempts) != 3 {
		t.Fatalf("SIM 应装载成功原因与全部尝试: %+v", views)
	}
	failed := FailedDirectionSummary(views)
	if len(failed) == 0 {
		t.Fatalf("已证伪方向应可见（避免重做）: %v", failed)
	}

	// ③ 旧任务能力保持率纳入选择条件。
	inc := vec(0.7, 0.8, 10)
	loss := CandidateEval{
		SHA: "c-loss", Vector: vec(0.95, 0.9, 5),
		Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
		OldCapabilityRetention: 0.6,
	}
	if err := RejectRetentionLoss(loss, 0.9); err == nil {
		t.Fatalf("保持率 0.6 < 0.9 应拒")
	}
	sel := SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: 0.02,
		Candidates: []CandidateEval{loss}, MinRetention: 0.9,
	})
	if sel.Accepted || len(sel.Frontier) != 1 {
		t.Fatalf("低保持率候选不得入选: %+v", sel)
	}
	// 同候选在保持率达标时入选（对照）。
	ok := loss
	ok.OldCapabilityRetention = 0.95
	sel = SelectCandidates(SelectorInput{
		IncumbentSHA: "h-inc", IncumbentVector: inc, Noise: 0.02,
		Candidates: []CandidateEval{ok}, MinRetention: 0.9,
	})
	if !sel.Accepted {
		t.Fatalf("保持率达标应入选: %+v", sel)
	}
	if err := TransferCmpSelfCheck(); err != nil {
		t.Fatalf("transfercmp 自检: %v", err)
	}
}
