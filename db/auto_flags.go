package db

// AUTO-37（12.2 功能开关，0.17.42）——部署级环境开关面。
//
// 卡面五个开关的仓内落法（命名按卡面建议；config 规范=ARTEX_* env 既有
// 惯例，逐次读不缓存——读点都是任务创建/派生判定这类低频面，可测性优先，
// 测试可直接 t.Setenv）：
//
//   ARTEX_AUTO_EXECUTION_ENABLED   默认开。关=intake ⑤ 不做 AUTO 分类与执行
//                                  画像（server/task_intake.go 消费），任务按
//                                  创建默认档继续——12.3 回滚旋钮之一。
//   ARTEX_SINGLE_AGENT_DEFAULT     结构面恒真：新任务默认 single 是创建即落
//                                  列的结构（resolved_topology='single'），
//                                  不是可翻的运行时行为——env 设 false 不
//                                  降低，只告警（不冒充已关）。
//   ARTEX_DELETE_APPROVAL_REQUIRED 结构面恒真：删除闸（ActionGate+DeleteApproval
//                                  台账）从不读本开关，agent/settings 无热改
//                                  接口（AUTO-24/31 台账纪律；卡面原话「安全
//                                  闸门不提供模型可写的 settings 接口」）——
//                                  env 设 false 不降低，只告警。
//   ARTEX_MAX_SPECIALISTS          specialist 硬上限，默认=契约上限
//                                  AutoMaxSpecialists=2；env 只能下调
//                                  （钳 [1,2]），非数字/越界回落契约值并告警。
//                                  agent/subagent_gate.go 派生配额消费。
//   ARTEX_AUTO_TOPOLOGY_ENABLED    默认开。关=三门派生判定整体禁用
//                                  （agent ShouldDelegate 恒不派生）——所有
//                                  新任务落 single，12.3 回滚旋钮。
//
// 两结构面（single 默认/删除审批必确认）在 env 试图关闭时只告警不生效——
// 「开关存在」与「安全面可被 env 关闭」是两回事，后者在本仓结构性禁止。

import (
	"log"
	"os"
	"strconv"
	"strings"
)

// envBool 读布尔 env：未设置/空白=def；ParseBool 失败=告警+def（fail-default
// 与既有 ARTEX_* 惯例一致，坏值不打断启动）。
func envBool(name string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		log.Printf("[auto-flags] %s=%q 不是合法布尔，按默认 %v 处理", name, v, def)
		return def
	}
	return b
}

// AutoExecutionEnabled 报告 AUTO 分类/执行画像是否启用（默认开）。
func AutoExecutionEnabled() bool {
	return envBool("ARTEX_AUTO_EXECUTION_ENABLED", true)
}

// SingleAgentDefault 新任务默认 single——结构面恒真（见文件头）。
func SingleAgentDefault() bool {
	if !envBool("ARTEX_SINGLE_AGENT_DEFAULT", true) {
		log.Printf("[auto-flags] ARTEX_SINGLE_AGENT_DEFAULT=false 不生效：" +
			"新任务默认 single 是创建结构面（resolved_topology='single'），不可 env 关闭")
	}
	return true
}

// DeleteApprovalRequired 删除审批必人工确认——结构面恒真（见文件头）。
func DeleteApprovalRequired() bool {
	if !envBool("ARTEX_DELETE_APPROVAL_REQUIRED", true) {
		log.Printf("[auto-flags] ARTEX_DELETE_APPROVAL_REQUIRED=false 不生效：" +
			"删除闸从不读本开关且无 settings 热改接口（结构安全面）")
	}
	return true
}

// MaxSpecialistsCap specialist 硬上限：env 只能下调，钳 [1, AutoMaxSpecialists]；
// 未设置/非数字=契约值。
func MaxSpecialistsCap() int {
	limit := AutoMaxSpecialists
	if v := strings.TrimSpace(os.Getenv("ARTEX_MAX_SPECIALISTS")); v != "" {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			log.Printf("[auto-flags] ARTEX_MAX_SPECIALISTS=%q 不是数字，按契约 %d 处理", v, AutoMaxSpecialists)
		case n < 1:
			log.Printf("[auto-flags] ARTEX_MAX_SPECIALISTS=%d 越下界，钳到 1", n)
			limit = 1
		case n > AutoMaxSpecialists:
			log.Printf("[auto-flags] ARTEX_MAX_SPECIALISTS=%d 超契约硬上限 %d，钳回 %d（开关只能下调）",
				n, AutoMaxSpecialists, AutoMaxSpecialists)
		default:
			limit = n
		}
	}
	return limit
}

// AutoTopologyEnabled 报告三门派生决策是否启用（默认开；关=全部落 single）。
func AutoTopologyEnabled() bool {
	return envBool("ARTEX_AUTO_TOPOLOGY_ENABLED", true)
}
