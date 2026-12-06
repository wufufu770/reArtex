package llmregistry

// K-06 内置厂商预设表——**纯数据**，改预设不改代码（厂商名/模型名不进业务逻辑）。
//
// 每一条都来自 2026-12-06 对官方文档的逐家核对（WebFetch 官方页，不凭记忆）：
// base_url、当前模型名、厂商文档标注的推理模型、有出处的窗口数字。查不到出处的
// 字段一律留空/0（窗口 0 = 未知，页面显示「未知」），不编造。
//
// 现状核对中的取舍（差异登记）：任务卡落的 `llm/presets.go` 与仓库在用的
// third_party/norma/llm（Tier-0 锁定）撞名 → 本包落 llmregistry/。候选名单里的
// Mistral、百川、Gitee AI（已跳转 moark）、302.AI、AiHubMix、ModelScope 六家，
// 官方页当日核不出「当前模型 API 串/兼容 base_url」的硬证据，**未收录**；表内
// 32 家全部有当日可复核的官方出处。
//
// ContextWindow 只在「该厂商文档给出的窗口对**预设列表内所有**模型一致」时才填
// （vendor 口径）；各家不一致的走 modelmeta.go 的逐模型 modelWindows 表。
// Source 是预设数据（模型/窗口）的主出处；base_url 的出处见各条注释与本卡交付报告。

// VendorPresets 是内置预设表：12 家国内 + 17 家国际 + 3 个本地推理服务。
var VendorPresets = []VendorPreset{
	// ---------- 国内（12） ----------
	{
		Vendor: "deepseek", VendorZH: "DeepSeek（深度求索）",
		BaseURL: "https://api.deepseek.com", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"deepseek-flash", "deepseek-v4-pro"},
		DefaultModel: "deepseek-flash",
		// 定价页：两模型均「Context 1M」→ 厂商统一口径。
		ContextWindow:   1_000_000,
		ReasoningModels: []string{"deepseek-flash"}, // quick start：deepseek-flash 示例带 thinking 开关
		Source:          "https://api-docs.deepseek.com/quick_start/pricing",
	},
	{
		Vendor: "moonshot", VendorZH: "Moonshot AI（Kimi）",
		BaseURL: "https://api.moonshot.cn/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{"kimi-k3.1-pro", "kimi-k3.1-pro-highspeed", "kimi-k3"},
		// K3 系列始终开启思考；k2.6/k2.7-code 官方标注 2026 年 12 月底下线，不进预设。
		DefaultModel:    "kimi-k3.1-pro",
		ReasoningModels: []string{"kimi-k3.1-pro", "kimi-k3.1-pro-highspeed", "kimi-k3"},
		Source:          "https://platform.kimi.com/docs/api/chat",
	},
	{
		Vendor: "zhipu", VendorZH: "智谱 AI（GLM）",
		BaseURL: "https://open.bigmodel.cn/api/paas/v4", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"glm-5.4", "glm-5.3", "glm-5.3-flash", "glm-5.3-flashx", "glm-5.2", "glm-5.1",
			"glm-5", "glm-5-turbo", "glm-5v-turbo", "glm-4.7", "glm-4.7-flash", "glm-4.6",
			"glm-4.5-air", "glm-4.5", "glm-4-long",
		},
		DefaultModel: "glm-5.4", // 官方请求示例用的就是 glm-5.4
		// 窗口按型号分档（1M/200K/128K）→ 不设厂商统一口径，走 modelWindows。
		Source: "https://docs.bigmodel.cn/cn/guide/start/model-overview",
	},
	{
		Vendor: "dashscope", VendorZH: "阿里通义（百炼 DashScope）",
		BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:          []string{"qwen4-max", "qwen3.7-plus", "qwen3.8-flash"},
		DefaultModel:    "qwen4-max",
		ReasoningModels: []string{"qwen4-max"}, // 模型页标注「复杂推理与编程」
		Source:          "https://help.aliyun.com/zh/model-studio/models",
	},
	{
		Vendor: "doubao", VendorZH: "字节豆包（火山方舟 Ark）",
		BaseURL: "https://ark.cn-beijing.volces.com/api/v3", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"doubao-seed-2-1-pro-260915", "doubao-seed-evolving",
			"doubao-seed-2-1-lite-260915", "doubao-seed-2-1-turbo-260628",
		},
		DefaultModel: "doubao-seed-2-1-pro-260915",
		// 四者均带「深度思考」标签（默认开，可关）。
		ReasoningModels: []string{
			"doubao-seed-2-1-pro-260915", "doubao-seed-evolving",
			"doubao-seed-2-1-lite-260915", "doubao-seed-2-1-turbo-260628",
		},
		Source: "https://docs.volcengine.com/docs/ark/model-list?lang=zh",
	},
	{
		Vendor: "hunyuan", VendorZH: "腾讯混元",
		BaseURL: "https://api.hunyuan.cloud.tencent.com/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"hunyuan-turbos-latest", "hunyuan-vision", "hunyuan-lite"},
		DefaultModel: "hunyuan-turbos-latest",
		Source:       "https://cloud.tencent.com/document/product/1729/111007",
	},
	{
		Vendor: "spark", VendorZH: "讯飞星火",
		BaseURL:    "https://spark-api-open.xf-yun.com/v1",
		AuthHeader: "Authorization: Bearer {APIPassword}", Format: FormatOpenAI,
		Models:       []string{"4.0Ultra", "generalv3.5", "max-32k", "generalv3", "pro-128k", "lite"},
		DefaultModel: "4.0Ultra",
		// 官方表给的是「最大输入」档位（如 Ultra 32K），非统一上下文窗口 → 0。
		Source: "https://www.xfyun.cn/doc/spark/HTTP%E8%B0%83%E7%94%A8%E6%96%87%E6%A1%A3.html",
	},
	{
		Vendor: "minimax", VendorZH: "MiniMax",
		BaseURL: "https://api.minimax.cn", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{"MiniMax-M4", "MiniMax-M3.1-Flash", "MiniMax-M3"},
		// FAQ：三者均「1M 上下文」→ 厂商统一口径。
		ContextWindow: 1_000_000,
		DefaultModel:  "MiniMax-M4",
		Source:        "https://platform.minimax.cn/docs/faq/models.md",
	},
	{
		Vendor: "siliconflow", VendorZH: "硅基流动 SiliconFlow",
		BaseURL: "https://api.siliconflow.cn/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"deepseek-ai/DeepSeek-V4-Flash", "moonshotai/Kimi-K2.7-Code",
			"Pro/deepseek-ai/DeepSeek-V4", "Pro/zai-org/GLM-5.2",
		},
		DefaultModel: "deepseek-ai/DeepSeek-V4-Flash",
		Source:       "https://docs.siliconflow.cn/cn/api-reference/chat-completions/chat-completions",
	},
	{
		Vendor: "qianfan", VendorZH: "百度千帆（ERNIE）",
		BaseURL: "https://qianfan.baidubce.com/v2", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"ernie-4.5-turbo-128k", "ernie-speed-128k"},
		DefaultModel: "ernie-4.5-turbo-128k",
		Source:       "https://cloud.baidu.com/doc/qianfan-api/s/3m7of64lb",
	},
	{
		Vendor: "lingyiwanwu", VendorZH: "零一万物（Yi）",
		BaseURL: "https://api.lingyiwanwu.com/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"yi-lightning"},
		DefaultModel: "yi-lightning",
		Source:       "https://platform.lingyiwanwu.com/docs",
	},
	{
		Vendor: "stepfun", VendorZH: "阶跃星辰 StepFun",
		BaseURL: "https://api.stepfun.com/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"step-3", "step-3.7-flash", "step-2-16k"},
		DefaultModel: "step-3",
		Source:       "https://platform.stepfun.com/docs",
	},

	// ---------- 国际（17） ----------
	{
		Vendor: "openai", VendorZH: "OpenAI",
		BaseURL: "https://api.openai.com/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"},
		// 旗舰四款均「Context window 1.05M」→ 厂商统一口径。
		ContextWindow: 1_050_000,
		DefaultModel:  "gpt-6.2-astra",
		// 四者都带 reasoning effort 档位（astra/sol 起步 low；terra/luna 多个 none 档）。
		ReasoningModels: []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"},
		Source:          "https://developers.openai.com/api/docs/models",
	},
	{
		Vendor: "anthropic", VendorZH: "Anthropic（Claude）",
		BaseURL: "https://api.anthropic.com/v1", AuthHeader: "x-api-key", Format: FormatAnthropic,
		Models: []string{"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"},
		// Latest models 表：四者均 1M tokens → 厂商统一口径。
		ContextWindow: 1_000_000,
		DefaultModel:  "claude-sonnet-5-5",
		Source:        "https://platform.claude.com/docs/en/about-claude/models/overview",
	},
	{
		Vendor: "gemini", VendorZH: "Google Gemini",
		// OpenAI 兼容端点（官方 compat 文档给出，带尾斜杠）。
		BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai/", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-live",
			"gemini-3.8-flash", "gemini-3.1-pro-preview",
		},
		DefaultModel:    "gemini-4-carbon",
		ReasoningModels: []string{"gemini-4-carbon", "gemini-4-live"}, // carbon「最强推理」；live 可配 thinking
		// 4 系 1M、live 128K → 分档走 modelWindows。
		Source: "https://aistudio.google.com/docs/models",
	},
	{
		Vendor: "grok", VendorZH: "xAI（Grok）",
		BaseURL: "https://api.x.ai/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"grok-4.7", "grok-4.6", "grok-4.5", "grok-4.3",
			"grok-4.20-0309-reasoning", "grok-4.20-0309-non-reasoning",
		},
		DefaultModel:    "grok-4.7",
		ReasoningModels: []string{"grok-4.20-0309-reasoning"},
		// 500k/1M 分档 → modelWindows。
		Source: "https://docs.grok.com/docs/models",
	},
	{
		Vendor: "groq", VendorZH: "Groq",
		BaseURL: "https://api.groq.com/openai/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"llama-3.1-8b-instant", "llama-3.3-70b-versatile", "openai/gpt-oss-120b", "openai/gpt-oss-20b"},
		DefaultModel: "llama-3.3-70b-versatile",
		// 四款均 131,072 → 厂商统一口径。
		ContextWindow: 131_072,
		Source:        "https://console.groq.com/docs/models",
	},
	{
		Vendor: "together", VendorZH: "Together AI",
		// 官方 quickstart 用 api.together.ai/v1（不是旧的 .xyz 域）。
		BaseURL: "https://api.together.ai/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"deepseek-ai/DeepSeek-V4.1-Flash", "moonshotai/Kimi-K3", "moonshotai/Kimi-K3.1-Pro",
			"Qwen/Qwen3.5-9B", "zai-org/GLM-5.3", "MiniMaxAI/MiniMax-M3.1-Flash",
		},
		DefaultModel: "deepseek-ai/DeepSeek-V4.1-Flash",
		Source:       "https://docs.together.ai/docs/inference-models",
	},
	{
		Vendor: "fireworks", VendorZH: "Fireworks AI",
		BaseURL: "https://api.fireworks.ai/inference/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		// 官方文档当前只给出这一条 serverless 模型串。
		Models:       []string{"accounts/fireworks/models/glm-5p3-flash"},
		DefaultModel: "accounts/fireworks/models/glm-5p3-flash",
		Source:       "https://docs.fireworks.ai/guides/querying-text-models",
	},
	{
		Vendor: "openrouter", VendorZH: "OpenRouter",
		BaseURL: "https://openrouter.ai/api/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		// 文档请求示例中的确切模型串。
		Models:       []string{"openai/gpt-5.2", "anthropic/claude-sonnet-4.6"},
		DefaultModel: "openai/gpt-5.2",
		Source:       "https://openrouter.ai/docs/api-reference/overview",
	},
	{
		Vendor: "cohere", VendorZH: "Cohere",
		BaseURL: "https://api.cohere.com/compatibility/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"command-a-plus-05-2026", "command-a-03-2025",
			"command-a-reasoning-08-2025", "command-r7b-12-2024",
		},
		DefaultModel:    "command-a-plus-05-2026",
		ReasoningModels: []string{"command-a-reasoning-08-2025"},
		Source:          "https://docs.cohere.com/docs/models",
	},
	{
		Vendor: "perplexity", VendorZH: "Perplexity",
		BaseURL: "https://api.perplexity.ai/orchestrator/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"perplexity/glm-5.3", "perplexity/sonar"},
		DefaultModel: "perplexity/glm-5.3",
		Source:       "https://docs.perplexity.ai/getting-started/quickstart",
	},
	{
		Vendor: "nvidia", VendorZH: "NVIDIA NIM",
		BaseURL: "https://integrate.api.nvidia.com/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{
			"meta/llama-3.3-70b-instruct", "deepseek-ai/deepseek-v4-flash",
			"openai/gpt-oss-120b", "nvidia/nemotron-3-super-120b-a12b", "z-ai/glm-5.3-flash",
		},
		DefaultModel: "meta/llama-3.3-70b-instruct",
		Source:       "https://docs.api.nvidia.com/nim/reference/llm-apis",
	},
	{
		Vendor: "deepinfra", VendorZH: "DeepInfra",
		BaseURL: "https://api.deepinfra.com/v1/openai", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"deepseek-ai/DeepSeek-V4-Flash-0731"},
		DefaultModel: "deepseek-ai/DeepSeek-V4-Flash-0731",
		Source:       "https://docs.deepinfra.com/",
	},
	{
		Vendor: "nebius", VendorZH: "Nebius（Token Factory）",
		// 官方 quickstart：新域名 api.tokenfactory.nebius.com/v1/。
		BaseURL: "https://api.tokenfactory.nebius.com/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"deepseek-ai/DeepSeek-R1-0528"},
		DefaultModel: "deepseek-ai/DeepSeek-R1-0528",
		Source:       "https://docs.tokenfactory.nebius.com/",
	},
	{
		Vendor: "cerebras", VendorZH: "Cerebras",
		BaseURL: "https://api.cerebras.ai/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"gpt-oss-120b", "qwen-3.8-27b"},
		DefaultModel: "qwen-3.8-27b",
		Source:       "https://inference-docs.cerebras.ai/introduction",
	},
	{
		Vendor: "sambanova", VendorZH: "SambaNova Cloud",
		BaseURL: "https://api.sambanova.ai/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		// 模型页当前列出四款（均 Preview）。
		Models:       []string{"gpt-oss-120b", "MiniMax-M3.1-Flash", "gemma-4-31B-it", "GLM-5.3"},
		DefaultModel: "gpt-oss-120b",
		Source:       "https://docs.sambanova.ai/docs/en/models",
	},
	{
		Vendor: "novita", VendorZH: "Novita AI",
		BaseURL: "https://api.novita.ai/openai", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:       []string{"zai-org/glm-4.7"},
		DefaultModel: "zai-org/glm-4.7",
		Source:       "https://docs.novita.ai/guides/llm-api",
	},
	{
		Vendor: "hyperbolic", VendorZH: "Hyperbolic",
		// 官方 quickstart：api.hyperbolic.ai/inference/v1（404 提示特别强调用这个而非 .xyz）。
		BaseURL: "https://api.hyperbolic.ai/inference/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models:          []string{"glm-5.3-flash"},
		DefaultModel:    "glm-5.3-flash",
		ReasoningModels: []string{"glm-5.3-flash"}, // 「Pick a model」标注 reasoning model
		Source:          "https://hyperbolic.ai/docs/inference/quickstart.md",
	},

	// ---------- 本地推理服务（3） ----------
	{
		Vendor: "ollama", VendorZH: "Ollama（本机）",
		BaseURL: "http://localhost:11434/v1", AuthHeader: "Authorization: Bearer（值任意，本地不校验）", Format: FormatOpenAI,
		// 本地服务：模型即 pull 下来的名字，表里只放官方文档示例的 llama3.2。
		Models:       []string{"llama3.2"},
		DefaultModel: "llama3.2",
		Source:       "https://docs.ollama.com/openai",
	},
	{
		Vendor: "lmstudio", VendorZH: "LM Studio（本机）",
		BaseURL: "http://localhost:1234/v1", AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		// 本地服务：模型名是「在 LM Studio 里加载的标识符」，表里只放官方文档示例串。
		Models:       []string{"openai/gpt-oss-20b"},
		DefaultModel: "openai/gpt-oss-20b",
		Source:       "https://lmstudio.ai/docs/developer/openai-compat",
	},
	{
		Vendor: "vllm", VendorZH: "vLLM（本机）",
		BaseURL: "http://localhost:8000/v1", AuthHeader: "Authorization: Bearer（官方示例用 EMPTY）", Format: FormatOpenAI,
		// 本地服务：模型名是 --served-model-name/服务名，表里只放官方文档示例串。
		Models:       []string{"NousResearch/Meta-Llama-3-8B-Instruct"},
		DefaultModel: "NousResearch/Meta-Llama-3-8B-Instruct",
		Source:       "https://docs.vllm.ai/en/latest/serving/online_serving/openai_compatible_server",
	},
}
