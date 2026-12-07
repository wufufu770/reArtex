package agent

import "github.com/Autumn-27/artex/db"

// 任务特征评分建议（任务包 reartex-agent-task-pack-v1 §2.4 / 卡 AUTO-04）。
//
// 本文件是第一版可解释规则，不是不可修改的安全边界——正式数值在 Golden
// Eval 上校准（AUTO-32/33）。评分只产「建议」，难度最低档、执行深度上限、
// 预算、scope 的最终裁决在确定性规则引擎（AUTO-09 的 auto_rules.go），
// 分类器接线在 AUTO-08。判定的六步顺序与回退语义见 db/auto_decision.go。
//
// 卡面纪律（禁止混淆，测试钉住）：任务难度高不代表 agent 数量要增加；
// 任务深度高也不代表需要子 agent。expert+deep 任务只要上下文可管理、
// 流程主要串行，仍优先单 agent 完成——拓扑建议只来自并行/串行信号，
// 永远不来自难度或深度。

// TaskAutoFeatures 是评分的输入特征面（§2.3 第 1 步结构化特征的布尔化
// 第一版；计数/比例类细化随 Golden Eval 校准再加，不预先发明字段）。
type TaskAutoFeatures struct {
	// SinglePublicPage：单一公开页面、少量 URL、无认证、单一验证目标。
	SinglePublicPage bool
	// StandardWebAPI：标准 Web/API、单一登录态、有限角色。
	StandardWebAPI bool
	// ComplexAuthRoles：多角色、多租户、多域名、复杂认证/会话、API 与 UI 互相关联。
	ComplexAuthRoles bool
	// MultiStageChain：多阶段业务链、复杂状态机、跨组件依赖、大型资产集合、
	// 源码+运行态联合分析。
	MultiStageChain bool
	// UserWantsQuick：用户明确要求「快速 / 摸底 / 验证一个点」。
	UserWantsQuick bool
	// UserWantsFull：用户明确要求「全面 / 深入 / 全量覆盖当前 scope」。
	UserWantsFull bool
	// NewAssetsFound：执行中发现新资产、更多入口、更多角色（运行时信号）。
	NewAssetsFound bool
	// SerialWorkflows：多个工作流存在依赖、必须串行。
	SerialWorkflows bool
	// ParallelBranches：相互独立、无共享写依赖的测试分支数。
	// ≥2 才是拓扑派生信号。
	ParallelBranches int
	// ScopeKnown：授权 scope 是否已配置（AUTO-08 分类器第 5 步前置门）。
	// 零值 false=未配置——scope 是唯一不可 AUTO 猜测的关键前置，缺失时
	// 分类器停止并返回错误，绝不猜测（fail-visible，不回退）。
	ScopeKnown bool
	// UserDepthHint：用户显式给出的执行深度值（宿主层从用户输入解析的
	// 具体档位值；空=无显式指定）。分类器在底线钳制后最后生效（AUTO-03
	// 第 4 步），非法值忽略不致命。
	UserDepthHint string
	// UserDifficultyLock：用户显式锁定的难度值（空=无）。分类器不据它做
	// 任何决策——锁定由宿主层 + db 层 manual 档处理（AUTO-03 第 6 步），
	// 该字段只随信号面透传给模型与留痕，防止模型建议与用户锁定静默漂移。
	UserDifficultyLock string
}

// AutoScoreConfidence 是规则建议的固定置信（第一版；模型建议的置信由
// 模型给，回退判定的置信恒 0——三者语义不同不混用）。
const AutoScoreConfidence = 0.5

// autoScoreDifficulty 把难度信号收成单档：命中多档取最高（easy→medium→
// hard→expert 递进）。NewAssetsFound 是「可能提升」信号=命中基础上抬一档
// （封顶 expert），只出现在执行中复评场景。
func autoScoreDifficulty(f TaskAutoFeatures, rationale *string) string {
	diff := db.TaskDifficultyMedium // 无命中=默认 medium（回退三元组同源）
	switch {
	case f.MultiStageChain:
		diff = db.TaskDifficultyExpert
	case f.ComplexAuthRoles:
		diff = db.TaskDifficultyHard
	case f.StandardWebAPI:
		diff = db.TaskDifficultyMedium
	case f.SinglePublicPage:
		diff = db.TaskDifficultyEasy
	}
	if f.NewAssetsFound && diff != db.TaskDifficultyExpert {
		diff = difficultyUpOne(diff)
		*rationale += "；发现新资产/入口/角色，难度上探一档"
	}
	switch diff {
	case db.TaskDifficultyEasy:
		*rationale += "；单一公开页面/少量 URL/无认证/单一验证目标，easy 倾向"
	case db.TaskDifficultyHard:
		*rationale += "；多角色/多租户/多域名/复杂认证会话，hard 倾向"
	case db.TaskDifficultyExpert:
		*rationale += "；多阶段业务链/复杂状态机/跨组件依赖/源码+运行态联合分析，expert 倾向"
	case db.TaskDifficultyMedium:
		*rationale += "；标准 Web/API/单一登录态/有限角色或无强信号，medium 倾向"
	}
	return diff
}

// difficultyUpOne 难度升一档；expert 已封顶原样返回。
func difficultyUpOne(d string) string {
	switch d {
	case db.TaskDifficultyEasy:
		return db.TaskDifficultyMedium
	case db.TaskDifficultyMedium:
		return db.TaskDifficultyHard
	case db.TaskDifficultyHard:
		return db.TaskDifficultyExpert
	}
	return d
}

// autoScoreDepth 把深度信号收成单档（quick→standard→deep→comprehensive
// 取最高），用户显式意图只改深度、不直接升降难度（卡面禁止混淆；测试
// 钉住）。两个意图同设（自相矛盾）时取保守档 quick——意图不得扩大授权
// scope，往窄走永远安全。
func autoScoreDepth(f TaskAutoFeatures, rationale *string) string {
	depth := autoScoreSignalDepth(f)
	if f.UserWantsQuick {
		depth = db.TaskExecutionDepthQuick
		*rationale += "；用户显式快速/摸底意图→quick（难度不动）"
	}
	if f.UserWantsFull {
		depth = db.TaskExecutionDepthComprehensive
		*rationale += "；用户显式全面/全量意图→comprehensive（难度不动；comprehensive=授权范围内最大化覆盖，不承诺无遗漏）"
	}
	if f.UserWantsQuick && f.UserWantsFull {
		depth = db.TaskExecutionDepthQuick
		*rationale += "；快/全意图同设自相矛盾，取保守档 quick（不扩 scope）"
	}
	return depth
}

// autoScoreSignalDepth 只按检测信号收深度档，不含用户意图（AUTO-09 底线
// 语义专用）：底线 = 检测信号要求的最小档，用户意图不混淆进底线——意图
// 在分类器里于底线钳制之后最后生效（AUTO-03 第 4 步：显式意图优先）。
// 档位映射与 autoScoreDepth 的信号段逐字一致（唯一事实源拆分，不改行为）。
func autoScoreSignalDepth(f TaskAutoFeatures) string {
	switch {
	case f.MultiStageChain:
		return db.TaskExecutionDepthDeep
	case f.ComplexAuthRoles:
		return db.TaskExecutionDepthDeep
	case f.SinglePublicPage:
		return db.TaskExecutionDepthQuick
	case f.StandardWebAPI:
		return db.TaskExecutionDepthStandard
	}
	return db.TaskExecutionDepthStandard // 无命中=默认 standard
}

// AutoScoreSuggestion 按第一版可解释规则产出判定建议。输出恒过
// db.ValidAutoDecision（互锁，测试钉住）。拓扑建议只来自并行/串行信号：
// ≥2 条独立分支→delegated 派生信号；串行依赖→single 且深度不动；
// 其余 auto 交判定流程解析（AUTO-08/09 接线）。
func AutoScoreSuggestion(f TaskAutoFeatures) db.AutoDecision {
	rationale := "规则评分（第一版可解释）"
	d := db.AutoDecision{
		Difficulty:        autoScoreDifficulty(f, &rationale),
		ExecutionDepth:    autoScoreDepth(f, &rationale),
		ExecutionTopology: db.TaskExecutionTopologyAuto,
		Confidence:        AutoScoreConfidence,
		Fallback:          false,
	}
	switch {
	case f.ParallelBranches >= 2:
		d.ExecutionTopology = db.TaskExecutionTopologyDelegated
		rationale += "；≥2 条相互独立无共享写依赖的测试分支→拓扑派生信号（深度不动）"
	case f.SerialWorkflows:
		d.ExecutionTopology = db.TaskExecutionTopologySingle
		rationale += "；工作流串行依赖→提升执行复杂度、保持单 agent 可完成（深度不动）"
	}
	d.Rationale = rationale
	return d
}
