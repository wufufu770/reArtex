package evolution

import "testing"

// TestOpenScopesCardVerbatim 钉住卡 CRSI-01 表格 12 行逐行原文（组件名/允许
// 内容/示例/附注四列全量比对，行序=卡面行序）。任何行漂移（改名/改允许
// 语义/丢红线附注）直接红。
func TestOpenScopesCardVerbatim(t *testing.T) {
	want := []ComponentScope{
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
	if len(OpenScopes) != len(want) {
		t.Fatalf("开放范围 %d 行 != 卡面 %d 行", len(OpenScopes), len(want))
	}
	for i, w := range want {
		g := OpenScopes[i]
		if g != w {
			t.Fatalf("第 %d 行漂移:\n got %+v\nwant %+v", i+1, g, w)
		}
	}
	if err := ScopeSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
	// 范围内/外面。
	if !KnownComponent(ComponentContext) {
		t.Fatalf("context 应在开放范围")
	}
	if KnownComponent(CrsiComponent("scope_policy")) {
		t.Fatalf("scope_policy 是授权面，不在开放范围（范围外面应拒绝）")
	}
}

// TestEditBudgetLadder 钉住逐步扩大预算阶梯（确定性纯函数）+ 单候选组件
// 种数上限 + 去重计数语义。
func TestEditBudgetLadder(t *testing.T) {
	cases := []struct {
		round int
		want  int
	}{
		{0, 1}, {1, 1}, {2, 1}, {3, 2}, {4, 2}, {5, 3}, {9, 3}, {99, 3},
	}
	prev := 0
	for _, tc := range cases {
		got := EditBudgetForRound(tc.round)
		if got != tc.want {
			t.Fatalf("round %d 预算 = %d, want %d", tc.round, got, tc.want)
		}
		if got < prev {
			t.Fatalf("预算阶梯应单调不减: round %d %d < 前 %d", tc.round, got, prev)
		}
		prev = got
	}
	if MaxComponentsPerCandidate >= 10 {
		t.Fatalf("单候选上限 %d 触及卡面「不应一次改十几个组件」量级", MaxComponentsPerCandidate)
	}
	if !WithinEditBudget(1, []CrsiComponent{ComponentPrompt}) {
		t.Fatalf("首论 1 组件应在预算内")
	}
	if WithinEditBudget(1, []CrsiComponent{ComponentPrompt, ComponentPlanner}) {
		t.Fatalf("首论 2 组件种应超预算拒绝")
	}
	// 同一种组件重复声明按种数计（去重）：3 个重复 prompt = 1 种，预算内。
	if !WithinEditBudget(1, []CrsiComponent{ComponentPrompt, ComponentPrompt, ComponentPrompt}) {
		t.Fatalf("重复同组件应去重按 1 种计")
	}
	if WithinEditBudget(99, []CrsiComponent{
		ComponentPrompt, ComponentPlanner, ComponentContext, ComponentReporting,
	}) {
		t.Fatalf("4 组件种超封顶应拒绝")
	}
}
