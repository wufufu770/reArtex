package agent

import (
	"context"
	"errors"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// AUTO 任务分类器（任务包 reartex-agent-task-pack-v1 §4.1 / 卡 AUTO-08）。
//
// 实现第 2 步「同一模型给一次严格 JSON 的分类建议」+第 3 步底线钳制+第 4
// 步用户意图，产出 db.AutoDecision（db 层统一承载形状——卡面骨架在 agent
// 本地重建 Difficulty/ExecutionDepth/AutoDecision 类型，不采用：仓库契约
// 已落 db 包（AUTO-03），agent 复用既有白名单 agent.ValidDifficulty +
// db.ValidTaskExecutionDepth + db.AutoDecision，避免同名异构三套枚举）。
// 卡面差异逐条登记（如实，不脑补）：
//
//  1. 类型面：骨架 agent 本地枚举类型不重建；TaskSignals 计数字段不采用
//     ——特征面=布尔化 TaskAutoFeatures（AUTO-04；计数细化随 Golden Eval
//     校准再加，不预先发明字段），本卡扩 3 字段（ScopeKnown/UserDepthHint/
//     UserDifficultyLock）作为分类器输入面。
//  2. 判定面：骨架 AutoDecision.CoverageAreas 无落库载体（AUTO-05 迁移
//     只有 auto_reason JSONB {rationale}），不建独立字段——coverage 面随
//     AUTO-11 目标设计落地，本卡把 dedupe 后的覆盖面折进 Rationale 留痕
//     不静默丢弃。
//  3. 回退面：骨架 conservativeFallback 携带规则底线（可能 expert/deep）；
//     db.AutoFallbackDecision（AUTO-03 已提交）是固定三元组 medium/
//     standard/single。两者零信号时重合；本卡分类器内按骨架走底线兜底
//     （更具体卡面优先），db.AutoFallbackDecision 保留给非分类路径的通用
//     回退——两语义并存已登记，消费方按场景取用。
//  4. 意图面：骨架 UserDepthHint 在钳制后覆盖深度；本卡补齐同面意图
//     UserWantsQuick/UserWantsFull（AUTO-04 语义：意图只改深度不改难度、
//     矛盾取保守 quick），显式 hint 值 > wants 旗标 > 钳制结果。
//  5. 校验面：骨架 validProposal 三查（枚举×2+置信区间）之外加理由非空
//     （AUTO-03 留痕互锁：空理由提案=黑箱输出，直接回退不留病落库）。
//
// 纪律（第 2 步原文）：ClassifierModel 是结构化模型调用面，不是常驻
// agent，实现必须禁用工具——分类器不执行任何工具。

// classificationPrompt 分类器系统提示（第 2 步「严格 JSON 一次调用」）。
// 拓扑不接受模型建议（agent 数量只由并行/串行信号决定，禁止混淆线）。
const classificationPrompt = `你是任务分类器，不是执行者：不执行任何工具、不发任何请求，只做分类。
只输出严格 JSON（无 markdown、无注释、无额外字段），一次调用完成：
{"difficulty":"easy|medium|hard|expert",
 "execution_depth":"quick|standard|deep|comprehensive",
 "difficulty_reason":"一句话理由",
 "depth_reason":"一句话理由",
 "coverage_areas":["可选：建议覆盖面短语"],
 "confidence":0.0 到 1.0 的数字}
难度与深度是两个正交维度：难度=验证目标的技术复杂度（角色/租户/状态机/源码联合分析），
深度=同一 scope 内的工作量档位（quick=关键面为主，standard=关键面+高风险面，
deep=重要面+证据链，comprehensive=授权范围内最大化覆盖，不承诺无遗漏）。
不要建议 agent 数量或拓扑——拓扑只由并行/串行信号决定，模型无权决定。`

// ClassificationProposal 是模型返回的分类建议（严格 JSON 反序列化目标）。
type ClassificationProposal struct {
	Difficulty       string   `json:"difficulty"`
	ExecutionDepth   string   `json:"execution_depth"`
	DifficultyReason string   `json:"difficulty_reason"`
	DepthReason      string   `json:"depth_reason"`
	CoverageAreas    []string `json:"coverage_areas"`
	Confidence       float64  `json:"confidence"`
}

// ErrScopeNotKnown 授权 scope 缺失（第 5 步唯一不可回退猜测的前置）。
// 调用方按「停止主动测试并请求补充 scope」处理，不得回退继续。
var ErrScopeNotKnown = errors.New("授权 scope 不完整，暂停主动测试：scope 是唯一不可 AUTO 猜测的前置")

// ClassifierModel 是结构化模型调用面（AUTO-03 第 2 步）：一次调用、严格
// JSON 出参；实现必须禁用工具（分类器不执行任何工具）。真实模型接线在
// 主循环卡（AUTO-14）；本卡只定契约与状态流。
type ClassifierModel interface {
	ClassifyJSON(ctx context.Context, systemPrompt string, input any, out any) error
}

// AutoClassifier 按 AUTO-03 六步顺序执行分类：scope 门→模型建议→有效性
// 校验→底线钳制→用户意图→产出判定（拓扑永远来自规则面，不来自模型）。
type AutoClassifier struct {
	model ClassifierModel
}

// NewAutoClassifier 构造分类器；model 为 nil 时 Classify 按「模型不可用」
// 走规则回退（scope 门仍先行——nil 分类器也不会猜 scope）。
func NewAutoClassifier(model ClassifierModel) *AutoClassifier {
	return &AutoClassifier{model: model}
}

// Classify 执行一次分类。返回 error 只在 scope 缺失（ErrScopeNotKnown），
// 模型异常/超时/非法提案一律走规则回退且 err=nil——AUTO 故障回退继续
// 任务，不要求人选难度（第 5 步），scope 缺失除外。
func (c *AutoClassifier) Classify(ctx context.Context, signals TaskAutoFeatures) (db.AutoDecision, error) {
	if !signals.ScopeKnown {
		// 第 5 步唯一例外：scope 是唯一不可 AUTO 猜测的关键前置；
		// 在碰模型之前先拦截（nil model 也能安全返回该错误）。
		return db.AutoDecision{}, ErrScopeNotKnown
	}
	if c.model == nil {
		// nil model = 模型未接线/不可用形态之一，按第 5 步规则回退。
		// 施工实抓登记（AUTO-13 接线时实证）：AUTO-08 首版注释声称 nil
		// 安全，实际 scope 门之后直接调 nil 接口会 panic——补此腿。
		return conservativeFallback(signals), nil
	}
	var proposal ClassificationProposal
	err := c.model.ClassifyJSON(ctx, classificationPrompt, signals, &proposal)
	if err != nil || !validProposal(proposal) {
		// AUTO 故障回退继续任务（第 5 步）：模型不可用/超时/坏 JSON/
		// 越界置信/空理由，一律底线兜底、fallback=true、置信 0。
		return conservativeFallback(signals), nil
	}
	floorDiff, floorDepth := deterministicFloors(signals)
	topo := AutoScoreSuggestion(signals).ExecutionTopology
	// 第 3 步：规则引擎只提高必要的最低档（钳制只升不降；带外提案已被
	// validProposal 拒进回退，rank 的 -1 兜底防带外残留）。
	proposal.Difficulty = maxDifficulty(proposal.Difficulty, floorDiff)
	proposal.ExecutionDepth = maxDepth(proposal.ExecutionDepth, floorDepth)
	// 第 4 步：用户显式意图最后生效（优先级：显式 hint 值 > wants 旗标 >
	// 钳制结果）；意图只改深度不改难度，矛盾取保守 quick（不扩 scope）。
	intentChanged := false
	if signals.UserWantsQuick {
		proposal.ExecutionDepth = db.TaskExecutionDepthQuick
		intentChanged = true
	}
	if signals.UserWantsFull {
		proposal.ExecutionDepth = db.TaskExecutionDepthComprehensive
		intentChanged = true
	}
	if signals.UserWantsQuick && signals.UserWantsFull {
		proposal.ExecutionDepth = db.TaskExecutionDepthQuick // 矛盾取保守
	}
	if hint, ok := parseDepthHint(signals.UserDepthHint); ok {
		proposal.ExecutionDepth = hint
		intentChanged = true
	}
	rationale := strings.TrimSpace(proposal.DifficultyReason) + "；" + strings.TrimSpace(proposal.DepthReason)
	if intentChanged {
		rationale += "；用户显式深度意图生效：" + proposal.ExecutionDepth + "（难度不动）"
	}
	if areas := dedupe(proposal.CoverageAreas); len(areas) > 0 {
		rationale += "；建议覆盖面：" + strings.Join(areas, "、")
	}
	return db.AutoDecision{
		Difficulty:        proposal.Difficulty,
		ExecutionDepth:    proposal.ExecutionDepth,
		ExecutionTopology: topo,
		Confidence:        clamp01(proposal.Confidence),
		Rationale:         rationale,
		Fallback:          false,
	}, nil
}

// conservativeFallback 构造第 5 步的规则回退判定：难度/深度取检测信号底线
// （零信号=medium/standard，与回退三元组同源），拓扑固定 single（回退不
// 派生），置信 0、fallback=true、理由固定文本携带底线值留痕。
func conservativeFallback(signals TaskAutoFeatures) db.AutoDecision {
	difficulty, depth := deterministicFloors(signals)
	return db.AutoDecision{
		Difficulty:        difficulty,
		ExecutionDepth:    depth,
		ExecutionTopology: db.TaskExecutionTopologySingle,
		Confidence:        0,
		Rationale: "AUTO 分类暂不可用，采用确定性规则底线（难度 " + difficulty +
			"/深度 " + depth + "/拓扑 single）；未能可靠估计任务深度，覆盖缺口显式记录",
		Fallback: true,
	}
}

// validProposal 报告模型提案是否可采信：难度/深度白名单、置信 [0,1]、
// 两条理由非空白（留痕互锁）。任一不满足→整提案不可信→走规则回退，
// 不做部分采信（坏一个字段的提案不值得按字段修补）。
func validProposal(p ClassificationProposal) bool {
	if !ValidDifficulty(p.Difficulty) {
		return false
	}
	if !db.ValidTaskExecutionDepth(p.ExecutionDepth) {
		return false
	}
	if p.Confidence < 0 || p.Confidence > 1 {
		return false
	}
	return strings.TrimSpace(p.DifficultyReason) != "" && strings.TrimSpace(p.DepthReason) != ""
}

// parseDepthHint 把用户显式深度值收成合法档位（TrimSpace 后过白名单）。
// 空串/非法值返回 false——非法 hint 忽略不致命（advisory），由钳制结果兜底。
func parseDepthHint(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || !db.ValidTaskExecutionDepth(v) {
		return "", false
	}
	return v, true
}

// maxDifficulty/maxDepth 档位 max 钳制：取两者中的高档（只升不降）。
// 带外值 rank=-1，任何合法档都会压过它。
func maxDifficulty(a, b string) string {
	if difficultyRank(b) > difficultyRank(a) {
		return b
	}
	return a
}

func maxDepth(a, b string) string {
	if depthRankOf(b) > depthRankOf(a) {
		return b
	}
	return a
}

// clamp01 收置信度到 [0,1]。
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// dedupe 覆盖面短语：TrimSpace、去空、稳定去重（保序）。
func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// 提案反序列化契约：ClassifierModel 实现负责把模型原始输出写入
// *ClassificationProposal，并对模型原始 JSON 做 schema 校验（未知字段/
// 坏形状按调用失败处理→走规则回退）。卡面骨架同位置以 var _ = json.Valid
// 登记同一意图；本文件不引 json/time，编码责任在实现侧与测试假模型。
