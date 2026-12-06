package llmregistry

// 模型元数据推断（K-06，0.15.232）：按模型名规则 + 已核实的文档数据推断上下文窗口
// 与推理支持。**推断不出就填 unknown（窗口 0），不猜数字**——每个有出处的窗口数字都
// 带来路（ContextWindowSource），没有出处的模型就是 0，页面据此显示「未知」。
//
// 本文件只有规则与数据，不做网络请求。「厂商元数据接口」暂不接入：/models 类接口
// 普遍不返回窗口与能力（server/thinking_registry.go 头注的同一结论）。

import (
	"regexp"
	"slices"
	"strings"
)

// ModelMeta 是一个模型的元数据推断结果。
type ModelMeta struct {
	Model         string `json:"model"`
	ContextWindow int    `json:"context_window"` // 0 = unknown
	// ContextWindowSource 是窗口数字的来路：model_name（模型名里标注的）/
	// model_doc（逐模型的文档口径）/ vendor（厂商统一口径）。
	ContextWindowSource string `json:"context_window_source,omitempty"`
	SupportsReasoning   bool   `json:"supports_reasoning"`
	ReasoningUnknown    bool   `json:"reasoning_unknown"`
	// ReasoningSource 是推理判定的来路：model_name（名称里的推理标识）/
	// vendor_doc（厂商文档标为推理模型）。
	ReasoningSource string `json:"reasoning_source,omitempty"`
}

// 窗口数字的来路。
const (
	WindowSourceModelName = "model_name"
	WindowSourceModelDoc  = "model_doc"
	WindowSourceVendor    = "vendor"
)

// ReasoningSource 取值。
const (
	ReasoningSourceModelName = "model_name"
	ReasoningSourceVendorDoc = "vendor_doc"
)

// ModelWindow 是一条**已核实**的逐模型上下文窗口：模型名前缀匹配（最长前缀优先）。
// 只收官方文档明确写出的数字；出处随行。
type ModelWindow struct {
	Prefix string // 小写模型名前缀
	Tokens int
	Source string
}

// modelWindows：逐模型的**文档口径**窗口（2026-12-06 官方文档核对；来源随行）。
// 厂商内窗口统一（openai/anthropic/groq/minimax/deepseek）的走预设 ContextWindow，
// 不进本表；本表只收「同厂商不同档」与「聚合平台按上游模型给数」两类。
var modelWindows = []ModelWindow{
	// 智谱：模型总览页按型号分档（1M / 200K / 128K）。
	{Prefix: "glm-5.4", Tokens: 1_000_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-5.3", Tokens: 1_000_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-5.2", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-5.1", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-5-turbo", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-5v-turbo", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-5", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-4.7", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-4.6", Tokens: 200_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-4.5-air", Tokens: 128_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-4.5", Tokens: 128_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	{Prefix: "glm-4-long", Tokens: 1_000_000, Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview"},
	// 火山方舟模型列表：1024K / 256K 分档。
	{Prefix: "doubao-seed-evolving", Tokens: 1_048_576, Source: "https://docs.volcengine.com/docs/ark/model-list?lang=zh"},
	{Prefix: "doubao-seed-2-1-pro-260915", Tokens: 1_048_576, Source: "https://docs.volcengine.com/docs/ark/model-list?lang=zh"},
	{Prefix: "doubao-seed-2-1-lite-260915", Tokens: 1_048_576, Source: "https://docs.volcengine.com/docs/ark/model-list?lang=zh"},
	{Prefix: "doubao-seed-2-1-turbo-260628", Tokens: 262_144, Source: "https://docs.volcengine.com/docs/ark/model-list?lang=zh"},
	// Gemini 模型页：4 系 1M、live 128K。
	{Prefix: "gemini-4-carbon", Tokens: 1_000_000, Source: "https://aistudio.google.com/docs/models"},
	{Prefix: "gemini-4-neon", Tokens: 1_000_000, Source: "https://aistudio.google.com/docs/models"},
	{Prefix: "gemini-4-hydrogen", Tokens: 1_000_000, Source: "https://aistudio.google.com/docs/models"},
	{Prefix: "gemini-4-live", Tokens: 128_000, Source: "https://aistudio.google.com/docs/models"},
	// Grok 定价表：4.7/4.6/4.5 500k、4.3 与 4.20 1M。
	{Prefix: "grok-4.7", Tokens: 500_000, Source: "https://docs.grok.com/docs/models"},
	{Prefix: "grok-4.6", Tokens: 500_000, Source: "https://docs.grok.com/docs/models"},
	{Prefix: "grok-4.5", Tokens: 500_000, Source: "https://docs.grok.com/docs/models"},
	{Prefix: "grok-4.3", Tokens: 1_000_000, Source: "https://docs.grok.com/docs/models"},
	{Prefix: "grok-4.20", Tokens: 1_000_000, Source: "https://docs.grok.com/docs/models"},
	// Cohere 模型页：128k/256k 分档（vision/translate 档位不同，不给泛前缀）。
	{Prefix: "command-a-plus-05-2026", Tokens: 128_000, Source: "https://docs.cohere.com/docs/models"},
	{Prefix: "command-a-03-2025", Tokens: 256_000, Source: "https://docs.cohere.com/docs/models"},
	{Prefix: "command-a-reasoning-08-2025", Tokens: 256_000, Source: "https://docs.cohere.com/docs/models"},
	{Prefix: "command-r7b-12-2024", Tokens: 128_000, Source: "https://docs.cohere.com/docs/models"},
	// Together（聚合平台按上游模型给数）。
	{Prefix: "deepseek-ai/deepseek-v4.1-flash", Tokens: 1_000_000, Source: "https://docs.together.ai/docs/inference-models"},
	{Prefix: "moonshotai/kimi-k3", Tokens: 1_048_576, Source: "https://docs.together.ai/docs/inference-models"},
	{Prefix: "qwen/qwen3.5-9b", Tokens: 262_144, Source: "https://docs.together.ai/docs/inference-models"},
	{Prefix: "zai-org/glm-5.3", Tokens: 1_048_575, Source: "https://docs.together.ai/docs/inference-models"},
}

// reasoningNameRules：模型名里明确写出的推理系列标识（数据，不是逻辑）。
// reasoner/reasoning/thinking（deepseek-reasoner、kimi-k2-thinking…）、
// r1/qwq（deepseek-r1、qwq-32b）、o 系（OpenAI o1/o3/o4）。标识两侧必须是分界
// （r1x、a-r1f 不算）。Go 的 regexp 不支持前瞻，右侧分界用捕获组表达。
var reasoningNameRules = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(^|[^a-z0-9])(reasoner|reasoning|thinking)([^a-z0-9]|$)`),
	regexp.MustCompile(`(?i)(^|[^a-z0-9])(r1|qwq)([^a-z0-9]|$)`),
	regexp.MustCompile(`(?i)^(o1|o3|o4)([^a-z0-9]|$)`),
}

// windowNameRe 匹配模型名里写明的窗口：数字紧跟 k/m，且两侧是分界
// （moonshot-v1-128k → 128000；claude-sonnet-4-5[1m] → 1000000）。
// 左侧排除字母数字与小数点：qwen3-max、phi-3-medium、minimax-m2、abab6.5s 这类不算。
var windowNameRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9.])(\d{1,4})\s*(k|m)([^a-z0-9]|$)`)

// InferModelMeta 推断 (vendor, model) 的元数据。vendor 不在预设表里也行——只按
// 模型名规则推断；推不出就是 0/unknown。
func InferModelMeta(vendor, model string) ModelMeta {
	return InferModelMetaIn(VendorPresets, vendor, model)
}

// InferModelMetaIn 在给定预设表上推断（测试用夹具表；业务代码走 InferModelMeta）。
func InferModelMetaIn(presets []VendorPreset, vendor, model string) ModelMeta {
	model = strings.TrimSpace(model)
	meta := ModelMeta{Model: model, ReasoningUnknown: true}
	if model == "" {
		return meta
	}
	lm := strings.ToLower(model)
	if preset, ok := presetIn(presets, vendor); ok {
		if slices.Contains(preset.ReasoningModels, model) {
			meta.SupportsReasoning, meta.ReasoningUnknown, meta.ReasoningSource = true, false, ReasoningSourceVendorDoc
		}
		// 厂商统一口径只对预设列表内的模型成立——自定义模型名不外推。
		if preset.ContextWindow > 0 && slices.Contains(preset.Models, model) {
			meta.ContextWindow, meta.ContextWindowSource = preset.ContextWindow, WindowSourceVendor
		}
	}
	if w, ok := documentedWindow(lm); ok {
		meta.ContextWindow, meta.ContextWindowSource = w.Tokens, WindowSourceModelDoc
	}
	if n, ok := windowInName(lm); ok { // 模型名里写明的最具体
		meta.ContextWindow, meta.ContextWindowSource = n, WindowSourceModelName
	}
	if !meta.SupportsReasoning {
		for _, re := range reasoningNameRules {
			if re.MatchString(lm) {
				meta.SupportsReasoning, meta.ReasoningUnknown, meta.ReasoningSource = true, false, ReasoningSourceModelName
				break
			}
		}
	}
	return meta
}

// documentedWindow 查逐模型的文档口径（最长前缀优先）。
func documentedWindow(lowerModel string) (ModelWindow, bool) {
	best := ModelWindow{}
	found := false
	for _, w := range modelWindows {
		if strings.HasPrefix(lowerModel, w.Prefix) && (!found || len(w.Prefix) > len(best.Prefix)) {
			best, found = w, true
		}
	}
	return best, found
}

// windowInName 解析模型名里写明的窗口数字；没有就回 false。
func windowInName(lowerModel string) (int, bool) {
	m := windowNameRe.FindStringSubmatch(lowerModel)
	if m == nil {
		return 0, false
	}
	n := 0
	for _, c := range m[1] {
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return 0, false
	}
	if m[2] == "m" {
		return n * 1_000_000, true
	}
	return n * 1000, true
}
