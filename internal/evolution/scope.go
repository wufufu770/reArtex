// Package evolution 承载 CRSI（Continual Reflective Self-Improvement）的
// 合同面：优化对象开放范围、不可自动修改硬边界、候选变更清单与删除共存
// 规则、SIM 记录规格。本包只放确定性规则与数据合同——评测/Selector/Canary
// 的编排是宿主层后续卡（D-15 主控制器）的职责，这里不做任何在线动作。
//
// 纪律对齐：卡面「可修改不等于可以直接上线」——本包所有判定都是候选准入
// 侧的闸（编辑预算、硬边界拒绝、删除晋升阻断），不是放行即上线的意思。
package evolution

import "fmt"

// CrsiComponent 是 CRSI 可演化组件类型（卡 CRSI-01 表格逐行；名字即卡面
// 组件列原文）。
type CrsiComponent string

const (
	ComponentPrompt            CrsiComponent = "prompt"
	ComponentPlanner           CrsiComponent = "planner"
	ComponentSingleAgentLoop   CrsiComponent = "single_agent_loop"
	ComponentToolContract      CrsiComponent = "tool_contract"
	ComponentToolSelection     CrsiComponent = "tool_selection"
	ComponentContext           CrsiComponent = "context"
	ComponentMemoryRetrieval   CrsiComponent = "memory_retrieval"
	ComponentModelRouting      CrsiComponent = "model_routing"
	ComponentSpecialistTopo    CrsiComponent = "specialist_topology"
	ComponentVerification      CrsiComponent = "verification"
	ComponentReporting         CrsiComponent = "reporting"
	ComponentRuntimeEfficiency CrsiComponent = "runtime_efficiency"
)

// ComponentScope 是开放范围表的一行（卡面表格：组件类型/允许自动演化的
// 内容/示例）。Boundary 是该组件自带的硬约束附注（卡面原文），空串=无附注。
type ComponentScope struct {
	Component CrsiComponent
	Allowed   string // 允许自动演化的内容（卡面原文）
	Example   string // 示例（卡面原文）
	Boundary  string // 硬约束附注（卡面原文；如 model_routing 的显式绑定红线）
}

// OpenScopes 是优化对象的开放范围（卡 CRSI-01 表格 12 行原文冻结；增删行
// =语义变更，须评审。行序即卡面行序，供对账测试逐行比对）。
var OpenScopes = []ComponentScope{
	{ComponentPrompt, "非安全边界的系统提示、任务模板、上下文提示", "任务拆解提示、证据整理提示", ""},
	{ComponentPlanner, "计划生成、优先级、停止条件、重规划启发式", "侦察后优先验证登录态资产", ""},
	{ComponentSingleAgentLoop, "主 Agent 的迭代、反思、工具调用调度与收尾策略", "减少重复调用、先验证再总结", ""},
	{ComponentToolContract, "非安全工具 schema、工具描述、参数默认值与返回格式适配", "工具参数说明改进、错误返回标准化", ""},
	{ComponentToolSelection, "工具检索、延迟加载、工具组排序", "根据任务识别并加载 API 测试工具组", ""},
	{ComponentContext, "上下文压缩、状态摘要、证据保留与注入策略", "只保留有效证据、避免历史工具输出挤占上下文", ""},
	{ComponentMemoryRetrieval, "SIM/Playbook/Strategy 检索排序和过滤", "选择与当前技术栈相关的先例", ""},
	{ComponentModelRouting, "角色与任务难度的模型路由策略", "简单任务低成本模型、复杂任务高推理模型", "不得越过显式绑定"},
	{ComponentSpecialistTopo, "何时临时调用 specialist、传什么最小上下文", "主 Agent 独立执行，复杂静态分析时短暂调用 specialist", ""},
	{ComponentVerification, "非安全核心的验证编排、证据格式、复测顺序", "多信号交叉验证、验证结果结构化", ""},
	{ComponentReporting, "报告章节顺序、证据引用格式、不同项目模板", "中文报告与客户模板适配", ""},
	{ComponentRuntimeEfficiency, "缓存、重试退避、并发与 token 效率策略", "减少不产生进展的工具调用", ""},
}

// MaxComponentsPerCandidate 是单候选组件种数硬上限（卡面：「CRSI 不应一次
// 候选同时改十几个互相关联组件」——预算阶梯封顶远小于十几个；放大=语义
// 变更，须评审）。
const MaxComponentsPerCandidate = 3

// EditBudgetForRound 是逐步扩大的编辑预算（卡面：「采用逐步扩大的 edit
// budget，便于归因」）。确定性阶梯：round 1-2 → 1 个组件种，3-4 → 2，
// 5+ → 封顶 MaxComponentsPerCandidate；round <=0 按首论处理（1）。
// 纯函数无状态，可测可归因。
func EditBudgetForRound(round int) int {
	switch {
	case round <= 2:
		return 1
	case round <= 4:
		return 2
	default:
		return MaxComponentsPerCandidate
	}
}

// WithinEditBudget 报告一轮候选改动的组件种数（去重后）是否在当轮预算内。
// 超预算候选在准入侧拒绝（不进评测——预算是为了归因，不是评测能补救的）。
func WithinEditBudget(round int, components []CrsiComponent) bool {
	seen := map[CrsiComponent]bool{}
	for _, c := range components {
		seen[c] = true
	}
	return len(seen) <= EditBudgetForRound(round)
}

// KnownComponent 报告 c 是否在开放范围内（范围外组件没有「允许自动演化」
// 的合同行，候选一律不收）。
func KnownComponent(c CrsiComponent) bool {
	for _, row := range OpenScopes {
		if row.Component == c {
			return true
		}
	}
	return false
}

// ScopeSelfCheck 机器自检：恰好 12 行（卡面表格行数）、组件无重复、每行
// Allowed 非空、model_routing 行必须带显式绑定红线附注（该行是 12 行里唯一
// 带硬约束附注的，丢了等于放开模型路由红线）。
func ScopeSelfCheck() error {
	if len(OpenScopes) != 12 {
		return fmt.Errorf("开放范围应恰好 12 行（卡面表格），got %d", len(OpenScopes))
	}
	seen := map[CrsiComponent]bool{}
	for _, row := range OpenScopes {
		if row.Component == "" || row.Allowed == "" || row.Example == "" {
			return fmt.Errorf("开放范围行缺字段: %+v", row)
		}
		if seen[row.Component] {
			return fmt.Errorf("开放范围组件重复: %s", row.Component)
		}
		seen[row.Component] = true
	}
	for _, row := range OpenScopes {
		if row.Component == ComponentModelRouting && row.Boundary == "" {
			return fmt.Errorf("model_routing 行必须携带「不得越过显式绑定」红线附注")
		}
	}
	return nil
}
