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

// ActiveSchemaTargetMax 是 H-09 活跃工具 schema 硬目标（AUTO-15 复核条款：
// 真正执行工具由 SearchExtraTools 延迟解锁，活跃 schema 维持 < 30）。
const ActiveSchemaTargetMax = 30

// LeanCoreCapabilityGroup 是 AUTO-15（5.5 H-02 精益核心工具调整）八能力组
// 的逐组现状核对行：常驻清单按仓内真实注册名定稿，不新增薄壳，不破 8 席
// 上限；非在常驻面的能力标注其既有通道（宿主/延迟解锁/norma 元工具）。
type LeanCoreCapabilityGroup struct {
	Group        string   // 能力组名（AUTO-15 1..8）
	Resident     []string // 落在 LeanCoreTools 的真实注册名（可空=不占常驻席）
	DeferredNote string   // 其余/真正执行工具的既定通道（延迟解锁/宿主循环/norma 元工具）
}

// LeanCoreCapabilityAudit 是 AUTO-15 八能力组与仓内真实工具名的机器可读
// 核对表（6–8 组；任何常驻名漂移出 LeanCoreTools 或删组即由自检抓住）。
var LeanCoreCapabilityAudit = []LeanCoreCapabilityGroup{
	{Group: "只读观察/文件读取", Resident: []string{"Read"}, DeferredNote: "其余只读观察工具按需延迟解锁"},
	{Group: "搜索/资产与 endpoint 检索", Resident: []string{"Glob", "Grep"}, DeferredNote: "list_assets/list_facts 等领域检索按需解锁"},
	{Group: "Plan DAG 读写（主 agent 计划）", Resident: nil, DeferredNote: "宿主/主循环持有 db.PlanStore（AUTO-14），不占常驻工具席"},
	{Group: "finding/evidence 记录", Resident: nil, DeferredNote: "report_finding/record_fact 等复用既有 ToolSet/延迟解锁，不造薄壳"},
	{Group: "skill_lookup", Resident: []string{"Skill"}, DeferredNote: "norma/skill 元工具按需加载 skills/*.md 并解锁其 MCP"},
	{Group: "tool_search", Resident: nil, DeferredNote: "norma 自带 SearchExtraTools 延迟发现（H-09 决策：不新增常驻元工具）"},
	{Group: "受统一 ActionGate 的写/执行入口", Resident: []string{"Edit", "Write", "batch_tools"}, DeferredNote: "pathguard/SoD/审批全链生效；重型执行工具由 tool_search 延迟解锁"},
	{Group: "任务状态/报告收尾", Resident: []string{"propose_task_escalation"}, DeferredNote: "UI 提案卡常驻；任务收尾综合由主循环 FinalSynthesis（AUTO-14）承担"},
}

// LeanCoreAuditSelfCheck 校验 AUTO-15 精益核心核对表：
//   - 常驻清单未破 LeanCoreMaxTools 且远低于 ActiveSchemaTargetMax（<30）；
//   - 能力组数在卡面 6–8 组区间；
//   - 每组声明的 Resident 工具名必须全部真实存在于 LeanCoreTools（按真实
//     注册名定稿，杜绝纸面工具名）；
//   - 延迟发现通道 SearchExtraToolsName 在位。
func LeanCoreAuditSelfCheck() error {
	if err := LeanCoreSelfCheck(); err != nil {
		return err
	}
	if len(LeanCoreTools) >= ActiveSchemaTargetMax {
		return fmt.Errorf("常驻工具 %d 已达活跃 schema 目标上限 %d", len(LeanCoreTools), ActiveSchemaTargetMax)
	}
	if n := len(LeanCoreCapabilityAudit); n < 6 || n > 8 {
		return fmt.Errorf("核心能力组数 %d 超出 AUTO-15 6–8 组范围", n)
	}
	inCore := make(map[string]bool, len(LeanCoreTools))
	for _, n := range LeanCoreTools {
		inCore[n] = true
	}
	for _, g := range LeanCoreCapabilityAudit {
		if g.Group == "" || g.DeferredNote == "" {
			return fmt.Errorf("能力组行缺 Group 或 DeferredNote: %+v", g)
		}
		for _, r := range g.Resident {
			if !inCore[r] {
				return fmt.Errorf("能力组 %q 声明常驻工具 %q 不在 LeanCoreTools %v", g.Group, r, LeanCoreTools)
			}
		}
	}
	if actool.SearchExtraToolsName == "" {
		return fmt.Errorf("延迟发现通道 SearchExtraTools 未定义")
	}
	return nil
}
