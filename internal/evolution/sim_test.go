package evolution

import "testing"

// TestValidSIMProblemFaces 钉住根因条目校验：合格入库/缺关键字段拒/状态越
// 五值拒/关系边越三值拒/轮次为负拒。
func TestValidSIMProblemFaces(t *testing.T) {
	good := SIMProblem{
		ProblemKey:       "pb-001",
		Title:            "侦察阶段重复空转",
		RootCause:        "工具组排序导致重复调用同一枚举工具",
		Category:         "loop_efficiency",
		FirstSeenRound:   3,
		SymptomSignature: map[string]string{"error_type": "redundant_call", "stage": "recon"},
		ComponentTags:    []string{"tool_selection"},
		EvidenceRefs:     []string{"task:41", "eval:trial-7"},
		Status:           SIMProblemOpen,
		Relations:        []SIMProblemLink{{ToProblemKey: "pb-002", Relation: RelationRelated}},
	}
	if err := ValidSIMProblem(good); err != nil {
		t.Fatalf("合格条目应入库: %v", err)
	}
	noKey := good
	noKey.ProblemKey = " "
	if err := ValidSIMProblem(noKey); err == nil {
		t.Fatalf("缺稳定 ID 应拒")
	}
	badStatus := good
	badStatus.Status = "closed"
	if err := ValidSIMProblem(badStatus); err == nil {
		t.Fatalf("状态越五值应拒")
	}
	badRel := good
	badRel.Relations = []SIMProblemLink{{ToProblemKey: "pb-002", Relation: "copies"}}
	if err := ValidSIMProblem(badRel); err == nil {
		t.Fatalf("关系越三值应拒")
	}
	negRound := good
	negRound.FirstSeenRound = -1
	if err := ValidSIMProblem(negRound); err == nil {
		t.Fatalf("轮次为负应拒")
	}
}

// TestValidSIMAttemptFaces 钉住改进尝试校验：合格入库/组件越开放范围拒/
// 成功+失败超样本拒/拒绝缺原因拒/回滚缺原因拒。
func TestValidSIMAttemptFaces(t *testing.T) {
	good := SIMAttempt{
		RunKey:            "run-2026-001",
		HarnessSHA:        "abc123",
		ChangedComponents: []string{"tool_selection", "context"},
		CandidateBranch:   "crsi/run-2026-001/c2",
		ProblemKey:        "pb-001",
		Rationale:         "重排工具组减少侦察期重复调用",
		Outcome:           SIMAttemptOutcome{Predicted: []string{"pb-001"}, Fixed: []string{"pb-001"}, Samples: 20, Successes: 14, Failures: 4},
		SelectorVerdict:   "accepted",
		DeployState:       SIMAttemptDeployed,
	}
	if err := ValidSIMAttempt(good); err != nil {
		t.Fatalf("合格尝试应入库: %v", err)
	}
	outOfScope := good
	outOfScope.ChangedComponents = []string{"guard_policy"}
	if err := ValidSIMAttempt(outOfScope); err == nil {
		t.Fatalf("硬边界组件应拒（CRSI-02 互锁）")
	}
	overCount := good
	overCount.Outcome.Samples = 10
	if err := ValidSIMAttempt(overCount); err == nil {
		t.Fatalf("成功+失败超样本应拒")
	}
	rejectedNoWhy := good
	rejectedNoWhy.DeployState = SIMAttemptRejected
	rejectedNoWhy.SelectorReason = ""
	if err := ValidSIMAttempt(rejectedNoWhy); err == nil {
		t.Fatalf("拒绝缺原因应拒")
	}
	rollbackNoWhy := good
	rollbackNoWhy.DeployState = SIMAttemptRollback
	rollbackNoWhy.RollbackReason = ""
	if err := ValidSIMAttempt(rollbackNoWhy); err == nil {
		t.Fatalf("回滚缺原因应拒")
	}
}

// TestValidSIMContextAndSelfCheck 钉住评测上下文校验（缺 domain/三模型/
// harness 拒；tenant 凭据形态拒=脱敏纪律最小机器面）+枚举自检。
func TestValidSIMContextAndSelfCheck(t *testing.T) {
	good := SIMContext{
		Domain: "pentest-web", TaskDifficulty: "hard", TaskExecutionDepth: "deep",
		PolicyModel: "glm-5.3", ProposerModel: "glm-5.3", SelectorModel: "glm-5.3",
		HarnessSHA: "abc123", SuiteVersion: "suite-2026Q4", HoldoutVersion: "holdout-1",
		TenantRef: "tenant-a",
	}
	if err := ValidSIMContext(good); err != nil {
		t.Fatalf("合格上下文应入库: %v", err)
	}
	noDomain := good
	noDomain.Domain = ""
	if err := ValidSIMContext(noDomain); err == nil {
		t.Fatalf("缺 domain 应拒")
	}
	noModels := good
	noModels.SelectorModel = ""
	if err := ValidSIMContext(noModels); err == nil {
		t.Fatalf("缺 selector 模型应拒")
	}
	creds := good
	creds.TenantRef = "admin:hunter2"
	if err := ValidSIMContext(creds); err == nil {
		t.Fatalf("tenant 凭据形态应拒（脱敏纪律）")
	}
	if err := SIMSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
