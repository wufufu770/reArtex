package db

import "errors"

// AUTO 执行契约（任务包 reartex-agent-task-pack-v1 §2.1 / 卡 AUTO-01）。
//
// 任务三个正交字段，各自解决什么问题、明确不解决什么：
//
//   - 难度 difficulty（C-01 已落库）：决定模型推理强度、预算档位、执行轮数
//     上限、验证复杂度；不直接决定是否派生 agent，也不决定覆盖目标。
//   - 执行深度 execution_depth（本卡定契约，AUTO-05 落列）：决定覆盖面、
//     测试类别、验证/复测比例、证据要求、报告完整度；不等同于 difficulty
//     ——深度高不代表必须多 agent。
//   - 执行拓扑 execution_topology（本卡定契约，AUTO-05 落列）：决定用单个
//     主 agent 还是临时调用少量 specialist；不改变 scope、权限或删除规则
//     ——派生拓扑永远不放大授权。
//
// execution_mode（C-02B）保留为资源档位：由 difficulty + execution_depth +
// 运行时信号计算，不是第二种任务难度。仓库现状已满足该口径（tasks.go 的
// ExecutionMode 注释与 agent.ResolveProfile 均按资源覆盖实现），本卡不改它。
//
// 枚举冲突裁决（按包内优先级规则：章节冲突以更具体的执行卡为准）：TI-07
// 的 AutoDecision 草图写 exhaustive，AUTO-02 卡面权威表是 comprehensive
// ——取 comprehensive，exhaustive 不是合法值，校验器拒绝（测试钉住）。
//
// 两个校验器均大小写敏感、不 TrimSpace——调用方先规范化（与
// ValidTaskDifficulty / ValidTaskExecutionMode 同口径）。

// 任务执行深度四值（AUTO-01 契约；业务定义见 AUTO-02 卡）。空串不是合法值：
// AUTO-05 落列时为 NOT NULL DEFAULT 'standard'，不存在「未设置」状态。
const (
	TaskExecutionDepthQuick         = "quick"
	TaskExecutionDepthStandard      = "standard"
	TaskExecutionDepthDeep          = "deep"
	TaskExecutionDepthComprehensive = "comprehensive"
)

// 任务执行拓扑三值（AUTO-01 契约）。auto=交由判定流程解析，single=单主
// agent，delegated=短期派生 specialist。运行期解析结果（single/delegated）
// 落 resolved 列，属 AUTO-05 迁移面，不在此处。
const (
	TaskExecutionTopologyAuto      = "auto"
	TaskExecutionTopologySingle    = "single"
	TaskExecutionTopologyDelegated = "delegated"
)

var (
	// ErrTaskExecutionDepthInvalid 表示深度不在四值白名单。非法值拒绝写入，
	// 不静默回落 standard。HTTP 400 映射留给 AUTO-06（API 调整）。
	ErrTaskExecutionDepthInvalid = errors.New("task execution_depth must be quick, standard, deep, or comprehensive")
	// ErrTaskExecutionTopologyInvalid 表示拓扑不在三值白名单。非法值拒绝写入，
	// 不静默改 single。HTTP 400 映射留给 AUTO-06。
	ErrTaskExecutionTopologyInvalid = errors.New("task execution_topology must be auto, single, or delegated")
)

// ValidTaskExecutionDepth 报告 s 是否为深度四值白名单。空串不是合法值
// （列 NOT NULL，无「未设置」态）；exhaustive 是 TI-07 废弃草稿值，明确拒绝。
func ValidTaskExecutionDepth(s string) bool {
	switch s {
	case TaskExecutionDepthQuick, TaskExecutionDepthStandard, TaskExecutionDepthDeep, TaskExecutionDepthComprehensive:
		return true
	}
	return false
}

// ValidTaskExecutionTopology 报告 s 是否为拓扑三值白名单。空串不是合法值。
func ValidTaskExecutionTopology(s string) bool {
	switch s {
	case TaskExecutionTopologyAuto, TaskExecutionTopologySingle, TaskExecutionTopologyDelegated:
		return true
	}
	return false
}
