package db

import "errors"

// AUTO 判定顺序契约（任务包 reartex-agent-task-pack-v1 §2.3 / 卡 AUTO-03）。
//
// 六步判定顺序（顺序即纪律，不得重排）：
//
//  1. 读结构化特征：任务描述、项目 scope、目标数量、资产类型、入口数量、
//     认证方式、角色数量、业务流数量、是否有源码、多阶段依赖。
//  2. 同一模型给一次严格 JSON 的分类建议；不建独立 classifier agent、
//     不启用 Tools——分类器不执行任何工具。
//  3. Go 确定性规则引擎核验建议：难度最低档、执行深度上限、预算、scope
//     与策略包由代码决定；模型只提供建议与理由（底线规则落点 = AUTO-09
//     的 agent/auto_rules.go，本卡只钉「谁说了算」的顺序）。
//  4. 用户显式意图（快速摸底/全面/只验证这个点）优先于模型默认建议，
//     但不得扩大授权 scope。
//  5. 置信度不足 / JSON 错误 / 模型不可用 → 不要求用户填难度表单：
//     按规则回退 medium + standard + single，标 auto_fallback=true，任务
//     继续（AutoFallbackDecision 是这段的确定性实现）。唯一例外：目标
//     scope 信息缺失时停止主动测试并请求补充 scope——scope 是唯一不可用
//     AUTO 猜测的关键前置条件。
//  6. 执行中按新资产/角色/业务流、超时、上下文占用、证据质量动态调整
//     资源档位与拓扑；difficulty/depth 的自动调整必须记录原因，且不得
//     改写用户明确锁定的值（manual 档）。
//
// 与持久面的关系：Difficulty/ExecutionDepth/ExecutionTopology 落任务列
// （AUTO-05 迁移），Confidence/Rationale/Fallback 落 auto_confidence /
// auto_reason / auto_fallback 三列；本 struct 是判定结果的统一承载形状，
// agent 侧分类器（AUTO-08/09）产出它，db 侧消费它（db 不 import agent，
// 类型必须住在本包）。

// AutoDecision 是一次 AUTO 判定的结果（建议、核验或回退）。
type AutoDecision struct {
	// Difficulty 任务难度四值（C-01 白名单）。
	Difficulty string
	// ExecutionDepth 执行深度四值（AUTO-01 白名单）。
	ExecutionDepth string
	// ExecutionTopology 执行拓扑三值（AUTO-01 白名单）。回退时落 single
	//（resolved 语义：不派生）。
	ExecutionTopology string
	// Confidence 置信度，[0,1]；回退判定恒 0（没有模型建议可谈置信）。
	Confidence float64
	// Rationale 一句话理由；自动调整必须带原因（第 6 步纪律）。
	Rationale string
	// Fallback=true 表示本次判定是规则回退产物而非正常分类（第 5 步）。
	Fallback bool
}

var (
	// ErrAutoDecisionDifficultyInvalid 难度不在 C-01 四值白名单。
	ErrAutoDecisionDifficultyInvalid = errors.New("auto decision difficulty 不在四值白名单")
	// ErrAutoDecisionDepthInvalid 深度不在 AUTO-01 四值白名单。
	ErrAutoDecisionDepthInvalid = errors.New("auto decision execution_depth 不在四值白名单")
	// ErrAutoDecisionTopologyInvalid 拓扑不在 AUTO-01 三值白名单。
	ErrAutoDecisionTopologyInvalid = errors.New("auto decision execution_topology 不在三值白名单")
	// ErrAutoDecisionConfidenceOutOfRange 置信度越出 [0,1]。
	ErrAutoDecisionConfidenceOutOfRange = errors.New("auto decision confidence 必须在 [0,1]")
	// ErrAutoDecisionRationaleEmpty 理由为空——判定不带理由等于黑箱，
	// 第 6 步纪律（自动调整必须记录原因）在产出端就要兑现。
	ErrAutoDecisionRationaleEmpty = errors.New("auto decision rationale 不能为空")
)

// AutoFallbackDecision 构造第 5 步的规则回退判定：medium + standard +
// single、置信 0、fallback=true、理由原样携带。回退是确定性兜底，不猜
// scope——调用方必须先自行确认 scope 已配置（那是唯一不可回退猜测的前置）。
func AutoFallbackDecision(reason string) AutoDecision {
	return AutoDecision{
		Difficulty:        TaskDifficultyMedium,
		ExecutionDepth:    TaskExecutionDepthStandard,
		ExecutionTopology: TaskExecutionTopologySingle,
		Confidence:        0,
		Rationale:         reason,
		Fallback:          true,
	}
}

// ValidAutoDecision 报告 d 是否是一份可落库/可消费的判定：三个枚举各自
// 过白名单、置信度在 [0,1]、理由非空。回退判定同样受检（理由不为空——
// 「为什么回退」必须留痕）。错误逐条返回，调用方可直接映射 400（AUTO-06）。
func ValidAutoDecision(d AutoDecision) error {
	if !ValidTaskDifficulty(d.Difficulty) {
		return ErrAutoDecisionDifficultyInvalid
	}
	if !ValidTaskExecutionDepth(d.ExecutionDepth) {
		return ErrAutoDecisionDepthInvalid
	}
	if !ValidTaskExecutionTopology(d.ExecutionTopology) {
		return ErrAutoDecisionTopologyInvalid
	}
	if d.Confidence < 0 || d.Confidence > 1 {
		return ErrAutoDecisionConfidenceOutOfRange
	}
	if d.Rationale == "" {
		return ErrAutoDecisionRationaleEmpty
	}
	return nil
}
