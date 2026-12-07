package agent

import "github.com/Autumn-27/artex/db"

// 确定性特征底线（任务包 reartex-agent-task-pack-v1 §4.2 / 卡 AUTO-09）。
//
// auto_rules.go 是 AUTO 判定第 3 步「Go 确定性规则引擎核验」的落点：模型
// 只建议（第 2 步），检测出的复杂信号构成难度/深度的下界——模型提案不得
// 低于底线（钳制只升不降），AUTO-08 的分类器用档位 max 收口；预算、scope
// 与策略包同样代码说了算，不在本文件（scope 是第 5 步的前置门，预算归
// 资源解析 AUTO-10/C-02）。
//
// 卡面差异登记（如实，不脑补）：
//   - 骨架用资产数/端点数/角色数等计数阈值（AssetCount>20→expert 等），
//     并自注「实际结构字段名需与 scope/asset/endpoint 模型对齐；不要把
//     上述阈值视为经过仓库数据验证的事实」。本仓特征面第一版是布尔化
//     TaskAutoFeatures（AUTO-04：计数细化随 Golden Eval 校准再加，不预先
//     发明字段），故底线实现直接落在既有规则面的检测信号档位上：命中的
//     最高档 = 底线。阈值正式数值在 AUTO-32/33 Golden Eval 校准；届时若
//     引入计数字段，阈值表落在本文件（文件即接缝，签名不变）。
//   - 骨架把 UserDepthHint==comprehensive 并进底线。本仓把用户意图从底线
//     剥离（autoScoreSignalDepth 只算检测信号），意图在分类器里于钳制后
//     最后生效——净效果一致（显式全面意图最终都是 comprehensive），但顺序
//     更忠实 AUTO-03：第 3 步底线只谈检测信号，第 4 步才谈用户意图。
//
// 语义边界：底线是「下界」不是「建议」。它回答"这些检测信号至少要求什么
// 档"，不回答"什么档最合适"——后者是模型建议（第 2 步）与用户意图（第 4
// 步）的事。回退路径（第 5 步）也走本函数兜底：分类不可用时按底线继续，
// 零信号时与回退三元组 medium/standard/single 同源。

// deterministicFloors 返回检测信号构成的（难度底线, 深度底线）。
// 难度侧含运行时信号 NewAssetsFound 上探一档（执行中复评场景，第 6 步
// 动态调整的入口之一）；深度侧不含用户意图（见上，意图归分类器最后生效）。
// 拓扑信号（ParallelBranches/SerialWorkflows）不进难度/深度底线——正交
// 纪律：拓扑只决定 agent 数，难度深度也永不决定 agent 数。
func deterministicFloors(f TaskAutoFeatures) (string, string) {
	rationale := ""
	difficulty := autoScoreDifficulty(f, &rationale)
	return difficulty, autoScoreSignalDepth(f)
}

// floorsWhitelisted 供测试与调用方自检：底线值必须落在既有白名单内
// （难度 C-01 四值、深度 AUTO-01 四值），不允许规则面产出带外值。
func floorsWhitelisted(difficulty, depth string) bool {
	return db.ValidTaskDifficulty(difficulty) && db.ValidTaskExecutionDepth(depth)
}

// difficultyRank/depthRankOf 返回档位序（低→高）：easy<medium<hard<expert、
// quick<standard<deep<comprehensive（顺序即升级路径，AUTO-02 规格同序）。
// 带外值返回 -1——比较时被任何合法档压过，AUTO-08 的 max 钳制据此做到
// 「只升不降」且不会被带外提案污染。
func difficultyRank(d string) int {
	switch d {
	case db.TaskDifficultyEasy:
		return 0
	case db.TaskDifficultyMedium:
		return 1
	case db.TaskDifficultyHard:
		return 2
	case db.TaskDifficultyExpert:
		return 3
	}
	return -1
}

func depthRankOf(d string) int {
	switch d {
	case db.TaskExecutionDepthQuick:
		return 0
	case db.TaskExecutionDepthStandard:
		return 1
	case db.TaskExecutionDepthDeep:
		return 2
	case db.TaskExecutionDepthComprehensive:
		return 3
	}
	return -1
}
