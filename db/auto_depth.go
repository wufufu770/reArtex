package db

// 执行深度业务定义（任务包 reartex-agent-task-pack-v1 §2.2 / 卡 AUTO-02）。
//
// AUTO-01 定了枚举，本卡把四档的业务含义落成机器可读的规格数据：供
// AUTO-06（API 元信息）、AUTO-07（前端展示）、AUTO-10（资源解析）消费，
// 也作为 review 时「某任务声称某档深度是否够格」的对照基准。规格文本是
// 卡面权威表的忠实转写，不改写、不缩水。
//
// comprehensive 语义红线（卡面原文钉住）：不等于数学意义上的「绝对无遗漏」
// 或「保证发现所有漏洞」——它是当前授权范围、可达条件和预算内的最大化
// 覆盖，且要求报告显示缺口。任何展示面不得把「未测试」写成「无漏洞」。
//
// 深度与难度、拓扑正交（AUTO-01 契约）：深度高不代表必须多 agent；
// 用户明确说「快速摸底/全面」时显式意图优先于模型建议（AUTO-03 判定
// 顺序），但不能扩大授权 scope。

// ExecutionDepthSpec 是一档执行深度的业务规格。
type ExecutionDepthSpec struct {
	// Depth 是深度枚举值（AUTO-01 四值白名单之一）。
	Depth string
	// ApplyTo 是适用目标（什么任务该用这一档）。
	ApplyTo string
	// MinimumWork 是「至少要做什么」的下限清单。
	MinimumWork string
	// ExitBars 是收尾标准（达不到就不算按这一档完成）。
	ExitBars string
}

// executionDepthSpecs 四档固定顺序 quick→standard→deep→comprehensive，
// 顺序即升级路径（AUTO-03/10 按序升降档），不改不跳。
var executionDepthSpecs = []ExecutionDepthSpec{
	{
		Depth: TaskExecutionDepthQuick,
		// 快速摸底、验证单一疑点、短时间检查。
		ApplyTo: "快速摸底、验证单一疑点、短时间检查",
		// 核心资产/入口清点；针对用户重点的代表性测试；重要发现做最小必要验证。
		MinimumWork: "核心资产/入口清点；针对用户重点的代表性测试；重要发现做最小必要验证",
		// 明确列出已检查项、未检查项和快速检查的限制；不暗示完整覆盖。
		ExitBars: "明确列出已检查项、未检查项和快速检查的限制；不暗示完整覆盖",
	},
	{
		Depth: TaskExecutionDepthStandard,
		// 默认渗透测试。
		ApplyTo: "默认渗透测试",
		// 覆盖 scope 中已发现的主要主机/应用/API/角色；按适用类别完成常规测试；
		// 有效发现有证据和验证步骤。
		MinimumWork: "覆盖 scope 中已发现的主要主机/应用/API/角色；按适用类别完成常规测试；有效发现有证据和验证步骤",
		// 已登记目标均有状态；主要测试类别有结果；重要发现完成验证或注明未验证。
		ExitBars: "已登记目标均有状态；主要测试类别有结果；重要发现完成验证或注明未验证",
	},
	{
		Depth: TaskExecutionDepthDeep,
		// 深入测试、复杂业务/API/多角色应用。
		ApplyTo: "深入测试、复杂业务/API/多角色应用",
		// 增加角色差异、状态流、参数边界、业务逻辑组合；扩展测试用例；
		// 对重要发现进行独立复测。
		MinimumWork: "增加角色差异、状态流、参数边界、业务逻辑组合；扩展测试用例；对重要发现进行独立复测",
		// 对关键业务面和高风险发现有复测；未覆盖项与限制清楚可追踪。
		ExitBars: "对关键业务面和高风险发现有复测；未覆盖项与限制清楚可追踪",
	},
	{
		Depth: TaskExecutionDepthComprehensive,
		// 用户要求尽可能全面的范围内检查。
		ApplyTo: "用户要求尽可能全面的范围内检查",
		// 对当前授权 scope 中已枚举的资产、入口、角色和适用测试类别做系统化
		// 覆盖；多轮验证；报告覆盖矩阵。
		MinimumWork: "对当前授权 scope 中已枚举的资产、入口、角色和适用测试类别做系统化覆盖；多轮验证；报告覆盖矩阵",
		// 每个登记资产/类别均为 tested / not_applicable / blocked / not_tested
		// 之一；不得把「未测试」写成「无漏洞」。
		ExitBars: "每个登记资产/类别均为 tested / not_applicable / blocked / not_tested 之一；不得把「未测试」写成「无漏洞」",
	},
}

// ExecutionDepthSpecs 返回四档深度的业务规格（quick→comprehensive 固定
// 顺序，顺序即升级路径）。返回副本，调用方改动不影响契约源。
func ExecutionDepthSpecs() []ExecutionDepthSpec {
	out := make([]ExecutionDepthSpec, len(executionDepthSpecs))
	copy(out, executionDepthSpecs)
	return out
}

// ExecutionDepthSpecOf 查单档规格；depth 不在四值白名单时第二返回值为 false。
func ExecutionDepthSpecOf(depth string) (ExecutionDepthSpec, bool) {
	for _, s := range executionDepthSpecs {
		if s.Depth == depth {
			return s, true
		}
	}
	return ExecutionDepthSpec{}, false
}
