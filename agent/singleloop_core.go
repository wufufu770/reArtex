package agent

// singleloop_core（H-02，0.15.198）—— 单循环会话的精益常驻核心：模型每轮只看
// 个位数工具定义，其余能力走既有渐进披露通道（DeferredInfo/Skill 解锁/H-11 延迟
// 发现），不在常驻面。
//
// 工具名以仓内实际注册为准（卡面「需核实」条款的逐项映射，登记于派发顺序.md
// H-1 现状核对）：
//   卡面 ①文件读 → Read；②搜索 → Grep+Glob（本仓无独立 search 工具）；
//   ③git_status/git_diff → 本仓无此二工具（走 Bash；Bash 本身不在常驻面——
//   卡面名单亦不含，git 只读诉求由卡面③的「亦可合并计 1 个」精神放弃，登记）；
//   ④受守卫文件编辑 → Edit/Write（pathguard 经 policyTool 对每工具生效，见
//   agent/toolpolicy.go——守卫不因瘦身消失）；
//   ⑤skill_lookup → Skill 元工具（norma/skill，加载 skills/*.md 并解锁其 MCP）；
//   ⑥tool_search → H-11 交付物，常驻名额预留 1 席（本批不出现）；
//   ⑦Amber 记忆 → 本仓 agent 工具面无 Amber（server/amber_client.go 默认关）；
//   record_memory/recall_memory 不在 chat 常驻面（差异登记）；
//   ⑧propose_task_escalation → server/orchestration.go 的非执行式 UI 提案卡。
//
// 硬上限：常驻清单 > LeanCoreMaxTools 时 LeanCoreSelfCheck 报错（测试断言 +
// 装配期日志告警），防止「常驻」慢慢膨胀回几十个。新增常驻工具 = 改代码常量 +
// 评审。

import (
	"fmt"
	"log"
	"sync"

	actool "github.com/Autumn-27/norma/tool"
)

// LeanCoreTools 是单循环常驻工具清单（代码常量，写死；排序稳定供测试/日志）。
// H-11（0.15.208）：batch_tools 入列第 8 席——原注释预留的 tool_search 席实际
// 空置（H-09 最终用 norma 自带 SearchExtraTools，未新增常驻元工具），受控批量
// 执行恰好兑现在预留容量内（8=cap，不破上限语义）。
var LeanCoreTools = []string{
	"Edit", "Glob", "Grep", "Read", "Skill", "Write",
	"propose_task_escalation",
	"batch_tools",
}

// LeanCoreMaxTools 是常驻上限硬约束（卡面 6–8；已达满员，再增需改 cap+评审）。
const LeanCoreMaxTools = 8

// leanCoreSelfOnce 保证装配期告警一条只打一次（装配每 turn 都走，别刷屏）。
var leanCoreSelfOnce sync.Once

// LeanCoreSelfCheck 校验常驻清单未超上限（超限 = 「常驻」在悄悄膨胀，测试
// 断言 + 装配期日志告警双通道）。
func LeanCoreSelfCheck() error {
	if len(LeanCoreTools) > LeanCoreMaxTools {
		return fmt.Errorf("单循环常驻工具 %d 个 > 上限 %d：新增常驻工具需改代码常量 + 评审（清单 %v）",
			len(LeanCoreTools), LeanCoreMaxTools, LeanCoreTools)
	}
	return nil
}

// StripToLeanCore 把工具面收敛到精益常驻清单（只保留清单内存在的工具，输入序
// 保持）。mode 非 single_loop 原样返回。渐进披露通道不受影响：deferred 工具
// 名本就不在装配产物里（DeferredInfo/Unlock 语义），Skill 解锁照常工作。
func StripToLeanCore(tools []actool.CoreTool, mode SessionMode) []actool.CoreTool {
	if mode != SessionModeSingleLoop {
		return tools
	}
	leanCoreSelfOnce.Do(func() {
		if err := LeanCoreSelfCheck(); err != nil {
			log.Printf("[singleloop] 自检告警: %v", err)
		}
	})
	keep := make(map[string]bool, len(LeanCoreTools))
	for _, n := range LeanCoreTools {
		keep[n] = true
	}
	out := tools[:0:0]
	for _, t := range tools {
		if keep[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

// LeanCoreCount 返回常驻清单长度（前端 Single Loop · N tools 徽章的 N 的常驻
// 部分；M-03 前端接线时与 deferred 解锁计数共用同一来源——本函数）。
func LeanCoreCount() int { return len(LeanCoreTools) }
