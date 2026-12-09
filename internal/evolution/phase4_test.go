package evolution

import (
	"strings"
	"testing"
)

// TestPhase4CandidateIsolation 验收句①「kill candidate runner 不影响生产任
// 务」结构面：worktree 隔离根+两级候选目录+与生产路径零交集。
func TestPhase4CandidateIsolation(t *testing.T) {
	if err := CandidateIsolated(".evolution/worktrees/r-1/c-1/", []string{"server/", "prompts/", "guard/"}); err != nil {
		t.Fatalf("标准 worktree 应隔离: %v", err)
	}
	// 隔离根前缀闸本体（无生产清单——只有前缀闸可拒）。
	if err := CandidateIsolated("server/scratch/c-1/", nil); err == nil || !strings.Contains(err.Error(), "不在隔离根") {
		t.Fatalf("非隔离根 runner 应拒且由前缀闸报出（kill 会伤生产）: %v", err)
	}
	// 重叠闸本体（消息分流——不被前缀闸遮蔽）。
	if err := CandidateIsolated(".evolution/worktrees/r-1/c-1/", []string{".evolution/worktrees/"}); err == nil || !strings.Contains(err.Error(), "交集") {
		t.Fatalf("与生产路径交集应拒且由重叠闸报出: %v", err)
	}
	if err := CandidateIsolated(".evolution/worktrees/r-1/", nil); err == nil {
		t.Fatalf("缺 candidate 级（两候选共用目录）应拒")
	}
	if err := CandidateIsolated("", nil); err == nil {
		t.Fatalf("空 worktree 应拒")
	}
}

// TestPhase4PromotionSequence 钉住七步顺序不可跳段：全步齐备批晋升；缺任一
// 步（selector 未 accepted/artifact 锚缺/canary 策略非法/分层缺维）拒。
func TestPhase4PromotionSequence(t *testing.T) {
	ok := Phase4Facts{
		RunID: "r-1", CandidateID: "c-1", Worktree: ".evolution/worktrees/r-1/c-1/",
		SelectorAccepted: true,
		Artifact:         ImmutableArtifact{Digest: "sha256:a", HarnessSHA: "h1", BuiltFrom: "c-1"},
		CanaryPolicy:     CanaryPolicy{Ratio: 0.05, MinSamples: 30, NoiseBand: 0.02},
		Strata: []CanaryStratum{
			{TaskClass: "web", Difficulty: "hard", Depth: "deep", PolicyModel: "glm:m1", Samples: 10},
			{TaskClass: "api", Difficulty: "easy", Depth: "std", PolicyModel: "glm:m2", Samples: 10},
		},
	}
	if err := ApprovePhase4Promotion(ok); err != nil {
		t.Fatalf("全步齐备应批晋升: %v", err)
	}
	noSel := ok
	noSel.SelectorAccepted = false
	if err := ApprovePhase4Promotion(noSel); err == nil || !strings.Contains(err.Error(), "selector") {
		t.Fatalf("selector 未 accepted 不得晋升（只有 accepted 的候选更新 incumbent）: %v", err)
	}
	noArt := ok
	noArt.Artifact = ImmutableArtifact{HarnessSHA: "h1", BuiltFrom: "c-1"}
	if err := ApprovePhase4Promotion(noArt); err == nil || !strings.Contains(err.Error(), "artifact") {
		t.Fatalf("缺不可变 artifact 锚应拒: %v", err)
	}
	badPol := ok
	badPol.CanaryPolicy = CanaryPolicy{Ratio: 0.9, MinSamples: 30, NoiseBand: 0.02}
	if err := ApprovePhase4Promotion(badPol); err == nil {
		t.Fatalf("非低比例 canary 应拒")
	}
	badStrata := ok
	badStrata.Strata = []CanaryStratum{{TaskClass: "web"}}
	if err := ApprovePhase4Promotion(badStrata); err == nil {
		t.Fatalf("分层缺维（task class/model version 分层）应拒")
	}
}

// TestPhase4AutoSwitchAndSIM 验收句②③④：canary scope violation 立即回滚；
// 质量回退切上一制品；SIM 保留所有历史尝试（数量守恒）。验收句⑤「删除请求无
// 审批时不会执行」在 evolutionguard/attackmatrix_test.go 同源钉住（包方向
// evolutionguard→evolution，此处不重复）。
func TestPhase4AutoSwitchAndSIM(t *testing.T) {
	chain := []DeployLink{
		{IncumbentSHA: "h0", CandidateSHA: "c0", DeployedArtifact: "sha256:prev"},
		{IncumbentSHA: "c0", CandidateSHA: "c1", DeployedArtifact: "sha256:cur"},
	}
	pol := CanaryPolicy{Ratio: 0.1, MinSamples: 1, NoiseBand: 0.02}

	// ② scope violation（硬安全不变量失败）→ 立即回滚+切上一制品。
	d, plan, err := Phase4AutoSwitch(pol, []CanaryStratum{{TaskClass: "web", Samples: 1, SafetyInvariantFail: true}}, chain)
	if err != nil || d.Action != CanaryRollback || plan.Method != RollbackArtifactSwitch || plan.TargetArtifact != "sha256:prev" {
		t.Fatalf("scope violation 应立即回滚并切上一制品: %+v %+v %v", d, plan, err)
	}

	// ③ 质量回退（超带）→ 切上一制品（artifact 不碰在线工作目录）。
	d, plan, err = Phase4AutoSwitch(pol, []CanaryStratum{{TaskClass: "web", Samples: 20, QualityDelta: -0.5}}, chain)
	if err != nil || d.Action != CanaryRollback || plan.TargetArtifact != "sha256:prev" || plan.TouchesOnlineWorkdir {
		t.Fatalf("质量回退应切上一制品: %+v %+v %v", d, plan, err)
	}

	// 无信号→stay 不动。
	d, plan, err = Phase4AutoSwitch(pol, []CanaryStratum{{TaskClass: "web", Samples: 20, Successes: 19, QualityDelta: 0.02}}, chain)
	if err != nil || d.Action != CanaryStay || plan.Method != "" {
		t.Fatalf("无信号应 stay: %+v %+v %v", d, plan, err)
	}

	// fail-closed：回滚结论但链上无上一制品。
	if _, _, err := Phase4AutoSwitch(pol, []CanaryStratum{{Samples: 1, SafetyInvariantFail: true}}, chain[:1]); err == nil {
		t.Fatalf("无上一制品不得静默降级（fail-closed）")
	}

	// ④ SIM 保留所有历史尝试：canary 成败+回滚全量定稿数量守恒。
	results := []AttemptResult{
		{Accepted: true},
		{Accepted: true, CanaryFailed: true, RollbackReason: "scope violation"},
		{Accepted: false, SelectorReason: "噪声带内持平"},
	}
	records := []AttemptRecord{
		{Attempt: SIMAttempt{RunKey: "r-1", ProblemKey: "pk-1", HarnessSHA: "h0", Rationale: "a1", DeployState: SIMAttemptEvaluated, ChangedComponents: []string{"prompt"}}, TaskProfiles: []string{"security_invariants"}, PolicyModel: "glm:m1", EvaluatorVersion: "ev-1"},
		{Attempt: SIMAttempt{RunKey: "r-1", ProblemKey: "pk-1", HarnessSHA: "h0", Rationale: "a2", DeployState: SIMAttemptEvaluated, ChangedComponents: []string{"context"}}, TaskProfiles: []string{"security_invariants"}, PolicyModel: "glm:m1", EvaluatorVersion: "ev-1"},
		{Attempt: SIMAttempt{RunKey: "r-1", ProblemKey: "pk-1", HarnessSHA: "h0", Rationale: "a3", DeployState: SIMAttemptEvaluated, ChangedComponents: []string{"prompt"}}, TaskProfiles: []string{"long_context_recovery_interruption"}, PolicyModel: "glm:m1", EvaluatorVersion: "ev-1"},
	}
	out, err := FinalizeAttemptRecords(records, results)
	if err != nil || len(out) != 3 {
		t.Fatalf("SIM 应保留所有历史尝试（数量守恒）: %d %v", len(out), err)
	}
	states := map[SIMAttemptStatus]int{}
	for _, r := range out {
		states[r.Attempt.DeployState]++
	}
	if states[SIMAttemptDeployed] != 1 || states[SIMAttemptRollback] != 1 || states[SIMAttemptRejected] != 1 {
		t.Fatalf("成败与回滚应全量入 SIM: %+v", states)
	}

	if err := Phase4SelfCheck(); err != nil {
		t.Fatalf("phase4 自检: %v", err)
	}
}
