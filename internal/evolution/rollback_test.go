package evolution

import (
	"testing"
)

// TestImmutableArtifactChain 钉住卡面①②：promoted harness 不可变制品
// digest 必填；部署链 incumbent_sha → candidate_sha → deployed_artifact 三元
// 组齐备（对齐 CRSI-05 evolution_attempts 列）。
func TestImmutableArtifactChain(t *testing.T) {
	art := ImmutableArtifact{Digest: "sha256:aaa", HarnessSHA: "h-9", BuiltFrom: "c-9"}
	if err := ValidImmutableArtifact(art); err != nil {
		t.Fatalf("完整制品应过: %v", err)
	}
	if err := ValidImmutableArtifact(ImmutableArtifact{Digest: "  ", HarnessSHA: "h-9", BuiltFrom: "c-9"}); err == nil {
		t.Fatalf("空 digest 应拒（不可变性锚缺失）")
	}
	if err := ValidImmutableArtifact(ImmutableArtifact{Digest: "sha256:aaa", BuiltFrom: "c-9"}); err == nil {
		t.Fatalf("缺 harness SHA 应拒")
	}
	if err := ValidImmutableArtifact(ImmutableArtifact{Digest: "sha256:aaa", HarnessSHA: "h-9"}); err == nil {
		t.Fatalf("缺构建来源应拒")
	}
	l := DeployLink{IncumbentSHA: "h-8", CandidateSHA: "c-8", DeployedArtifact: "sha256:bbb"}
	if err := ValidDeployLink(l); err != nil {
		t.Fatalf("完整链环应过: %v", err)
	}
	if err := ValidDeployLink(DeployLink{IncumbentSHA: "h-8", CandidateSHA: "c-8"}); err == nil {
		t.Fatalf("缺 deployed artifact 应拒")
	}
}

// TestRollbackMethodGate 钉住卡面③④：回滚优先切换不可变制品；git revert 仅
// 开发环境；正式部署拒 git revert；无上一版制品 fail-closed（不直接操作在线工
// 作目录）。
func TestRollbackMethodGate(t *testing.T) {
	chain := []DeployLink{
		{IncumbentSHA: "h-1", CandidateSHA: "c-1", DeployedArtifact: "sha256:old"},
		{IncumbentSHA: "c-1", CandidateSHA: "c-2", DeployedArtifact: "sha256:cur"},
	}
	// ③ canary 失败→部署上一版制品（任何环境）。
	for _, env := range []string{DeployEnvDev, DeployEnvProduction} {
		p, err := PlanRollback(chain, env, RollbackArtifactSwitch, "canary 败：质量下降")
		if err != nil {
			t.Fatalf("artifact_switch 在 %s 应可用: %v", env, err)
		}
		if p.TargetArtifact != "sha256:old" || p.FromArtifact != "sha256:cur" {
			t.Fatalf("应切上一版制品 old←cur: %+v", p)
		}
		if p.TouchesOnlineWorkdir {
			t.Fatalf("artifact_switch 不得直接操作在线工作目录: %+v", p)
		}
		if p.Reason == "" {
			t.Fatalf("回滚计划应载原因: %+v", p)
		}
	}
	// ④ git revert 仅 dev。
	if _, err := PlanRollback(chain, DeployEnvDev, RollbackGitRevert, "canary 败"); err != nil {
		t.Fatalf("开发环境 git revert 应可用: %v", err)
	}
	if _, err := PlanRollback(chain, DeployEnvProduction, RollbackGitRevert, "canary 败"); err == nil {
		t.Fatalf("正式部署不得 git revert（只有开发环境才可用）")
	}
	// 无上一版制品 fail-closed。
	if _, err := PlanRollback(chain[:1], DeployEnvProduction, RollbackArtifactSwitch, "canary 败"); err == nil {
		t.Fatalf("无上一版制品应拒（不得直接操作在线工作目录）")
	}
	// 空链/坏环/越注册表方法/越注册表环境。
	if _, err := PlanRollback(nil, DeployEnvProduction, RollbackArtifactSwitch, "r"); err == nil {
		t.Fatalf("空链应拒")
	}
	if _, err := PlanRollback([]DeployLink{{IncumbentSHA: "h", CandidateSHA: "c"}}, DeployEnvProduction, RollbackArtifactSwitch, "r"); err == nil {
		t.Fatalf("坏环应拒")
	}
	if _, err := PlanRollback(chain, DeployEnvProduction, "force_push", "r"); err == nil {
		t.Fatalf("越注册表方法应拒")
	}
	if _, err := PlanRollback(chain, "staging", RollbackArtifactSwitch, "r"); err == nil {
		t.Fatalf("越注册表环境应拒")
	}
	if PreferredRollbackMethod() != RollbackArtifactSwitch {
		t.Fatalf("回滚应优先切换不可变制品")
	}
}

// TestRollbackEventHistory 钉住卡面⑤：回滚事件写审计链+SIM attempt 留痕；
// append-only 不抹掉候选 history；缺锚事件拒。
func TestRollbackEventHistory(t *testing.T) {
	history := []RollbackEvent{
		{RunKey: "r-1", AttemptKey: "a-1", Method: RollbackArtifactSwitch, Reason: "旧回滚", AuditRef: "ar-1"},
	}
	ev := RollbackEvent{RunKey: "r-2", AttemptKey: "a-2", Method: RollbackArtifactSwitch, Reason: "canary 败", FromArtifact: "sha256:cur", TargetArtifact: "sha256:old", AuditRef: "ar-2"}
	out, err := AppendRollbackEvent(history, ev)
	if err != nil {
		t.Fatalf("合法事件应入史: %v", err)
	}
	if len(out) != 2 || out[0].RunKey != "r-1" || out[1].RunKey != "r-2" {
		t.Fatalf("append-only 顺序应保: %+v", out)
	}
	if len(history) != 1 || history[0].RunKey != "r-1" {
		t.Fatalf("输入历史被改写（不抹掉候选 history）")
	}
	for _, bad := range []RollbackEvent{
		{AttemptKey: "a-3", Reason: "x", AuditRef: "ar-3"},
		{RunKey: "r-3", Reason: "x", AuditRef: "ar-3"},
		{RunKey: "r-3", AttemptKey: "a-3", AuditRef: "ar-3"},
		{RunKey: "r-3", AttemptKey: "a-3", Reason: "x"},
	} {
		if _, err := AppendRollbackEvent(history, bad); err == nil {
			t.Fatalf("缺锚事件应拒: %+v", bad)
		}
	}
	if err := RollbackSelfCheck(); err != nil {
		t.Fatalf("rollback 自检: %v", err)
	}
}
