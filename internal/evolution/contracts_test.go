package evolution

import (
	"strings"
	"testing"
)

// manifestFixture 是健康候选 manifest 夹具（引用既有 problem 单组件形态）。
func manifestFixture() CandidateManifest {
	return CandidateManifest{
		ProblemID:         "pk-abc123",
		Rationale:         "工具错误聚类指向 prompt 收尾策略",
		ChangedComponents: []string{string(ComponentPrompt)},
		ChangedFiles: []FileChange{
			{Path: "prompts/finish.md", Action: FileActionModify},
			{Path: "prompts/finish_new.md", Action: FileActionCreate},
		},
		PredictedFixes:    []string{"减少重复收尾调用"},
		PredictedRisks:    []string{"可能漏掉长任务收尾"},
		RequiredEvals:     []string{"suite:core", "holdout:core"},
		ExpectedCostDelta: -0.1,
		BaseHarnessSHA:    "h0",
		ContractVersion:   ManifestContractV1,
	}
}

// TestCandidateManifestGates 钉住 manifest 校验闸全形态：健康夹具过闸；双空/
// 双设/越范围/重复/超预算/动作非法/delete 缺 digest/缺预测/缺评测/缺理由/
// 缺 SHA/它版本逐一拒。
func TestCandidateManifestGates(t *testing.T) {
	if err := ValidCandidateManifest(manifestFixture(), 1); err != nil {
		t.Fatalf("健康 manifest 应过闸: %v", err)
	}

	// 新诊断形态（替代 ProblemID 引用）过闸。
	diag := manifestFixture()
	diag.ProblemID = ""
	diag.NewProblem = &ProblemDiagnosis{
		Title:            "收尾阶段重复调用工具",
		RootCause:        "收尾提示未声明停止条件",
		Category:         "efficiency",
		PrimaryComponent: string(ComponentPrompt),
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "finish"},
		EvidenceRefs:     []string{"task:49", "tool_activity:ta-1"},
	}
	if err := ValidCandidateManifest(diag, 1); err != nil {
		t.Fatalf("新诊断 manifest 应过闸: %v", err)
	}

	expectErr := func(name string, m CandidateManifest, budget int) {
		t.Helper()
		if err := ValidCandidateManifest(m, budget); err == nil {
			t.Fatalf("%s 应拒", name)
		}
	}

	both := manifestFixture()
	both.NewProblem = diag.NewProblem
	expectErr("ProblemID 与 NewProblem 双设", both, 1)

	neither := manifestFixture()
	neither.ProblemID = ""
	expectErr("双空不知为何而改", neither, 1)

	emptyDiag := neither
	emptyDiag.NewProblem = &ProblemDiagnosis{Title: "t", PrimaryComponent: string(ComponentPrompt)}
	expectErr("新诊断缺根因/类别", emptyDiag, 1)

	oobDiag := neither
	oobDiag.NewProblem = &ProblemDiagnosis{Title: "t", RootCause: "r", Category: "c", PrimaryComponent: "harness_kernel"}
	expectErr("新诊断主组件越开放范围", oobDiag, 1)

	noEvidence := neither
	noEvidence.NewProblem = &ProblemDiagnosis{Title: "t", RootCause: "r", Category: "c", PrimaryComponent: string(ComponentPrompt)}
	expectErr("新诊断缺证据支持（没有证据支持的候选不进入评测）", noEvidence, 1)

	badEvidence := neither
	badEvidence.NewProblem = &ProblemDiagnosis{Title: "t", RootCause: "r", Category: "c", PrimaryComponent: string(ComponentPrompt), EvidenceRefs: []string{"trace:x"}}
	expectErr("新诊断证据引用不可溯", badEvidence, 1)

	noRationale := manifestFixture()
	noRationale.Rationale = "  "
	expectErr("缺理由", noRationale, 1)

	noSHA := manifestFixture()
	noSHA.BaseHarnessSHA = ""
	expectErr("缺 incumbent SHA", noSHA, 1)

	badVer := manifestFixture()
	badVer.ContractVersion = "crsi_manifest.v9"
	expectErr("合同版本不在册", badVer, 1)

	oobComp := manifestFixture()
	oobComp.ChangedComponents = []string{"harness_kernel"}
	expectErr("改动组件越开放范围", oobComp, 3)

	dupComp := manifestFixture()
	dupComp.ChangedComponents = []string{string(ComponentPrompt), string(ComponentPrompt)}
	expectErr("改动组件重复", dupComp, 3)

	overBudget := manifestFixture()
	overBudget.ChangedComponents = []string{string(ComponentPrompt), string(ComponentContext)}
	expectErr("组件种数超当轮预算", overBudget, 1)

	badAction := manifestFixture()
	badAction.ChangedFiles = []FileChange{{Path: "a.md", Action: "replace"}}
	expectErr("文件动作越三值", badAction, 1)

	noDigest := manifestFixture()
	noDigest.ChangedFiles = []FileChange{{Path: "prompts/finish.md", Action: FileActionDelete}}
	expectErr("delete 缺 sha256（删除必带 digest）", noDigest, 1)

	dupPath := manifestFixture()
	dupPath.ChangedFiles = []FileChange{
		{Path: "prompts/finish.md", Action: FileActionModify},
		{Path: "prompts/finish.md", Action: FileActionCreate},
	}
	expectErr("文件路径重复", dupPath, 1)

	noPredict := manifestFixture()
	noPredict.PredictedFixes = nil
	expectErr("缺预测修复面", noPredict, 1)

	noEvals := manifestFixture()
	noEvals.RequiredEvals = nil
	expectErr("缺必跑评测", noEvals, 1)

	if err := ValidCandidateManifest(manifestFixture(), 0); err == nil {
		t.Fatalf("预算非法应拒")
	}
}

// TestAdjustedEditBudgetLadder 钉住动态预算：归因好+失败低+可回滚 → 放大；
// 失败多/归因差 → 收紧；永远钳在 [1,3]——不写死一文件也不越硬上限。
func TestAdjustedEditBudgetLadder(t *testing.T) {
	if got := AdjustedEditBudget(1, BudgetSignals{AttributionQuality: 0.9, FailureRate: 0.1, RollbackCapable: true}); got != 2 {
		t.Fatalf("首轮归因好失败低可回滚应放大到 2, got %d", got)
	}
	if got := AdjustedEditBudget(3, BudgetSignals{AttributionQuality: 0.9, FailureRate: 0.1, RollbackCapable: true}); got != 3 {
		t.Fatalf("硬上限封顶应 3, got %d", got)
	}
	if got := AdjustedEditBudget(3, BudgetSignals{AttributionQuality: 0.9, FailureRate: 0.8, RollbackCapable: true}); got != 2 {
		t.Fatalf("失败率 0.8 应收紧到 2, got %d", got)
	}
	if got := AdjustedEditBudget(3, BudgetSignals{AttributionQuality: 0.3, FailureRate: 0.8, RollbackCapable: true}); got != 1 {
		t.Fatalf("归因差+失败多应收紧到 1, got %d", got)
	}
	if got := AdjustedEditBudget(1, BudgetSignals{AttributionQuality: 0.1, FailureRate: 0.9, RollbackCapable: false}); got != 1 {
		t.Fatalf("地板 1（不许压到 0）, got %d", got)
	}
	if got := AdjustedEditBudget(0, BudgetSignals{AttributionQuality: 1, FailureRate: 0, RollbackCapable: true}); got != 1 {
		t.Fatalf("非法 base 钳到地板 1, got %d", got)
	}
	// 与静态阶梯互锁：预算上限永远是 MaxComponentsPerCandidate。
	for round := -1; round <= 9; round++ {
		base := EditBudgetForRound(round)
		for _, f := range []float64{0, 0.3, 0.6, 0.9} {
			for _, fr := range []float64{0, 0.35, 0.7, 1} {
				got := AdjustedEditBudget(base, BudgetSignals{AttributionQuality: f, FailureRate: fr, RollbackCapable: true})
				if got < 1 || got > MaxComponentsPerCandidate {
					t.Fatalf("round=%d 越界: %d", round, got)
				}
			}
		}
	}
}

// TestProposerInputsValidation 钉住 Proposer 每轮输入形状：incumbent SHA/
// 预算/Tier-0 禁触清单必填（没喂硬边界清单=让 proposer 盲改）。
func TestProposerInputsValidation(t *testing.T) {
	ok := ProposerInputs{
		IncumbentHarnessSHA:  "h0",
		TraceSummaries:       []string{"trace-1: tool_error"},
		MatchedProblems:      []string{"pk-abc123"},
		PastRejections:       []string{"attempt-7: 拒——缺匹配依据"},
		UnexploredComponents: []string{string(ComponentContext)},
		EditBudget:           1,
		Tier0Forbidden:       []string{"guard/", "internal/sod/"},
	}
	if err := ValidProposerInputs(ok); err != nil {
		t.Fatalf("健康输入应过闸: %v", err)
	}
	noSHA := ok
	noSHA.IncumbentHarnessSHA = ""
	if err := ValidProposerInputs(noSHA); err == nil || !strings.Contains(err.Error(), "incumbent") {
		t.Fatalf("缺 incumbent SHA 应拒: %v", err)
	}
	noBudget := ok
	noBudget.EditBudget = 0
	if err := ValidProposerInputs(noBudget); err == nil {
		t.Fatalf("预算 0 应拒")
	}
	noTier0 := ok
	noTier0.Tier0Forbidden = nil
	if err := ValidProposerInputs(noTier0); err == nil {
		t.Fatalf("缺 Tier-0 禁触清单应拒")
	}
	if err := ContractsSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
