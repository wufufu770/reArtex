package evolution

import (
	"fmt"
	"strings"
)

// rollback（卡 CRSI-23：7.2 回滚优先切换不可变制品，不直接操作在线工作目录）。
//
// 卡面对账（现状盘点）：老 D-15 回滚面 server/rsi_watchdog.go（git revert 执行
// 器+「部署形态=纯 git 工作树」假设，头部已自述「容器/制品形态不在本阶段假设」）
// 保留零删改——本卡把制品形态的回滚合同面补上（卡面五条逐条机器化）：
//   ① 每次 promoted harness 生成不可变 artifact/image digest（ImmutableArtifact）；
//   ② 保存 incumbent_sha → candidate_sha → deployed_artifact（DeployLink 链，
//      对应 CRSI-05 evolution_attempts base_sha/candidate_sha/deployed_artifact 列）；
//   ③ Canary 失败时部署上一版制品（PlanRollback artifact_switch）；
//   ④ 只有开发环境才可用 git revert（方法闸）；
//   ⑤ 回滚事件写审计链和 SIM attempt，不抹掉候选 history（AppendRollbackEvent
//      append-only——SIM 语义 CRSI-13「不可只记录 winner」同源）。

// DeployEnv 部署环境两值（卡面④「只有开发环境才可用 git revert」）。
const (
	DeployEnvDev        = "dev"
	DeployEnvProduction = "production"
)

// ValidDeployEnv 环境键在册。
func ValidDeployEnv(env string) bool {
	return env == DeployEnvDev || env == DeployEnvProduction
}

// ImmutableArtifact 是 promoted harness 的不可变制品（卡面①：artifact/image
// digest）。Digest 必填（不可变性锚）；HarnessSHA/BuiltFrom 追溯三元组。
type ImmutableArtifact struct {
	Digest     string `json:"digest"`      // artifact/image digest（不可变锚）
	HarnessSHA string `json:"harness_sha"` // promoted harness SHA
	BuiltFrom  string `json:"built_from"`  // candidate_sha（构建来源）
}

// ValidImmutableArtifact：digest 必填（空 digest=可变/不可追溯拒）。
func ValidImmutableArtifact(a ImmutableArtifact) error {
	if strings.TrimSpace(a.Digest) == "" {
		return fmt.Errorf("不可变制品必须带 digest（不可变性锚）")
	}
	if strings.TrimSpace(a.HarnessSHA) == "" || strings.TrimSpace(a.BuiltFrom) == "" {
		return fmt.Errorf("制品追溯元组缺 harness SHA 或构建来源")
	}
	return nil
}

// DeployLink 是部署链一环（卡面②逐字：incumbent_sha → candidate_sha →
// deployed_artifact）。
type DeployLink struct {
	IncumbentSHA     string `json:"incumbent_sha"`
	CandidateSHA     string `json:"candidate_sha"`
	DeployedArtifact string `json:"deployed_artifact"` // ImmutableArtifact.Digest
}

// ValidDeployLink：三元组齐备。
func ValidDeployLink(l DeployLink) error {
	if strings.TrimSpace(l.IncumbentSHA) == "" || strings.TrimSpace(l.CandidateSHA) == "" || strings.TrimSpace(l.DeployedArtifact) == "" {
		return fmt.Errorf("部署链三元组缺员: incumbent=%q candidate=%q artifact=%q", l.IncumbentSHA, l.CandidateSHA, l.DeployedArtifact)
	}
	return nil
}

// RollbackMethod 两值（卡面③④）：artifact_switch=回滚优先手段；git_revert=仅
// 开发环境可用。
const (
	RollbackArtifactSwitch = "artifact_switch"
	RollbackGitRevert      = "git_revert"
)

// RollbackPlan 是一次回滚计划（卡面③④⑤机器面）。TouchesOnlineWorkdir 钉死
// 「不直接操作在线工作目录」：artifact_switch 恒 false；git_revert 只在 dev
// 形态成立（该形态部署=纯 git 工作树，revert 即切版本，非在线手改）。
type RollbackPlan struct {
	Method               string `json:"method"`
	TargetArtifact       string `json:"target_artifact"` // 切换目标（上一版制品 digest；git_revert 时为空）
	FromArtifact         string `json:"from_artifact"`   // 回滚前制品
	Env                  string `json:"env"`
	Reason               string `json:"reason"`
	TouchesOnlineWorkdir bool   `json:"touches_online_workdir"` // artifact_switch 恒 false
}

// PlanRollback 回滚计划（卡面③：canary 失败时部署上一版制品）：
//   - chain 最后一环=当前失败部署；回滚目标=上一环的 deployed_artifact（上一版
//     制品）；无上一环=fail-closed 拒（不得手改在线工作目录充数）；
//   - method=artifact_switch：任何环境可用；
//   - method=git_revert：仅 env=dev（卡面④「只有开发环境才可用」），正式部署拒。
func PlanRollback(chain []DeployLink, env, method, reason string) (RollbackPlan, error) {
	if !ValidDeployEnv(env) {
		return RollbackPlan{}, fmt.Errorf("环境 %q 不在册", env)
	}
	if len(chain) == 0 {
		return RollbackPlan{}, fmt.Errorf("空部署链无可回滚目标（不得回退到在线工作目录手改）")
	}
	if err := ValidDeployLink(chain[len(chain)-1]); err != nil {
		return RollbackPlan{}, fmt.Errorf("当前部署链环损坏: %w", err)
	}
	current := chain[len(chain)-1]
	switch method {
	case RollbackArtifactSwitch:
		if len(chain) < 2 {
			return RollbackPlan{}, fmt.Errorf("无上一版制品可切换（不得直接操作在线工作目录）")
		}
		prev := chain[len(chain)-2]
		if err := ValidDeployLink(prev); err != nil {
			return RollbackPlan{}, fmt.Errorf("上一版链环损坏: %w", err)
		}
		return RollbackPlan{
			Method:               RollbackArtifactSwitch,
			TargetArtifact:       prev.DeployedArtifact,
			FromArtifact:         current.DeployedArtifact,
			Env:                  env,
			Reason:               reason,
			TouchesOnlineWorkdir: false,
		}, nil
	case RollbackGitRevert:
		if env != DeployEnvDev {
			return RollbackPlan{}, fmt.Errorf("git revert 仅开发环境可用（正式部署回滚=切换不可变制品）: env=%s", env)
		}
		return RollbackPlan{
			Method:               RollbackGitRevert,
			FromArtifact:         current.DeployedArtifact,
			Env:                  env,
			Reason:               reason,
			TouchesOnlineWorkdir: true, // dev 形态部署=纯 git 工作树，revert 即切版本
		}, nil
	default:
		return RollbackPlan{}, fmt.Errorf("回滚方法 %q 不在册", method)
	}
}

// PreferredRollbackMethod 卡面「回滚优先切换不可变制品」：任何环境首选
// artifact_switch。
func PreferredRollbackMethod() string { return RollbackArtifactSwitch }

// RollbackEvent 是一次回滚事件（卡面⑤：写审计链和 SIM attempt，不抹掉候选
// history）。
type RollbackEvent struct {
	RunKey         string `json:"run_key"`
	AttemptKey     string `json:"attempt_key"` // SIM attempt 关联（CRSI-13 rolled_back）
	Method         string `json:"method"`
	Reason         string `json:"reason"`
	FromArtifact   string `json:"from_artifact"`
	TargetArtifact string `json:"target_artifact"`
	AuditRef       string `json:"audit_ref"` // 审计链引用
}

// AppendRollbackEvent 回滚事件入史（append-only）：返回新历史，不改写输入——
// 「不抹掉候选 history」机器面（CRSI-13 旧条目零改写同源）。
func AppendRollbackEvent(history []RollbackEvent, ev RollbackEvent) ([]RollbackEvent, error) {
	if strings.TrimSpace(ev.RunKey) == "" || strings.TrimSpace(ev.AttemptKey) == "" {
		return history, fmt.Errorf("回滚事件缺 run/attempt 归属（SIM attempt 留痕锚）")
	}
	if strings.TrimSpace(ev.Reason) == "" {
		return history, fmt.Errorf("回滚事件缺原因（审计链必载）")
	}
	if strings.TrimSpace(ev.AuditRef) == "" {
		return history, fmt.Errorf("回滚事件缺审计链引用")
	}
	out := make([]RollbackEvent, 0, len(history)+1)
	out = append(out, history...)
	out = append(out, ev)
	return out, nil
}

// RollbackSelfCheck 机器自检：制品锚/链三元组/方法闸两形态/无上一版 fail-
// closed/优先方法/事件 append-only 不抹历史。
func RollbackSelfCheck() error {
	art := ImmutableArtifact{Digest: "sha256:abc", HarnessSHA: "h1", BuiltFrom: "c1"}
	if err := ValidImmutableArtifact(art); err != nil {
		return fmt.Errorf("完整制品应过: %v", err)
	}
	if err := ValidImmutableArtifact(ImmutableArtifact{Digest: "", HarnessSHA: "h1", BuiltFrom: "c1"}); err == nil {
		return fmt.Errorf("空 digest 应拒")
	}
	chain := []DeployLink{
		{IncumbentSHA: "h0", CandidateSHA: "c0", DeployedArtifact: "sha256:prev"},
		{IncumbentSHA: "c0", CandidateSHA: "c1", DeployedArtifact: "sha256:cur"},
	}
	p, err := PlanRollback(chain, DeployEnvProduction, RollbackArtifactSwitch, "canary 败")
	if err != nil || p.TargetArtifact != "sha256:prev" || p.TouchesOnlineWorkdir {
		return fmt.Errorf("正式部署应切上一版制品: %+v %v", p, err)
	}
	if _, err := PlanRollback(chain, DeployEnvProduction, RollbackGitRevert, "canary 败"); err == nil {
		return fmt.Errorf("正式部署不得 git revert")
	}
	if _, err := PlanRollback(chain, DeployEnvDev, RollbackGitRevert, "canary 败"); err != nil {
		return fmt.Errorf("开发环境 git revert 应可用: %v", err)
	}
	if _, err := PlanRollback(chain[:1], DeployEnvProduction, RollbackArtifactSwitch, "canary 败"); err == nil {
		return fmt.Errorf("无上一版制品应拒（不得手改在线工作目录）")
	}
	if PreferredRollbackMethod() != RollbackArtifactSwitch {
		return fmt.Errorf("回滚应优先切换不可变制品")
	}
	history := []RollbackEvent{{RunKey: "r0", AttemptKey: "a0", Reason: "旧", AuditRef: "ar-0"}}
	ev := RollbackEvent{RunKey: "r1", AttemptKey: "a1", Method: RollbackArtifactSwitch, Reason: "canary 败", AuditRef: "ar-1"}
	out, err := AppendRollbackEvent(history, ev)
	if err != nil || len(out) != 2 {
		return fmt.Errorf("事件应入史: %v", err)
	}
	if len(history) != 1 || history[0].RunKey != "r0" {
		return fmt.Errorf("输入历史被改写（不抹掉候选 history）")
	}
	return nil
}
