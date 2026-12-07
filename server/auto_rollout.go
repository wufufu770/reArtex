package server

// AUTO-38（12.3 发布顺序，0.17.43）——rollout 契约面。
//
// 卡面六步是【操作者的部署顺序 runbook】（先安全闸→再 single 无派生→
// 再分类 AUTO→再披露/Skill→最后拓扑派生；每步可用 flag 回滚拓扑，绝不
// 回滚删除安全闸）。本文件把它钉成机器可读合同：
//
//   - AutoRolloutPlan：六步卡面原文顺序冻结，每步载明仓内承载面
//     （carrier——已交付的能力面）与回滚旋钮（rollback——结构面载明
//     「不回滚」，flag 面载明 env 名）。
//   - AutoRolloutSelfCheck：第 6 条不变量的确定性核——删除安全闸恒真
//     （不可回滚）+ specialist 配额下界；纯函数吃显式入参（可测两态），
//     AutoRolloutVerify 用活值（db 两 reader）包一次。
//
// 顺序本身由 runbook 纪律保证（操作者按步执行），仓内钉的是：每一步
// 的承载面存在、旋钮面与第 6 条不变量成立。

import (
	"errors"
	"fmt"

	"github.com/Autumn-27/artex/db"
)

// AutoRolloutStep 是发布顺序的一步（卡面原文顺序）。
type AutoRolloutStep struct {
	Order    int    // 步序（1 起，冻结）
	Name     string // 卡面步骤原文
	Carrier  string // 仓内承载面（已交付能力）
	Rollback string // 回滚旋钮；结构安全面载明「不回滚」
}

// autoRolloutPlan 六步卡面原文（顺序即纪律，不得重排）。
func autoRolloutPlan() []AutoRolloutStep {
	return []AutoRolloutStep{
		{Order: 1, Name: "内部靶场先启用 ActionGate 与 DeleteApproval",
			Carrier:  "internal/actionpolicy.ActionGate+db/delete_approvals 台账（AUTO-24/27/31/34：删除唯一人工入口+digest 回放+12 行矩阵）",
			Rollback: "不回滚——结构安全面，无 flag 可关（ARTEX_DELETE_APPROVAL_REQUIRED 只告警不生效）"},
		{Order: 2, Name: "启用 single 主 agent，但暂时不启用自动派生，先跑 10 个 Golden Eval",
			Carrier:  "resolved_topology='single' 创建即落（AUTO-05/36）+agent/topology_router.go（AUTO-20/43）+golden_suite.go I-08 ≥12 题跑分（AUTO-32 三模式×3 矩阵）",
			Rollback: "ARTEX_AUTO_TOPOLOGY_ENABLED=false（三门派生禁用，全部落 single——12.2 旋钮）"},
		{Order: 3, Name: "开启 difficulty/depth AUTO",
			Carrier:  "server/task_intake.go ⑤ 判定链（AUTO-03 六步+AUTO-08/09 分类器+规则回退）+tasks 九列（AUTO-05）",
			Rollback: "ARTEX_AUTO_EXECUTION_ENABLED=false（intake ⑤ 整步跳过，任务按创建默认档继续——12.2 旋钮）"},
		{Order: 4, Name: "开启渐进披露与 Skill 合并",
			Carrier:  "LeanCoreCapabilityAudit skill_lookup/tool_search 延迟发现（H-09）+skillcheatsheet 速查表（发现≠加载）",
			Rollback: "常驻面收敛=LeanCoreTools 清单治理（非 env 旋钮；披露面默认即是渐进形态）"},
		{Order: 5, Name: "最后开启 Topology Router 和 specialist",
			Carrier:  "agent/topology_router.go+agent.ShouldDelegate 三门（AUTO-16/17/18：客观信号判定+配额 ≤2）+specialist 首批合同",
			Rollback: "ARTEX_AUTO_TOPOLOGY_ENABLED=false（与步 2 同旋钮：派生面整体回 single；ARTEX_MAX_SPECIALISTS 只能下调配额）"},
		{Order: 6, Name: "每一阶段都可通过 feature flag 回滚执行拓扑，不回滚删除安全闸",
			Carrier:  "db/auto_flags.go（12.2 五开关）+本文件 AutoRolloutSelfCheck 不变量核",
			Rollback: "不变量：拓扑旋钮（ARTEX_AUTO_TOPOLOGY_ENABLED/ARTEX_AUTO_EXECUTION_ENABLED）可回滚；删除安全闸恒真不可回滚"},
	}
}

// AutoRolloutSelfCheck 是第 6 条不变量的确定性核：删除安全闸必须恒真
// （approvalRequired=false=结构被破坏，rollout 第 1 步失效）；specialist
// 配额必须有下界（否则步 5 的「最多两个」契约失去意义）。拓扑开关的当前
// 状态不是错误——开与关都是合法 rollout 状态（关=步 2/5 的回滚形态）。
func AutoRolloutSelfCheck(approvalRequired bool, maxSpecialists int) error {
	if !approvalRequired {
		return errors.New("12.3 不变量：删除安全闸不可回滚（DeleteApprovalRequired 恒真，第 1 步失效）")
	}
	if maxSpecialists < 1 {
		return fmt.Errorf("12.3 不变量：specialist 配额无下界（got %d，步 5 契约失效）", maxSpecialists)
	}
	return nil
}

// AutoRolloutVerify 用活值（db 两 reader）核不变量；启动期/运维自查可调。
func AutoRolloutVerify() error {
	return AutoRolloutSelfCheck(db.DeleteApprovalRequired(), db.MaxSpecialistsCap())
}
