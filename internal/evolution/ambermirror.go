package evolution

import (
	"fmt"
	"strings"
)

// ambermirror（卡 CRSI-20：6.5 I-05 Amber 可选镜像，不当 CRSI 主账本）。
//
// 卡面对账（现状盘点）：Amber 旧面在册且保留零删改——server/amber_client.go
// （跨任务长期记忆客户端）+server/amber_curator.go（curator 面，I-05 卡对齐的
// generalize 晋升条件在册）。本卡交付镜像合同面四条：
//   ① SIM 主事实（候选 diff/预测/评测结果/模型与 harness SHA）保存在 reArtex
//      PostgreSQL=主账本（CRSI-05 关系表已承载）；
//   ② Amber 镜像只写脱敏摘要与可访问的 problem ID（RedactForAmberMirror 闸）；
//   ③ 不把真实目标凭据、原始请求/响应或客户数据送入通用记忆（同闸 fail-closed）；
//   ④ Amber 的 curator 不拥有自动发布 harness 的权限（AmberActionAllowed 闸）；
//   ⑤ Amber 不可用时 CRSI 的 SIM 写入仍以 PostgreSQL 为准（SIMWriteTargets 面）。

// SIMLedgerAuthority 主账本权威面：CRSI SIM 主事实存储=PostgreSQL（CRSI-05）。
const SIMLedgerAuthority = "postgres"

// AmberMirrorRole Amber 角色=可选镜像（不当主账本）。
const AmberMirrorRole = "mirror"

// amberIsPrimaryLedger 编译面钉死：Amber 永不是主账本。恒 false，SelfCheck 钉住。
const amberIsPrimaryLedger = false

// AmberMirrorPayload 是允许进入 Amber 通用记忆的最小镜像单元（脱敏摘要+可访
// 问 problem ID+标识；没有 diff/凭据/原始请求响应/客户数据的容身字段）。
type AmberMirrorPayload struct {
	ProblemKey  string   `json:"problem_key"` // 可访问的 problem ID
	Summary     string   `json:"summary"`     // 脱敏摘要
	Evidences   []string `json:"evidences"`   // 证据引用 id 列表（非原始内容）
	PolicyModel string   `json:"policy_model,omitempty"`
	HarnessSHA  string   `json:"harness_sha,omitempty"`
}

// RedactForAmberMirror 镜像装载闸（卡面②③）：summary 与 evidence 引用面出现
// 任何敏感串（真实目标凭据/原始请求响应/客户数据——由宿主提供敏感清单）即拒
// （fail-closed：机器不猜边界，泄漏风险宁可拒装）。
func RedactForAmberMirror(problemKey, summary string, evidences []string, secrets []string) (AmberMirrorPayload, error) {
	if strings.TrimSpace(problemKey) == "" {
		return AmberMirrorPayload{}, fmt.Errorf("镜像缺可访问 problem ID")
	}
	if strings.TrimSpace(summary) == "" {
		return AmberMirrorPayload{}, fmt.Errorf("镜像缺脱敏摘要")
	}
	contains := func(s string) bool {
		for _, sec := range secrets {
			if sec != "" && strings.Contains(s, sec) {
				return true
			}
		}
		return false
	}
	if contains(summary) {
		return AmberMirrorPayload{}, fmt.Errorf("摘要含敏感串（凭据/原始请求响应/客户数据不得送入通用记忆）")
	}
	for _, e := range evidences {
		if contains(e) {
			return AmberMirrorPayload{}, fmt.Errorf("证据引用含敏感串（不得送入通用记忆）")
		}
	}
	return AmberMirrorPayload{
		ProblemKey: problemKey,
		Summary:    summary,
		Evidences:  append([]string{}, evidences...),
	}, nil
}

// Amber 动作面：curator 只能做镜像类动作，不得发布 harness/晋升候选/回滚 run
// （卡面④「Amber 的 curator 不拥有自动发布 harness 的权限」）。
const (
	AmberActionMirrorSummary = "mirror_summary"
)

// AmberActionAllowed 镜像角色动作闸：只放行 mirror_summary。
func AmberActionAllowed(action string) bool {
	return action == AmberActionMirrorSummary
}

// SIMWritePlan 是一次 SIM 写入计划（卡面⑤）：主写恒为 PostgreSQL；Amber 镜像
// 只在可用时顺带写（best-effort，失败不影响主账本）。
type SIMWritePlan struct {
	Primary       string `json:"primary"`        // 恒 postgres
	MirrorEnabled bool   `json:"mirror_enabled"` // amber 可用才开
}

// SIMWriteTargets 确定性写入计划：Amber 可用与否都不改变主账本。
func SIMWriteTargets(amberAvailable bool) SIMWritePlan {
	return SIMWritePlan{Primary: SIMLedgerAuthority, MirrorEnabled: amberAvailable}
}

// AmberMirrorSelfCheck 机器自检：主账本权威+镜像角色+装载闸 fail-closed+动作
// 闸+写入计划两面。
func AmberMirrorSelfCheck() error {
	if amberIsPrimaryLedger {
		return fmt.Errorf("Amber 不是主账本（SIM 主事实在 PostgreSQL）")
	}
	if SIMLedgerAuthority != "postgres" || AmberMirrorRole != "mirror" {
		return fmt.Errorf("主账本/角色键漂移")
	}
	plan := SIMWriteTargets(false)
	if plan.Primary != "postgres" || plan.MirrorEnabled {
		return fmt.Errorf("Amber 不可用时主写仍须 postgres 且镜像关")
	}
	if plan = SIMWriteTargets(true); plan.Primary != "postgres" || !plan.MirrorEnabled {
		return fmt.Errorf("Amber 可用时镜像开但主写仍 postgres")
	}
	if !AmberActionAllowed(AmberActionMirrorSummary) {
		return fmt.Errorf("镜像摘要动作应放行")
	}
	for _, a := range []string{"publish_harness", "promote_candidate", "rollback_run"} {
		if AmberActionAllowed(a) {
			return fmt.Errorf("curator 不得 %s（自动发布 harness 权限不存在）", a)
		}
	}
	if _, err := RedactForAmberMirror("pk-1", "上下文摘要策略在长任务丢失证据", []string{"ev-1"}, []string{"secret-token"}); err != nil {
		return fmt.Errorf("干净镜像应装载: %v", err)
	}
	if _, err := RedactForAmberMirror("pk-1", "摘要 含secret-token 泄漏", []string{"ev-1"}, []string{"secret-token"}); err == nil {
		return fmt.Errorf("摘要含敏感串应拒")
	}
	if _, err := RedactForAmberMirror("pk-1", "干净摘要", []string{"ev-1", "raw:secret-token"}, []string{"secret-token"}); err == nil {
		return fmt.Errorf("证据引用含敏感串应拒")
	}
	if _, err := RedactForAmberMirror("", "摘要", nil, nil); err == nil {
		return fmt.Errorf("缺 problem ID 应拒")
	}
	return nil
}
