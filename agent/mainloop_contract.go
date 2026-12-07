package agent

import (
	"fmt"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// MainPentestAgent 目标设计契约（任务包 reartex-agent-task-pack-v1 §5.1 /
// 卡 AUTO-11）。
//
// 目标形态：一个 MainPentestAgent 用一个主模型、一个主上下文、一个持续
// 工具循环完成任务——自己负责以下八项，不再有常驻 planner/worker 集群
// （主循环骨架本身随 AUTO-14 落地；本卡把「循环必须满足什么」钉成机器
// 可查的契约，锚点缺席 = 契约测试红，防止支柱被悄悄拆掉）：
//
//	① 理解目标与 scope —— 任务 goal/description/scope_configured（H1 面），
//	   scope 缺失是 AUTO 判定的唯一停止前置（db/auto_decision.go 第 5 步）。
//	② 制定任务计划并写入 Plan DAG —— db.PlanStore / db.Plan(explorationID)
//	   （D-02 权威计划存储，可恢复/可审计/并发控制）。
//	③ skill_lookup 按需加载领域 Skill —— 常驻元工具 Skill（norma/skill，
//	   LeanCoreTools 第 5 席）。
//	④ tool_search 按需解锁 MCP/工具组 —— norma SearchExtraTools + 渐进披露
//	   面（agent/deferred.go；H-09 决策：不新增常驻元工具，用 norma 自带）。
//	⑤ 批量执行互不冲突的工具调用 —— batch_tools（H-11，LeanCoreTools 第
//	   8 席；批内每步完整过确定性闸链，不绕 harness）。
//	⑥ 根据工具原始结果更新计划 —— 计划读写能力保留在 planner.go（AUTO-12
//	   插入点表：逐步收敛为主 agent 更新计划节点，不再有独立 planner 回合）。
//	⑦ 组织 finding、证据、复测和报告 —— toolcatalog（record/verdict 族）+
//	   db findings/evidence/finding_retests（record_finding_retest_result）。
//	⑧ 预算、目标和证据闸门满足后收尾 —— agent/budget.go（H-05 IntentBudget
//	   /BudgetRunner.Frozen 100% 冻结新工具）+ db.UnmetGoalsByTask（收尾闸
//	   未达成目标）+ compact.go（H-07 长任务压缩）。
//
// 能力不削减三条款（卡面原文，契约测试钉住）：
//   - 单 agent 模式保留原有工具与 Skill 能力，只改变「什么时候加载」和
//     「谁持有上下文」——常驻清单有硬上限（LeanCoreMaxTools）但渐进披露
//     通道不受影响（deferred 工具本就不在装配产物里，Skill 解锁照常）。
//   - 专用 agent 的 prompt/流程转成 Skills；外部能力转成薄工具或 MCP——
//     方向性条款，迁移渐进发生，本契约钉「通道在」不钉「迁移完成」。
//   - 结果保留在主上下文和结构化数据库中，不做多次 handoff 摘要转述——
//     specialist 产物回主上下文（AUTO-18 原则卡细化），不新建转述层。
//
// 卡面差异登记（如实）：MainPentestAgent 具名类型与 RunTask 循环随 AUTO-14
// 交付，本卡不建空壳类型；「移除独立 planner LLM 执行回合」是 AUTO-12/14
// 的迁移面，本卡只钉职责与锚点、不动现有 planner 行为（不删现有能力）。

// mainLoopAnchors 是八项职责的常驻面锚点清单（契约自检用）。工具名以仓内
// 实际注册为准（singleloop_core.go 同一口径：卡面 skill_lookup/tool_search
// 的仓内形态是 Skill 元工具与 norma SearchExtraTools）。
var mainLoopAnchors = []string{"Skill", "batch_tools"}

// MainLoopContractSelfCheck 校验主循环契约的常驻锚点在位：Skill 按需加载、
// 批量执行两席必须在常驻清单里（被拆掉 = 主循环第 ③⑤ 项职责失效），
// 且常驻清单不破硬上限。装配期与测试双通道调用。
func MainLoopContractSelfCheck() error {
	if err := LeanCoreSelfCheck(); err != nil {
		return err
	}
	for _, want := range mainLoopAnchors {
		found := false
		for _, t := range LeanCoreTools {
			if t == want {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("主循环契约锚点缺失：%s 不在常驻清单 %v（AUTO-11 八项职责 ③⑤ 失效）", want, LeanCoreTools)
		}
	}
	if actool.SearchExtraToolsName == "" {
		return fmt.Errorf("主循环契约锚点缺失：norma SearchExtraTools 未定义（第 ④ 项职责失效）")
	}
	return nil
}

// 编译期锚点：主循环依赖的结构化面必须存在（AUTO-11 契约的第 ②⑦⑧ 项）。
// 这些引用零运行时开销，缺席直接编译红——比注释更强的契约。
var (
	_ = (*db.PlanStore)(nil)        // ② Plan DAG 权威存储（D-02）
	_ = (*db.DB).UnmetGoalsByTask   // ⑧ 收尾闸未达成目标（方法表达式，nil 安全不在此调用）
	_ = LoadIntentBudget            // ⑧ H-05 预算装载
	_ = (*BudgetRunner)(nil).Frozen // ⑧ 预算冻结（100% 停新工具；BudgetRunner 方法，nil 安全不在此求值）
	_ = LeanCoreSelfCheck           // 能力不削减：常驻上限自检
	_ = StripToLeanCore             // 能力不削减：渐进披露保留
)
