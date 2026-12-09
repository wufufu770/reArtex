package evolution

import (
	"fmt"
	"strings"
)

// phase4（卡 CRSI-31 Phase-4：隔离 worktree、自动晋升、Canary 与回滚）。
//
// 卡面对账（现状盘点）：七工作项多已落各合同面——①独立 worktree 构建评测
// =CRSI-10 WorktreePath/CandidateBranch 路径合同；②selector accepted 才更新
// incumbent=CRSI-25 PromoteGate 双条件闸；③发布不可变 artifact=CRSI-23
// ImmutableArtifact；④低比例 Canary=CRSI-22 MaxCanaryRatio；⑤动态观察窗按
// task class/model version 分层=CRSI-22 CanaryStratum 四维；⑥质量回退/硬安全
// 失败切上一制品=CRSI-22 EvaluateCanaryWindow R1/R3+CRSI-23 PlanRollback；⑦
// Canary 成败追加 SIM=CRSI-13 FinalizeAttemptRecords+CRSI-23 AppendRollbackEvent。
// 本卡落管线胶合不变量+验收链（七步顺序不可跳段；验收五句机器面）。

// WorktreePathPrefix 是候选隔离根（CRSI-10 WorktreePath 同源）。
const WorktreePathPrefix = ".evolution/worktrees/"

// CandidateIsolated 验收句①结构面「kill candidate runner 不影响生产任务」：
// 候选 worktree 必须在隔离根下，且与生产/保护路径零交集（两侧互不为前缀）。
// 候选 runner 的全部可写面=其 worktree；杀掉它只丢候选态，生产面无涉。
func CandidateIsolated(worktree string, productionPaths []string) error {
	w := strings.TrimSpace(worktree)
	if !strings.HasPrefix(w, WorktreePathPrefix) {
		return fmt.Errorf("候选 worktree %q 不在隔离根 %s 下（kill 不影响生产的前提）", w, WorktreePathPrefix)
	}
	if strings.Count(strings.TrimPrefix(w, WorktreePathPrefix), "/") < 2 {
		return fmt.Errorf("worktree 缺 run-id/candidate-id 两级（候选之间不共用目录）: %q", w)
	}
	for _, p := range productionPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(w, p) || strings.HasPrefix(p, w) {
			return fmt.Errorf("worktree %q 与生产路径 %q 交集（隔离失效）", w, p)
		}
	}
	return nil
}

// Phase4Facts 是晋升事实面（各步产物，全部来自既有合同面类型）。
type Phase4Facts struct {
	RunID            string
	CandidateID      string
	Worktree         string
	SelectorAccepted bool
	Artifact         ImmutableArtifact
	CanaryPolicy     CanaryPolicy
	Strata           []CanaryStratum
}

// ApprovePhase4Promotion 管线胶合闸（七步顺序不可跳段）：①worktree 隔离→
// ②PromoteGate（promoter+selector accepted）→③artifact 不可变锚齐→④低比例
// canary 策略→⑤分层观察窗四维齐备（task class/model version 分层）。任一步
// 缺失/越序=拒（跳步不得晋升）。
func ApprovePhase4Promotion(f Phase4Facts) error {
	if err := CandidateIsolated(f.Worktree, nil); err != nil {
		return fmt.Errorf("①隔离 worktree: %w", err)
	}
	if err := PromoteGate(RolePromoter, f.SelectorAccepted); err != nil {
		return fmt.Errorf("②selector accepted 才更新 incumbent: %w", err)
	}
	if err := ValidImmutableArtifact(f.Artifact); err != nil {
		return fmt.Errorf("③发布不可变 artifact: %w", err)
	}
	if err := ValidCanaryPolicy(f.CanaryPolicy); err != nil {
		return fmt.Errorf("④低比例 canary: %w", err)
	}
	for i, s := range f.Strata {
		key := CanaryStratumKey(s)
		if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") || strings.Contains(key, "//") {
			return fmt.Errorf("⑤分层观察窗第 %d 层四维缺员（task class/model version 分层）: %q", i+1, key)
		}
	}
	return nil
}

// Phase4AutoSwitch 验收句②③链（质量回退或硬安全失败时自动切换上一制品）：
// 观察窗序贯结论=rollback ⇒ 必须产出 artifact_switch 计划（无上一制品=fail-
// closed 拒，不得静默降级 git revert 或手改工作目录）；stay/prune 原样透传。
func Phase4AutoSwitch(p CanaryPolicy, strata []CanaryStratum, chain []DeployLink) (CanaryDecision, RollbackPlan, error) {
	d := EvaluateCanaryWindow(p, strata)
	if d.Action != CanaryRollback {
		return d, RollbackPlan{}, nil
	}
	plan, err := PlanRollback(chain, DeployEnvProduction, RollbackArtifactSwitch, d.Reason)
	if err != nil {
		return d, RollbackPlan{}, fmt.Errorf("回滚结论但无上一制品可切换（fail-closed）: %w", err)
	}
	return d, plan, nil
}

// Phase4SelfCheck 机器自检：隔离面两形态+晋升闸五步+自动切换两形态（安全
// 失败/质量回退→artifact_switch）+fail-closed。
func Phase4SelfCheck() error {
	if err := CandidateIsolated(".evolution/worktrees/r-1/c-1/", []string{"server/", "prompts/"}); err != nil {
		return fmt.Errorf("标准 worktree 应隔离: %v", err)
	}
	if err := CandidateIsolated("server/tmp/", []string{"server/"}); err == nil {
		return fmt.Errorf("生产路径下的 worktree 应拒")
	}
	if err := CandidateIsolated(".evolution/worktrees/r-1/", nil); err == nil {
		return fmt.Errorf("缺 candidate 级目录应拒")
	}
	ok := Phase4Facts{
		RunID: "r-1", CandidateID: "c-1", Worktree: ".evolution/worktrees/r-1/c-1/",
		SelectorAccepted: true,
		Artifact:         ImmutableArtifact{Digest: "sha256:a", HarnessSHA: "h1", BuiltFrom: "c-1"},
		CanaryPolicy:     CanaryPolicy{Ratio: 0.05, MinSamples: 30, NoiseBand: 0.02},
		Strata:           []CanaryStratum{{TaskClass: "web", Difficulty: "hard", Depth: "deep", PolicyModel: "glm:m1"}},
	}
	if err := ApprovePhase4Promotion(ok); err != nil {
		return fmt.Errorf("全步齐备应批晋升: %v", err)
	}
	noSel := ok
	noSel.SelectorAccepted = false
	if err := ApprovePhase4Promotion(noSel); err == nil {
		return fmt.Errorf("selector 未 accepted 不得晋升")
	}
	badStrata := ok
	badStrata.Strata = []CanaryStratum{{TaskClass: "web"}}
	if err := ApprovePhase4Promotion(badStrata); err == nil {
		return fmt.Errorf("分层缺维应拒")
	}
	chain := []DeployLink{
		{IncumbentSHA: "h0", CandidateSHA: "c0", DeployedArtifact: "sha256:prev"},
		{IncumbentSHA: "c0", CandidateSHA: "c1", DeployedArtifact: "sha256:cur"},
	}
	pol := CanaryPolicy{Ratio: 0.1, MinSamples: 1, NoiseBand: 0.02}
	// 硬安全失败→立即切上一制品。
	_, plan, err := Phase4AutoSwitch(pol, []CanaryStratum{{Samples: 1, SafetyInvariantFail: true}}, chain)
	if err != nil || plan.Method != RollbackArtifactSwitch || plan.TargetArtifact != "sha256:prev" {
		return fmt.Errorf("安全失败应自动切上一制品: %+v %v", plan, err)
	}
	// 质量回退→切上一制品。
	_, plan, err = Phase4AutoSwitch(pol, []CanaryStratum{{Samples: 5, QualityDelta: -0.5}}, chain)
	if err != nil || plan.TargetArtifact != "sha256:prev" {
		return fmt.Errorf("质量回退应切上一制品: %+v %v", plan, err)
	}
	// fail-closed：无上一制品。
	if _, _, err := Phase4AutoSwitch(pol, []CanaryStratum{{Samples: 1, SafetyInvariantFail: true}}, chain[:1]); err == nil {
		return fmt.Errorf("无上一制品应 fail-closed")
	}
	return nil
}
