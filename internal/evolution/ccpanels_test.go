package evolution

import (
	"strings"
	"testing"
)

// TestCCPanelsSIMAssemble 钉住卡③④装配面：Problem Explorer 频率=attempts 全
// 量不截断+组件并集去重+task class+上次结果；Attempt Timeline 一项一条含预测/
// fixed/missed/regressed/成本/selector 理由。
func TestCCPanelsSIMAssemble(t *testing.T) {
	p := SIMProblem{ProblemKey: "pk-1", RootCause: "工具合同使调用失败", TaskDistribution: "web_api"}
	attempts := []SIMAttempt{
		{FinalCommit: "c-1", ChangedComponents: []string{"server/context.go"}, DeployState: SIMAttemptDeployed,
			Outcome: SIMAttemptOutcome{Predicted: []string{"t-1", "t-2"}, Fixed: []string{"t-1"}, Missed: []string{"t-2"}},
			Cost:    SIMAttemptCost{Tokens: 1200, ModelCostUSD: 0.4}},
		{FinalCommit: "c-2", ChangedComponents: []string{"agent/prompt.go", "server/context.go"}, DeployState: SIMAttemptRejected,
			SelectorReason: "硬条件不干净", Cost: SIMAttemptCost{Tokens: 800}},
		{FinalCommit: "c-3", ChangedComponents: []string{"agent/prompt.go"}, DeployState: SIMAttemptRollback},
	}
	ex := AssembleProblemExplorer(p, attempts)
	if ex.ProblemKey != "pk-1" || ex.RootCause != "工具合同使调用失败" {
		t.Fatalf("卡③ 根因面: %+v", ex)
	}
	if ex.RepeatCount != 3 {
		t.Fatalf("重复频率应=attempts 全量不截断: %d", ex.RepeatCount)
	}
	if len(ex.Components) != 2 || ex.Components[0] != "server/context.go" {
		t.Fatalf("组件并集应去重保序: %v", ex.Components)
	}
	if ex.TaskClass != "web_api" {
		t.Fatalf("关联 task class: %q", ex.TaskClass)
	}
	if ex.LastResult != SIMAttemptRollback {
		t.Fatalf("上次结果应为最近 attempt 状态: %q", ex.LastResult)
	}
	tl := AssembleAttemptTimeline(attempts)
	if len(tl) != 3 {
		t.Fatalf("时间线一项一条: %d", len(tl))
	}
	if tl[0].Commit != "c-1" || len(tl[0].Predicted) != 2 || tl[0].Fixed[0] != "t-1" || tl[0].Missed[0] != "t-2" {
		t.Fatalf("卡④ 首条: %+v", tl[0])
	}
	if tl[0].CostTokens != 1200 || tl[0].CostUSD != 0.4 {
		t.Fatalf("成本面应随行: %+v", tl[0])
	}
	if tl[1].SelectorReason != "硬条件不干净" {
		t.Fatalf("selector 理由应随行: %+v", tl[1])
	}
}

// TestCCPanelsTransferCanary 钉住卡⑥⑦装配面：transfer 矩阵 verdict 翻译；canary
// 样本合计+置信区间+分层+回滚事件。
func TestCCPanelsTransferCanary(t *testing.T) {
	tr := AssembleTransferMatrix("h-9", []ModelTransferRecord{
		{BaselineModel: "glm:m1", CandidateModel: "glm:m2", BaselineScore: 0.8, CandidateScore: 0.76},
		{BaselineModel: "glm:m1", CandidateModel: "glm:m3", BaselineScore: 0.8, CandidateScore: 0.6},
	}, 0.9)
	if tr.HarnessSHA != "h-9" || len(tr.Rows) != 2 {
		t.Fatalf("卡⑥ 形态: %+v", tr)
	}
	if tr.Rows[0].Verdict != "compatible" || tr.Rows[1].Verdict != "regressed" {
		t.Fatalf("verdict 翻译: %+v", tr.Rows)
	}
	if tr.Rows[0].FromEnv != "glm:m1" || tr.Rows[0].ToEnv != "glm:m2" {
		t.Fatalf("旧→新模型维度: %+v", tr.Rows[0])
	}
	cr := AssembleCanaryRollback([]CanaryStratum{
		{TaskClass: "injection", Samples: 100, Successes: 90},
		{TaskClass: "auth", Samples: 100, Successes: 95},
	}, []RollbackEvent{{RunKey: "r-1", AttemptKey: "a-9", Reason: "canary 败：质量下降", AuditRef: "ar-1"}})
	if cr.Samples != 200 {
		t.Fatalf("样本数应分层合计: %d", cr.Samples)
	}
	if cr.ConfidenceLow >= cr.ConfidenceHigh {
		t.Fatalf("置信区间应有序: [%v,%v]", cr.ConfidenceLow, cr.ConfidenceHigh)
	}
	if len(cr.Strata) != 2 || len(cr.RollbackEvents) != 1 {
		t.Fatalf("分层表现+回滚事件: %+v", cr)
	}
	empty := AssembleCanaryRollback(nil, nil)
	if empty.Samples != 0 || empty.ConfidenceLow != 0 || empty.ConfidenceHigh != 1 {
		t.Fatalf("n=0 区间应 [0,1] 不虚构精度: %+v", empty)
	}
}

// TestCCInteractionSemantics 钉住卡面尾段逐字：常规演化不需人工逐条批准；界面
// 观察/停止/审计；真正删除仍走 DeleteApproval（删除清单非空必审批）。
func TestCCInteractionSemantics(t *testing.T) {
	want := CCRSIInteractionOf()
	if !want.RoutineApprovalNotRequired || !want.ObserveStopAuditOnly || !want.DeleteRequiresApproval {
		t.Fatalf("交互三旗固定形态: %+v", want)
	}
	sec := CCRSISection{
		Run:         RunPanel{Stage: RunCanary, RoundNo: 3, Budget: 2, CandidateCount: 4},
		Candidate:   CandidateDiffPanel{DeleteList: []string{"prompts/old.md"}},
		Interaction: want,
	}
	if err := ValidateCCRSISection(sec); err != nil {
		t.Fatalf("合法整面应过: %v", err)
	}
	// 删除清单非空+免审批=拒，且错误须由删除审批闸报出（消息分流=不被形状检查兜住）。
	bad := sec
	bad.Interaction.DeleteRequiresApproval = false
	if err := ValidateCCRSISection(bad); err == nil || !strings.Contains(err.Error(), "删除审批") {
		t.Fatalf("删除清单非空不得免审批且须由删除审批闸报出: %v", err)
	}
	// 空删除清单+三旗漂移=形状闸报出（分流对照）。
	shape := CCRSISection{Run: RunPanel{Stage: RunSelecting}, Interaction: CCRSIInteraction{RoutineApprovalNotRequired: true, ObserveStopAuditOnly: true, DeleteRequiresApproval: false}}
	if err := ValidateCCRSISection(shape); err == nil || !strings.Contains(err.Error(), "三旗") {
		t.Fatalf("三旗形态漂移应由形状闸报出: %v", err)
	}
	// 空删除清单+三旗合法仍过（观察面常态）。
	ok := CCRSISection{Run: RunPanel{Stage: RunSelecting}, Interaction: want}
	if err := ValidateCCRSISection(ok); err != nil {
		t.Fatalf("观察面常态应过: %v", err)
	}
	// 阶段七值闸。
	badStage := CCRSISection{Run: RunPanel{Stage: "flying"}, Interaction: want}
	if err := ValidateCCRSISection(badStage); err == nil {
		t.Fatalf("越七值阶段应拒")
	}
	if err := CCPanelsSelfCheck(); err != nil {
		t.Fatalf("cc panels 自检: %v", err)
	}
}
