package server

// cache_strategy 三档（D-13-W2，0.15.158）。
//
// 词汇纪律：只消费 C-02 的三档执行模式（fast / balanced / super_heavy），不新造
// 执行面。本文件只做「策略选择与开关」，不动 assemblycache 本体、llmpool 与
// prompt 拼装语义——缓存策略决定是否启用前缀缓存与稳定前缀的清理口径。
//
// 三档语义（卡面口径）：
//   - Fast → auto_prefix：仅依赖 provider 侧隐式前缀复用，不做稳定前缀断点。
//   - Balanced → anthropic_breakpoints：显式缓存断点（现行为）。
//   - SuperHeavy → anthropic_breakpoints + 更长前缀（断点段更长，减少断点翻转）。
//   - none 档 = 现状旁路（兼容）：未装配/未配置任务一律回落 Balanced 语义。
//
// 安全要求：任何策略都不得把动态内容（nowStr() 时间戳、随机量）固化进稳定前缀
// —— DynamicPrefixKeys 列出的键必须留在动态段。
//
// 覆盖面：每任务档位可被人工覆盖（复用 tasks.execution_mode 既有 PATCH 通道，
// D-10-W3 的 /api/control-center/tasks/{id}/profile 与 /api/tasks/{id}/profile
// 均可达），覆盖动作沿既有 run_profile 审计链，本文件不新增权限通道。

import (
	"github.com/Autumn-27/artex/agent"
)

// CacheStrategy 是提示装配缓存策略三档（外加 none 旁路语义由 Resolve 返回值承载）。
type CacheStrategy string

const (
	// CacheNone 是现状旁路：不启用任何显式缓存策略（等价既有行为）。
	CacheNone CacheStrategy = "none"
	// CacheAutoPrefix 依赖 provider 侧隐式前缀复用（Fast 档默认）。
	CacheAutoPrefix CacheStrategy = "auto_prefix"
	// CacheAnthropicBreakpoints 显式缓存断点（Balanced/SuperHeavy 档默认）。
	CacheAnthropicBreakpoints CacheStrategy = "anthropic_breakpoints"
)

// DynamicPrefixKeys 是禁止固化进稳定前缀的动态内容键（nowStr() 等）。
// 任何策略解析结果都必须保持这些键在动态段——缓存不得把时间戳/随机量焊死。
var DynamicPrefixKeys = []string{"Now", "nowStr", "timestamp", "random", "nonce"}

// CacheStrategyPlan 是一次策略解析结果（纯数据，供装配点消费）。
type CacheStrategyPlan struct {
	Strategy CacheStrategy `json:"strategy"`
	// LongerPrefix 仅 anthropic_breakpoints + SuperHeavy 时为 true（更长前缀段）。
	LongerPrefix bool `json:"longer_prefix"`
	// Mode 是解析输入的执行档（归一化后）。
	Mode agent.ExecutionMode `json:"mode"`
}

// ResolveCacheStrategy 把执行档映射成缓存策略（卡面默认配表）。
// 空档/auto 按 agent.DefaultExecutionMode 回落 balanced；unknown 同样回落。
func ResolveCacheStrategy(mode agent.ExecutionMode) CacheStrategyPlan {
	switch mode {
	case agent.ModeFast:
		return CacheStrategyPlan{Strategy: CacheAutoPrefix, LongerPrefix: false, Mode: agent.ModeFast}
	case agent.ModeSuperHeavy:
		return CacheStrategyPlan{Strategy: CacheAnthropicBreakpoints, LongerPrefix: true, Mode: agent.ModeSuperHeavy}
	default:
		// balanced / auto / 空 / unknown → balanced 默认（none 旁路语义：不新造执行面）。
		return CacheStrategyPlan{Strategy: CacheAnthropicBreakpoints, LongerPrefix: false, Mode: agent.ModeBalanced}
	}
}
