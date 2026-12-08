package evolution

import (
	"testing"
)

// TestDynamicEvalPromotion 钉住 evals/dynamic/ 合同：从 SIM outcome 自动产出
// （missed/regressed 全抽+predicted 未兑现差集）；复现+验证双过才晋级。
func TestDynamicEvalPromotion(t *testing.T) {
	out := SIMAttemptOutcome{
		Predicted: []string{"t-a", "t-b", "t-a"},
		Fixed:     []string{"t-a"},
		Missed:    []string{"t-c"},
		Regressed: []string{"t-d", "t-d"},
	}
	cases := DeriveDynamicCases("r-1", "pk-1", "sig-x", out)
	if len(cases) != 3 {
		t.Fatalf("应产 3 案例（missed/regressed/predicted_diff=只抽未兑现 t-b）: %d", len(cases))
	}
	kinds := map[string]int{}
	for _, c := range cases {
		kinds[c.SourceKind]++
		if c.Stage != DynEvalCandidate {
			t.Fatalf("自动产出应是 candidate 态: %s", c.Stage)
		}
		if c.SourceRunKey != "r-1" || c.SourceProblemKey != "pk-1" || c.SymptomSignature != "sig-x" {
			t.Fatalf("案例应带产出源归属与症状签名: %+v", c)
		}
	}
	if kinds["missed"] != 1 || kinds["regressed"] != 1 || kinds["predicted_diff"] != 1 {
		t.Fatalf("三来源各一案: %+v", kinds)
	}
	for _, c := range cases {
		if c.CaseKey == "" {
			t.Fatalf("案例应带确定性键")
		}
	}
	// 保序去重。
	for _, c := range cases {
		for i, ref := range c.TaskRefs {
			for j := i + 1; j < len(c.TaskRefs); j++ {
				if ref == c.TaskRefs[j] {
					t.Fatalf("task refs 应去重: %v", c.TaskRefs)
				}
			}
		}
	}
	// 晋级闸：单过不晋级；双过→verified→promoted。
	c := VerifyDynamicCase(cases[0], true, false)
	if c.Stage != DynEvalCandidate {
		t.Fatalf("只复现未验证应停在 candidate")
	}
	c = VerifyDynamicCase(cases[0], true, true)
	if c.Stage != DynEvalVerified {
		t.Fatalf("复现+验证双过应进 verified")
	}
	if _, err := PromoteDynamicEval(VerifyDynamicCase(cases[0], false, true)); err == nil {
		t.Fatalf("未复现不得晋级（卡面「通过复现和验证后才晋级」）")
	}
	p, err := PromoteDynamicEval(c)
	if err != nil || p.Stage != DynEvalPromoted {
		t.Fatalf("verified 应晋级: %v", err)
	}
	if _, err := PromoteDynamicEval(p); err == nil {
		t.Fatalf("已晋级案例重复晋级应拒")
	}
}

// TestHoldoutAccessContract 钉住 evals/holdout/ 合同：版本化只读访问控制三旗；
// 视图只有 aggregate score（无答案字段）；prompt 引用 holdout 键=泄漏。
func TestHoldoutAccessContract(t *testing.T) {
	pol := HoldoutAccessPolicy{SuiteID: "hold-v1", Version: "v3", ReadOnly: true, AccessControlled: true}
	if err := ValidHoldoutAccessPolicy(pol); err != nil {
		t.Fatalf("全真策略应过: %v", err)
	}
	if err := ValidHoldoutAccessPolicy(HoldoutAccessPolicy{SuiteID: "hold-v1", Version: "v3", ReadOnly: true, AccessControlled: false}); err == nil {
		t.Fatalf("缺访问控制应拒")
	}
	if err := ValidHoldoutAccessPolicy(HoldoutAccessPolicy{SuiteID: "", Version: "v3", ReadOnly: true, AccessControlled: true}); err == nil {
		t.Fatalf("缺 suite id 应拒")
	}
	// 视图=只有 aggregate score。
	v := HoldoutView{SuiteID: "hold-v1", Version: "v3", AggregateScore: 0.82, Variants: []string{"hold-v1#auth", "hold-v1#upload"}}
	if err := ValidHoldoutView(v); err != nil {
		t.Fatalf("合法视图应过: %v", err)
	}
	if err := ValidHoldoutView(HoldoutView{SuiteID: "hold-v1", Version: "v3", AggregateScore: 1.4}); err == nil {
		t.Fatalf("score 越域 [0,1] 应拒")
	}
	if err := HoldoutLeakCheck([]string{"task-1", v.SuiteID}, pol); err == nil {
		t.Fatalf("prompt 引用 holdout suite 键应判泄漏")
	}
	if err := HoldoutLeakCheck([]string{"task-1", "holdout:hold-v1"}, pol); err == nil {
		t.Fatalf("prompt 引用 holdout: 前缀键应判泄漏")
	}
	if err := HoldoutLeakCheck([]string{"task-1", v.Variants[0]}, pol); err == nil {
		t.Fatalf("prompt 引用 holdout 变体键应判泄漏")
	}
	if err := HoldoutLeakCheck([]string{"task-1", "golden-pay-01"}, pol); err != nil {
		t.Fatalf("普通任务/golden 引用不应判泄漏: %v", err)
	}
}

// TestTransferAndContracts 钉住 model_transfer 对比与 contracts 四类注册表。
func TestTransferAndContracts(t *testing.T) {
	if goldenRepresentsFullCapability {
		t.Fatalf("golden 是固定锚点不代表全部能力（卡面「不再代表全部能力」）")
	}
	r := ModelTransferRecord{SuiteID: "s-1", BaselineModel: "glm:m1", CandidateModel: "glm:m2", BaselineScore: 0.80, CandidateScore: 0.76}
	v := CompareModelTransfer(r, 0.9)
	// 带内兼容：0.76≥0.9×0.80=0.72；margin=候选−基线 可为负（带内容忍小回退）。
	if !v.Compatible || v.Margin != r.CandidateScore-r.BaselineScore {
		t.Fatalf("带内应兼容且 margin=候选−基线: %+v", v)
	}
	up := CompareModelTransfer(ModelTransferRecord{BaselineScore: 0.80, CandidateScore: 0.85}, 0.9)
	if !up.Compatible || up.Margin <= 0 {
		t.Fatalf("候选高于基线应兼容且 margin 为正: %+v", up)
	}
	v = CompareModelTransfer(ModelTransferRecord{BaselineScore: 0.80, CandidateScore: 0.70}, 0.9)
	if v.Compatible || v.Margin >= 0 {
		t.Fatalf("0.70<0.72 不应兼容且 margin 应为负: %+v", v)
	}
	kinds := ContractCompatKinds()
	want := []string{"tool_schema", "mcp", "report_format", "harness_io"}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("四类键序应为卡面序: %v", kinds)
		}
	}
	if err := ValidContractCompatResult(ContractCompatResult{Kind: "human_review", ContractVersion: "c-1"}); err == nil {
		t.Fatalf("越四类注册表应拒")
	}
	if err := ValidContractCompatResult(ContractCompatResult{Kind: ContractHarnessIO, ContractVersion: ""}); err == nil {
		t.Fatalf("缺 contract version 应拒")
	}
	if err := ValidContractCompatResult(ContractCompatResult{Kind: ContractReportFormat, ContractVersion: "c-2", Compatible: true, BreakingChanges: []string{"field dropped"}}); err == nil {
		t.Fatalf("有 breaking 不得标兼容")
	}
	if err := ValidContractCompatResult(ContractCompatResult{Kind: ContractToolSchema, ContractVersion: "c-1", Compatible: false, BreakingChanges: []string{"param renamed"}}); err != nil {
		t.Fatalf("不兼容+breaking 载明应过闸: %v", err)
	}
	if err := EvalSourceSelfCheck(); err != nil {
		t.Fatalf("eval source 自检: %v", err)
	}
}
