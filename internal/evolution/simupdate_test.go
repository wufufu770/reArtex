package evolution

import (
	"testing"
)

// updAttempt 夹具：合法 attempt 本体。
func updAttempt(problemKey string) SIMAttempt {
	return SIMAttempt{
		RunKey:            "run-1",
		HarnessSHA:        "h0",
		ChangedComponents: []string{string(ComponentPrompt)},
		CandidateBranch:   "branches/crsi/pentest/run-1/c-1",
		ProblemKey:        problemKey,
		Rationale:         "修复收尾重复调用",
	}
}

// updRecord 夹具：完整记录束。
func updRecord(problemKey string) AttemptRecord {
	return AttemptRecord{
		Attempt:          updAttempt(problemKey),
		TaskProfiles:     []string{"injection_ssrf_upload_xss_idor", "security_invariants"},
		PolicyModel:      "glm:glm-5.3",
		EvaluatorVersion: "ev-1",
	}
}

// TestFinalizeAttemptStatusMachine 钉住状态机三态+缺原因两拒：采用→deployed；
// 采用+canary 败→rolled_back；不采用→rejected；回滚/拒绝缺原因拒。
func TestFinalizeAttemptStatusMachine(t *testing.T) {
	if st, err := FinalizeAttemptStatus(AttemptResult{Accepted: true}); err != nil || st != SIMAttemptDeployed {
		t.Fatalf("采用应 deployed: %v %v", st, err)
	}
	if st, err := FinalizeAttemptStatus(AttemptResult{Accepted: true, CanaryFailed: true, RollbackReason: "canary 回归超噪声带"}); err != nil || st != SIMAttemptRollback {
		t.Fatalf("canary 失败应 rolled_back: %v %v", st, err)
	}
	if _, err := FinalizeAttemptStatus(AttemptResult{Accepted: true, CanaryFailed: true}); err == nil {
		t.Fatalf("回滚缺具体原因应拒（卡面：记录 rolled_back 和具体回滚原因）")
	}
	if st, err := FinalizeAttemptStatus(AttemptResult{SelectorReason: "噪声带内 no-op"}); err != nil || st != SIMAttemptRejected {
		t.Fatalf("不采用应 rejected: %v %v", st, err)
	}
	if _, err := FinalizeAttemptStatus(AttemptResult{}); err == nil {
		t.Fatalf("拒绝缺 selector 原因应拒")
	}
}

// TestFinalizeAttemptRecordsKeepsLosers 钉住「不可只记录 winner」：数量守恒
// ——winner 与 rejected 全保留、状态逐条落盘；长度不齐拒；缺分层拒。
func TestFinalizeAttemptRecordsKeepsLosers(t *testing.T) {
	recs := []AttemptRecord{updRecord("pk-a"), updRecord("pk-b"), updRecord("pk-c")}
	results := []AttemptResult{
		{Accepted: true},
		{SelectorReason: "scope violation=1（不可交易）"},
		{Accepted: true, CanaryFailed: true, RollbackReason: "holdout 回退越带"},
	}
	out, err := FinalizeAttemptRecords(recs, results)
	if err != nil {
		t.Fatalf("定稿应成立: %v", err)
	}
	if len(out) != len(recs) {
		t.Fatalf("败者也必须保留: %d → %d", len(recs), len(out))
	}
	if out[0].Attempt.DeployState != SIMAttemptDeployed || out[0].Attempt.CanaryResult != "pass" {
		t.Fatalf("winner 应 deployed+canary pass: %+v", out[0])
	}
	if out[1].Attempt.DeployState != SIMAttemptRejected || out[1].Attempt.SelectorReason == "" {
		t.Fatalf("rejected 应保留且带原因: %+v", out[1])
	}
	if out[2].Attempt.DeployState != SIMAttemptRollback || out[2].Attempt.CanaryResult != "fail" || out[2].Attempt.RollbackReason == "" {
		t.Fatalf("canary 败应 rolled_back+fail+原因: %+v", out[2])
	}

	if _, err := FinalizeAttemptRecords(recs[:2], results); err == nil {
		t.Fatalf("记录与结论数量不齐应拒（漏败者=走弯路来源）")
	}

	noProfiles := updRecord("pk-a")
	noProfiles.TaskProfiles = nil
	if _, err := FinalizeAttemptRecords([]AttemptRecord{noProfiles}, []AttemptResult{{Accepted: true}}); err == nil {
		t.Fatalf("缺任务分层应拒（卡面：记录评测样本、任务分层）")
	}

	bogusProfile := updRecord("pk-a")
	bogusProfile.TaskProfiles = []string{"vibe_layer"}
	if _, err := FinalizeAttemptRecords([]AttemptRecord{bogusProfile}, []AttemptResult{{Accepted: true}}); err == nil {
		t.Fatalf("分层不在 CRSI-11 清单应拒")
	}

	noModel := updRecord("pk-a")
	noModel.PolicyModel = ""
	if _, err := FinalizeAttemptRecords([]AttemptRecord{noModel}, []AttemptResult{{Accepted: true}}); err == nil {
		t.Fatalf("缺模型应拒")
	}
}

// TestRefutationDecisionNeverRewrites 钉住推翻三路+旧条目零改写：同键
// append-only；异键重叠→split；异键无重叠→create new；old 根因/状态/签名
// 全程原样（「而不是重写旧历史」）。
func TestRefutationDecisionNeverRewrites(t *testing.T) {
	old := SIMProblem{
		ProblemKey: "pk-old", Title: "收尾重复调用", RootCause: "收尾提示未声明停止条件",
		Category: "efficiency", FirstSeenRound: 2,
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "finish"},
		ComponentTags:    []string{string(ComponentPrompt)},
		Status:           SIMProblemRecurring,
		ModelsSeen:       []string{"glm:glm-5.3"},
	}
	snapshot := old

	if _, _, err := RefutationDecision(old, ProblemDiagnosis{Title: "x"}, ""); err == nil {
		t.Fatalf("推翻缺依据应拒")
	}

	// 同键：签名完全一致 → append-only。
	plan, dec, err := RefutationDecision(old, ProblemDiagnosis{
		Title: "同题复现", RootCause: "同根因", Category: "efficiency",
		PrimaryComponent: string(ComponentPrompt),
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "finish"},
	}, "第 4 轮同签名复现")
	if err != nil || !plan.AppendAttemptOnly || plan.ShouldSplit || plan.ShouldCreateNew {
		t.Fatalf("同键应 append-only: %+v err=%v", plan, err)
	}
	if dec.ExistingProblemKey != "pk-old" || len(dec.MatchEvidence) != 1 {
		t.Fatalf("同键决定应引用既有键+依据: %+v", dec)
	}

	// 异键+共享 kind 键值 → split（保留 lineage）。
	plan, dec, err = RefutationDecision(old, ProblemDiagnosis{
		Title: "收尾子问题", RootCause: "更窄的根因", Category: "efficiency",
		PrimaryComponent: string(ComponentPrompt),
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "plan"},
		FirstSeenRound:   4,
	}, "plan 阶段单独复现，旧根因太宽")
	if err != nil || !plan.ShouldSplit || plan.ShouldCreateNew || !plan.SignatureOverlap {
		t.Fatalf("异键重叠应 split: %+v err=%v", plan, err)
	}
	if dec.NewProblem == nil || dec.NewProblem.ProblemKey == "" {
		t.Fatalf("split 决定应带新子条目")
	}
	if err := ValidSIMProblem(*dec.NewProblem); err != nil {
		t.Fatalf("子条目应过闸: %v", err)
	}

	// 异键+无共享 → create new。
	plan, dec, err = RefutationDecision(old, ProblemDiagnosis{
		Title: "误报率升高", RootCause: "验证编排阈值过松", Category: "quality",
		PrimaryComponent: string(ComponentVerification),
		SymptomSignature: map[string]string{"kind": "false_positive"},
		FirstSeenRound:   4,
	}, "另一类独立问题")
	if err != nil || !plan.ShouldCreateNew || plan.ShouldSplit || plan.SignatureOverlap {
		t.Fatalf("异键无重叠应 create new: %+v err=%v", plan, err)
	}
	if err := ValidMatchDecision(dec); err != nil {
		t.Fatalf("新建决定应过闸: %v", err)
	}

	// 旧条目零改写（任何路径）。
	if old.RootCause != snapshot.RootCause || old.Status != snapshot.Status ||
		old.FirstSeenRound != snapshot.FirstSeenRound || len(old.SymptomSignature) != len(snapshot.SymptomSignature) {
		t.Fatalf("旧条目被改写=%s", "重写旧历史红线")
	}

	// 新诊断不成立（缺根因）拒。
	if _, _, err := RefutationDecision(old, ProblemDiagnosis{
		Title: "t", Category: "quality", PrimaryComponent: string(ComponentContext),
		SymptomSignature: map[string]string{"z": "1"},
	}, "r"); err == nil {
		t.Fatalf("新诊断缺根因应拒")
	}

	if err := SIMUpdateSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
