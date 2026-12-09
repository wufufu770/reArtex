package evolution

import (
	"strings"
	"testing"
)

// TestObservationNormalization 钉住卡面②：七源归一成 observations——七源键序
// 逐字、保序去重（kind+ref 为键）、越注册表源/坏引用/越严重程度册拒。
func TestObservationNormalization(t *testing.T) {
	kinds := ObservationKinds()
	want := []string{"task_failure", "task_success", "tool_error", "goal_gate", "evidence_validation", "retest", "cost"}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("七源键序应为卡面序: %v", kinds)
		}
	}
	raw := []Observation{
		{Kind: ObsTaskFailure, EvidenceRef: "task:49", TaskClass: "web", Detail: "eof 提前收尾", Severity: "high"},
		{Kind: ObsTaskSuccess, EvidenceRef: "task:50", TaskClass: "web", Severity: "low"},
		{Kind: ObsToolError, EvidenceRef: "tool_activity:ta-1", TaskClass: "web", Severity: "medium"},
		{Kind: ObsGoalGate, EvidenceRef: "task:51", TaskClass: "api", Severity: "medium"},
		{Kind: ObsEvidenceValidation, EvidenceRef: "finding:f-2", TaskClass: "api", Severity: "high"},
		{Kind: ObsRetest, EvidenceRef: "retest:r-1", TaskClass: "api", Severity: "high"},
		{Kind: ObsCost, EvidenceRef: "llm_usage:lu-9", Severity: "low"},
		{Kind: ObsTaskFailure, EvidenceRef: "task:49", Severity: "high"}, // 重复键去重
	}
	obs, err := CollectObservations(raw)
	if err != nil {
		t.Fatalf("七源归一应成: %v", err)
	}
	if len(obs) != 7 {
		t.Fatalf("去重后应 7 条: %d", len(obs))
	}
	if obs[0].Kind != ObsTaskFailure || obs[6].Kind != ObsCost {
		t.Fatalf("保序: %+v", obs)
	}
	for _, bad := range [][]Observation{
		{{Kind: "human_review", EvidenceRef: "task:1", Severity: "low"}},
		{{Kind: ObsCost, EvidenceRef: "bad:ref", Severity: "low"}},
		{{Kind: ObsCost, EvidenceRef: "task:1", Severity: "extreme"}},
	} {
		if _, err := CollectObservations(bad); err == nil {
			t.Fatalf("越源/坏引用/越严重程度册应拒: %+v", bad)
		}
	}
}

// TestImpactScoring 钉住卡面③：确定性影响评分五因子（频率、任务范围、严重程
// 度、是否可复现、是否影响 confirmed finding）全入账+总分确定性。
func TestImpactScoring(t *testing.T) {
	obs, err := CollectObservations([]Observation{
		{Kind: ObsTaskFailure, EvidenceRef: "task:1", TaskClass: "web", Severity: "high", Reproducible: true, AffectsConfirmedFinding: true},
		{Kind: ObsTaskFailure, EvidenceRef: "task:2", TaskClass: "web", Severity: "low"},
		{Kind: ObsRetest, EvidenceRef: "retest:r-1", TaskClass: "api", Severity: "critical", Reproducible: true},
	})
	if err != nil {
		t.Fatalf("归一应成: %v", err)
	}
	f := ScoreImpact(obs)
	if f.Frequency != 3 {
		t.Fatalf("频率因子=观测条数: %+v", f)
	}
	if f.TaskScope != 2 {
		t.Fatalf("任务范围因子=不同 task class 数: %+v", f)
	}
	if f.SeverityRank != 4 {
		t.Fatalf("严重程度因子=最高秩（critical=4）: %+v", f)
	}
	if !f.Reproducible || !f.AffectsConfirmedFinding {
		t.Fatalf("可复现/confirmed 旗应入账: %+v", f)
	}
	// 总分确定性（权重冻结：频率×1+范围×2+秩×3+可复现×2+confirmed×4）。
	if total := ImpactTotal(f); total != 3+4+12+2+4 {
		t.Fatalf("总分确定性失守: %d", total)
	}
	again := ImpactTotal(ScoreImpact(obs))
	if again != ImpactTotal(f) {
		t.Fatalf("评分应确定性可重算")
	}
	// 空集=零分五因子。
	zero := ScoreImpact(nil)
	if ImpactTotal(zero) != 0 || zero.Frequency != 0 || zero.SeverityRank != 0 {
		t.Fatalf("空集应零分: %+v", zero)
	}
}

// TestPhase2Acceptance 钉住卡面验收句：「候选必须带根因、理由、改动文件、预测
// 任务、风险、base SHA；没有预测项或没有证据支持的候选不进入评测」。
func TestPhase2Acceptance(t *testing.T) {
	// 健康候选（六件套齐）过闸=可进评测。
	m := manifestFixture()
	if err := ValidCandidateManifest(m, 1); err != nil {
		t.Fatalf("六件套齐候选应进评测: %v", err)
	}
	// 没有预测项→不进评测。
	noPredict := manifestFixture()
	noPredict.PredictedFixes = nil
	if err := ValidCandidateManifest(noPredict, 1); err == nil {
		t.Fatalf("没有预测项的候选不进入评测")
	}
	// 没有证据支持（新诊断无 EvidenceRefs）→不进评测。
	noEvid := manifestFixture()
	noEvid.ProblemID = ""
	noEvid.NewProblem = &ProblemDiagnosis{
		Title: "t", RootCause: "r", Category: "c",
		PrimaryComponent: string(ComponentPrompt),
	}
	err := ValidCandidateManifest(noEvid, 1)
	if err == nil || !strings.Contains(err.Error(), "证据支持") {
		t.Fatalf("没有证据支持的候选不进入评测: %v", err)
	}
	// 有证据支持的新诊断→过闸。
	withEvid := noEvid
	withEvid.NewProblem = &ProblemDiagnosis{
		Title: "t", RootCause: "r", Category: "c",
		PrimaryComponent: string(ComponentPrompt),
		EvidenceRefs:     []string{"task:49"},
	}
	if err := ValidCandidateManifest(withEvid, 1); err != nil {
		t.Fatalf("有证据支持的候选应过闸: %v", err)
	}
	if err := ObservationsSelfCheck(); err != nil {
		t.Fatalf("observations 自检: %v", err)
	}
}
