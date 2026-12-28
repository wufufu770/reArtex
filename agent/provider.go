// Package agent wires real LLM-driven planner and work agents (on top of the
// agent-core SDK) to the dual SQLite graph. See docs/ARTEX-架构设计.md
// §4.3 (planner) and §4.4 (work agent).
//
// Provider configuration is read from the environment so the system runs with
// any Anthropic- or OpenAI-format endpoint. If no key is configured, FromEnv
// returns ok=false and the exploration engine stays idle (an LLM is required).
package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/artex/netguard"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Config describes the LLM backend resolved from the environment.
type Config struct {
	// SharedRateLimit（E1 多模型）：非 nil 时该 provider 用它当限流器，而不是
	// 按本配置的 RatePer* 新建——同一 profile 的多个模型共享上游并发预算。
	// 由 server 侧 provider 缓存按 profile 建一次、各模型变体复用。
	SharedRateLimit *llm.RateLimit
	// Models 是该 profile 的可用模型列表（E1 多模型；空=[Model]）。server 侧
	// 解析 (profile, model) 时用它校验变体合法性。
	Models  []string
	Format  llm.Format
	BaseURL string
	APIKey  string
	Model   string
	// Proxy routes all LLM requests through the given proxy URL (http/https/socks5,
	// optionally with user:pass@ credentials). Empty means direct — it does NOT
	// fall back to the standard *_PROXY environment variables.
	Proxy string
	// RatePerSecond / RatePerMinute cap the shared request rate across ALL agents
	// using the provider (0 = that window unlimited).
	RatePerSecond float64
	RatePerMinute float64
	// ContextWindowK is the model's context window in K tokens (user-configured),
	// used to size compaction thresholds. 0 = default; see CompactionWindow.
	ContextWindowK int
	// ThinkingType 独立控制思考「开关」字段(thinking.type):
	//   "" = 不发送(默认,兼容不支持该字段的模型); "disabled" = 显式关闭;
	//   "enabled" = 开启. 与 ReasoningEffort 完全解耦——有些接口没有 thinking 字段、
	//   只靠强度参数就能激活思考,故两者可各自单独设置.
	ThinkingType string
	// ReasoningEffort 独立控制思考「强度」字段:
	//   "" = 不发送(默认); "low"/"medium"/"high"/"xhigh"/"max" = 对应强度.
	//   OpenAI 映射为顶层 reasoning_effort;Anthropic 映射为 output_config.effort.
	ReasoningEffort string
	// Stream 控制该 profile 是否使用流式(SSE)接口。true(默认)= 流式;false = 真·
	// 非流式(发 stream:false,一次性拿完整 JSON,走 Provider.Complete)。非流式可绕开
	// 某些网关糟糕的 SSE 实现(空帧、思考字段丢帧),代价是失去运行中的实时进度/实时
	// token 计数。映射为 agentcore.Options.NonStreaming = !Stream。
	Stream bool
	// MaxTokens 是单次回复的输出上限(token)。0 = 不发送该字段,由服务端默认值决定
	// (历史行为)。与 ContextWindowK 不同:后者是模型总容量,只在本地用来算压缩阈值,
	// 不出现在请求里;本值随每次请求发出。映射为 agentcore.Options.MaxTokens。
	MaxTokens int
	// MaxTokensField 选择 MaxTokens 用哪个请求字段名,仅对 format=openai 生效:
	//   "" = max_tokens(默认); "max_completion_tokens" = 新字段。
	// OpenAI 推理模型(o 系列/GPT-5)只认后者,收到 max_tokens 会直接报
	// unsupported_parameter;而多数兼容网关只认前者,故不做自动推断,交由用户按端点选。
	MaxTokensField string
	// SessionHeaderKey,非空时,让每次 LLM 请求带上一个自定义 HTTP 头,头名为该值、
	// 头值为【当前会话的 session id】(chat 会话=conv-<id>,worker=exp<x>-worker-i<intent>
	// 等,见 WorkerSessionID)。用于某些按 session-id 头做提示缓存/粘性路由的网关。
	// 空 = 不发送。值由 transcript.WithSessionID 挂在请求 context 上,由 RoundTripper
	// 读取填入,因此同一共享 provider 也能按会话发出不同的头值。
	SessionHeaderKey string
	// CacheMessages(0.15.12,Anthropic 格式专属):在每条请求的【最后一条消息】上
	// 追加 cache_control 断点——Anthropic 官方增量缓存模式(system 前缀断点之外
	// 的第二档)。默认 false:对真 Anthropic/显式断点网关受益,对隐式前缀缓存上游
	// (如 MiniMax)无害。server 侧经 settings 键 cache_messages 配置。
	CacheMessages bool
	// Retry 是该配置解析后的重试参数(profile 覆盖 → 全局策略 → 内置默认,由
	// server 侧解析)。三层的含义见 RetryConfig;零值 = 完全沿用内置默认。
	Retry RetryConfig
}

// RetryConfig 是随一个 LLM 配置走的重试参数。每层的「次数」统一语义:
// 0 = 用内置默认次数;负数 = 关闭该层重试;>0 = 用该值。每层的「间隔」:
// 0 = 用该层原本的指数退避;>0 = 改用这个固定间隔。
type RetryConfig struct {
	// ConnectAttempts/ConnectInterval:SDK 建连重试(连接重置/超时/429/5xx,流开始前),
	// 直接映射为 llm.Config.MaxRetries / RetryInterval。默认 3 次、0.5s 起指数(封顶 8s)。
	ConnectAttempts int
	ConnectInterval time.Duration
	// EmptyAttempts/EmptyInterval:SDK 空响应重试(完成但无 content block,仅 openai
	// 格式),映射为 llm.Config.EmptyResponseRetries / EmptyResponseInterval。
	// 默认 2 次、同一条指数梯度。
	EmptyAttempts int
	EmptyInterval time.Duration
	// StreamAttempts/StreamInterval:同 provider 安全窗口重试——本项目在 SDK 之上补的
	// 一层,只在「还没向调用方交付任何输出」时重放断流/过载/流内 429。SDK 看不到它,
	// 由 server/task_llm.go 消费。默认 2 次、0.5s 起指数(封顶 4s)。
	StreamAttempts int
	StreamInterval time.Duration
}

// compaction window resolution bounds (in K tokens). Below the floor the
// threshold math (window − summary reserve − buffer) would go non-positive and
// compaction would fire every turn; above the cap it would never fire.
const (
	defaultWindowK = 200  // unset → assume a 200K window (Claude default)
	minWindowK     = 32   // floor so effectiveWindow stays comfortably positive
	maxWindowK     = 1000 // cap at 1M tokens (user request)
)

// CompactionWindow returns the model context window in TOKENS for compaction
// thresholds, resolved from the user-configured size (ContextWindowK). 0/unset →
// a 200K default; otherwise clamped to [32K, 1M] so compaction stays effective.
func (c Config) CompactionWindow() int {
	k := c.ContextWindowK
	if k <= 0 {
		k = defaultWindowK
	}
	if k < minWindowK {
		k = minWindowK
	}
	if k > maxWindowK {
		k = maxWindowK
	}
	return k * 1000
}

// compactionConfig builds the agent-core compaction config for a context window
// in tokens. agentcore.NewSession wires the summarizer (same provider) when this
// is set on Options.Compaction.
//
// ARTEX_COMPACT_TRIGGER_RATIO (optional, 0 = off) moves the AutoCompact trigger
// EARLIER: the threshold becomes min(default threshold, effectiveWindow * ratio).
//
// Why expose it: the default trigger sits very close to the context edge, so the
// turn that crosses the line has to compress a lot of already-stale history at
// once — and that turn is the one that loses the most. Compacting proactively
// keeps each summary cheap and the loss bounded.
//
// The ratio can only move the trigger earlier, never later (the SDK combines it
// with min()), so setting it too small cannot relax the default policy. It is
// read from the environment rather than a DB column on purpose: llm_profiles
// lives in db/schema.sql, which is a RESERVED file, and a compaction threshold
// is an operator dial, not per-profile data.
func compactionConfig(windowTokens int) *compaction.Config {
	if windowTokens <= 0 {
		windowTokens = defaultWindowK * 1000
	}
	// H-07（0.15.203）：75% 默认触发线（norma 语义：显式比例只能提前触发，
	// 不能推后——内置默认约 83% 线被本值拉到 75%）。env 仍可再提前（min 语义）。
	cfg := &compaction.Config{ContextWindow: windowTokens, AutoCompactRatio: compactTriggerRatio}
	if v := strings.TrimSpace(os.Getenv("ARTEX_COMPACT_TRIGGER_RATIO")); v != "" {
		if r, err := strconv.ParseFloat(v, 64); err == nil && r > 0 && r < 1 {
			cfg.AutoCompactRatio = r
		} else {
			log.Printf("[agent] 忽略无效的 ARTEX_COMPACT_TRIGGER_RATIO=%q（应为 0~1 之间的小数）", v)
		}
	}
	return cfg
}

// compactionConfigFor 是各 lane 的压缩配置入口：先取既有基线，再在 1C 旋钮
// 开关打开时按 lane/任务类别叠加宿主侧触发比（never 按模型名硬编码）。
// scope 为零值时与 compactionConfig 完全等价，一键回滚即关开关。
func compactionConfigFor(windowTokens int, scope contextKnobScope) *compaction.Config {
	return contextKnobCompactionConfig(windowTokens, scope)
}

// ---------- 1B 前缀失效归因（纯观测，源码常量白名单） ----------
//
// 只比较确定性信号：思考开关 / 推理强度 / 工具集 / context-slim；
// 首次观测无历史基线 ⇒ db.PrefixInvalidationUnobserved，绝不猜测归因。
// 本模块不触碰 opts.SystemPrompt、opts.DynamicBoundary 或任何 HTTP 头。

const (
	prefixStabilityMaxEntries = 1024
	prefixStabilityTTL        = 24 * time.Hour
)

// hashSegments / sha256Hex 是段级 hash 的唯一实现（稳定分隔符，纯函数）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hashSegments(segs []string) string {
	return sha256Hex(strings.Join(segs, "\n\n"))
}

// hashToolSet 对工具名 + 全局延迟工具名排序后求 hash，工具集顺序变化不算失效。
func hashToolSet(tools []actool.CoreTool, deferred []string) string {
	names := make([]string, 0, len(tools)+len(deferred))
	for _, t := range tools {
		if t != nil && t.Name() != "" {
			names = append(names, t.Name())
		}
	}
	for _, n := range deferred {
		if n != "" {
			names = append(names, "deferred:"+n)
		}
	}
	sort.Strings(names)
	return sha256Hex(strings.Join(names, "\n"))
}

// prefixSignature 是一次 run 里造成缓存前缀/首轮输入失效的确定性信号集合。
type prefixSignature struct {
	PrefixHash  string // 断点内稳定段指纹
	LayoutHash  string // 断点布局 + 段级 hash
	Thinking    string // thinking.type（thinking_effort 档位）
	Effort      string // reasoning_effort / effort
	ToolsHash   string // 工具集 + 全局 deferred 工具
	ContextSlim bool   // worker context-slim 是否启用
}

// classifyPrefixInvalidation 用固定优先级把「上一观测 → 本轮观测」的差异归到
// 一个白名单原因码；无历史基线或未识别差异均落 unobserved。
func classifyPrefixInvalidation(hasPrev bool, prev, cur prefixSignature, extra string) string {
	if !hasPrev {
		return db.PrefixInvalidationUnobserved
	}
	switch {
	case cur.Thinking != prev.Thinking:
		return llmrec.PrefixInvalidationThinkingEffort
	case cur.Effort != prev.Effort:
		return llmrec.PrefixInvalidationEffort
	case cur.ToolsHash != prev.ToolsHash:
		return llmrec.PrefixInvalidationToolset
	case cur.ContextSlim != prev.ContextSlim:
		return llmrec.PrefixInvalidationContextSlim
	}
	if reason := strings.TrimSpace(extra); reason != "" &&
		(reason == llmrec.PrefixInvalidationThinkingEffort ||
			reason == llmrec.PrefixInvalidationEffort ||
			reason == llmrec.PrefixInvalidationToolset ||
			reason == llmrec.PrefixInvalidationContextSlim) {
		return reason
	}
	return db.PrefixInvalidationUnobserved
}

type prefixStabilityEntry struct {
	sig    prefixSignature
	seenAt time.Time
}

var prefixStabilityTracker struct {
	mu        sync.Mutex
	m         map[string]prefixStabilityEntry
	lastSweep time.Time
}

const prefixStabilitySweepInterval = 5 * time.Minute

// observePrefixSignature 记录同一会话键的上次签名并返回本轮失效原因码。
// 进程内状态有界（TTL + 容量 FIFO 清扫，同 MEM-MAP-BOUND 纪律）。
func observePrefixSignature(key string, cur prefixSignature, extra string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return db.PrefixInvalidationUnobserved
	}
	now := time.Now()
	prefixStabilityTracker.mu.Lock()
	defer prefixStabilityTracker.mu.Unlock()
	if prefixStabilityTracker.m == nil {
		prefixStabilityTracker.m = make(map[string]prefixStabilityEntry)
	}
	// 惰性 TTL 清扫：高水位或距上次清扫 ≥5min 才全扫，避免每次 LLM 调用
	// O(1024) 遍历；容量满仍按最旧写时间 FIFO 淘汰，账本长度恒 ≤ 上界。
	if len(prefixStabilityTracker.m) >= prefixStabilityMaxEntries*3/4 ||
		now.Sub(prefixStabilityTracker.lastSweep) >= prefixStabilitySweepInterval {
		for k, e := range prefixStabilityTracker.m {
			if now.Sub(e.seenAt) > prefixStabilityTTL {
				delete(prefixStabilityTracker.m, k)
			}
		}
		prefixStabilityTracker.lastSweep = now
	}
	prev, hasPrev := prefixStabilityTracker.m[key]
	reason := classifyPrefixInvalidation(hasPrev, prev.sig, cur, extra)
	if len(prefixStabilityTracker.m) >= prefixStabilityMaxEntries && !hasPrev {
		oldest, oldestAt := "", time.Time{}
		for k, e := range prefixStabilityTracker.m {
			if oldest == "" || e.seenAt.Before(oldestAt) {
				oldest, oldestAt = k, e.seenAt
			}
		}
		if oldest != "" {
			delete(prefixStabilityTracker.m, oldest)
		}
	}
	prefixStabilityTracker.m[key] = prefixStabilityEntry{sig: cur, seenAt: now}
	return reason
}

// prefixSessionKey 给出跨轮可比的观测键：优先 transcript session id，
// 缺失时回落到 RunInfo 的确定性四元组。
func prefixSessionKey(ctx context.Context) string {
	if sid := strings.TrimSpace(transcript.SessionIDFrom(ctx)); sid != "" {
		return sid
	}
	ri := RunInfoFrom(ctx)
	if ri.TaskID > 0 || ri.ExplorationID > 0 || ri.IntentID > 0 || ri.SessionID != "" {
		return fmt.Sprintf("run-%d-%d-%d-%s", ri.TaskID, ri.ExplorationID, ri.IntentID, ri.SessionID)
	}
	return ""
}

// prefixObservationFor 汇总稳定段 hash、失效原因码与三层事件计数，
// 生成挂到 ctx 的只读观测；告警与记账并行，绝不改请求字节。
func prefixObservationFor(ctx context.Context, lane string, rep cachePrefixReport, opts *agentcore.Options, extraReason string) llmrec.PrefixObservation {
	obs := llmrec.PrefixObservation{
		BreakpointHash:     rep.LayoutHash,
		PrefixFingerprint:  rep.PrefixHash,
		InvalidationReason: db.PrefixInvalidationUnobserved,
	}
	sig := prefixSignature{PrefixHash: rep.PrefixHash, LayoutHash: rep.LayoutHash}
	if opts != nil {
		sig.Thinking = opts.Thinking
		sig.Effort = opts.ReasoningEffort
		sig.ToolsHash = hashToolSet(opts.Tools, opts.DeferredTools)
	}
	if extraReason == llmrec.PrefixInvalidationContextSlim {
		sig.ContextSlim = true
	}
	key := prefixSessionKey(ctx)
	obs.InvalidationReason = observePrefixSignature(key, sig, extraReason)
	counts := contextLayerCountsOf(key)
	obs.MicroClear, obs.Compaction, obs.Handoff = counts.MicroClear, counts.Compaction, counts.Handoff
	if !rep.Stable {
		log.Printf("[prefix-stability] lane=%s 断点前缀含逐请求易变内容（只告警不改请求）：%s", lane, strings.Join(rep.Leaks, "; "))
	}
	if obs.InvalidationReason != db.PrefixInvalidationUnobserved {
		log.Printf("[prefix-stability] lane=%s 前缀失效归因=%s（只记账不改请求）", lane, obs.InvalidationReason)
	}
	return obs
}

// FromEnv resolves the LLM provider config:
//
//	ARTEX_LLM_PROVIDER = anthropic|openai (default: inferred from keys)
//	ARTEX_LLM_MODEL    = model id        (default: per provider)
//	ARTEX_LLM_BASE_URL = endpoint        (optional)
//	ARTEX_LLM_PROXY    = proxy URL        (optional; http/https/socks5)
//	ANTHROPIC_API_KEY / OPENAI_API_KEY         = credentials
//	ANTHROPIC_API_KEY_FILE / OPENAI_API_KEY_FILE = credential file paths (takes precedence)
var (
	envKeysRead   bool
	anthKeyCached string
	oaiKeyCached  string
)

// envAPIKeys 读一次 API key 并立刻从进程环境抹掉。
//
// 抹除而非仅读取的原因同 config.PostgresDSN：norma 的 Bash 无条件继承
// os.Environ()，进程环境里留着明文 key 就等于 agent 用 env / printenv 直接读走。
// 缓存后重复调用仍能拿到值。
//
// 两个来源，文件优先（口径同 db.AdminDSN 的「文件 > 环境变量」）：
//
//	ANTHROPIC_API_KEY_FILE / OPENAI_API_KEY_FILE —— 密钥文件路径
//	ANTHROPIC_API_KEY / OPENAI_API_KEY           —— 明文环境变量
//
// 文件优先的理由：明文环境变量会留在内核保存的 exec 期环境块里（os.Unsetenv
// 只改 Go 进程那一份），同 UID 的 agent 子进程一条「cat /proc/*/environ」就
// 读得到；文件读入即烧掉，暴露窗口小得多。两个来源都在时用文件的值，环境变量
// 那份照旧被抹掉。
func envAPIKeys() (anth, oai string) {
	if envKeysRead {
		return anthKeyCached, oaiKeyCached
	}
	anthKeyCached = resolveAPIKey("ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY_FILE")
	oaiKeyCached = resolveAPIKey("OPENAI_API_KEY", "OPENAI_API_KEY_FILE")
	envKeysRead = true
	_ = os.Unsetenv("ANTHROPIC_API_KEY")
	_ = os.Unsetenv("OPENAI_API_KEY")
	return anthKeyCached, oaiKeyCached
}

// resolveAPIKey 解析单个 provider 的 key：文件来源优先于环境变量。
//
// 文件来源读不到 / 内容为空时按「该来源无 key」处理（那里已记一条只含路径的
// 日志），随后仍看环境变量——既有部署靠环境变量供给，不能因为多了文件口就
// 起不来。环境变量这一路不 TrimSpace：与改动前逐字一致（key 的空白归上游管）。
func resolveAPIKey(envName, fileName string) string {
	if path := strings.TrimSpace(os.Getenv(fileName)); path != "" {
		if key, ok := readAndBurnKeyFile(path); ok {
			if strings.TrimSpace(os.Getenv(envName)) != "" {
				log.Printf("[agent] %s 与 %s 同时设置：采用文件来源 %s，环境变量那份已丢弃",
					envName, fileName, path)
			}
			return key
		}
	}
	return os.Getenv(envName)
}

// readAndBurnKeyFile 读密钥文件，读入即把磁盘上那份抹掉。
//
// 口径同 config.readAndBurnDSNFile 与 db.readAndBurnAdminDSNFile：读入 →
// TrimSpace → 抹掉（先清零再删）。内容已在内存里，磁盘副本没有存在价值（容器里
// /app/data 之类的地方是 agent 的工作区根，agent 够得着）。
//
// 与 DSN 的两处差别：
//   - 抹不掉只告警、不阻断：docker compose 的 secret 是只读挂载，清零与删除都
//     必然失败——那是部署形态，不是错误。绝不能因此让启动失败。
//   - 内容为空不报错：缺 key 时 LLM 探测引擎本就该保持空闲，不是致命故障。
//
// ok=false 表示这个来源没有可用 key（读不到 / 内容为空）。日志只含路径，
// 绝不出现密钥的值或片段。
func readAndBurnKeyFile(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("[agent] 读取密钥文件 %q 失败（按该来源无 key 处理）：%v", path, err)
		return "", false
	}
	key := strings.TrimSpace(string(b))
	burnKeyFile(path)
	if key == "" {
		log.Printf("[agent] 密钥文件 %q 内容为空（按该来源无 key 处理）", path)
		return "", false
	}
	return key, true
}

// burnKeyFile 把磁盘上的密钥副本抹掉：先清零再删，删除失败时至少内容不在了。
//
// 抹不掉（只读挂载）只告警、不阻断启动——见 readAndBurnKeyFile 的说明。
// 日志只含路径，不含密钥内容。
func burnKeyFile(path string) {
	zeroed := false
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		if err := f.Truncate(0); err == nil {
			zeroed = true
		}
		_ = f.Close()
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		if zeroed {
			log.Printf("[agent] 密钥文件 %q 删除失败（内容已清零）：%v", path, err)
		} else {
			log.Printf("[agent] 密钥文件 %q 抹不掉（只读挂载？内容仍在盘上——docker secret 即此形态）：%v", path, err)
		}
	}
}

// ScrubSecretEnv 把 API key 从进程环境里抹掉，无论是否用得上。
//
// 必须无条件调用：FromEnv 只在「DB 里没有 LLM profile」时才会被调用，而生产部署
// 通常有 profile —— 那条路径下 env 里的明文 key 既没被读也没被抹除，而 norma 的
// Bash 子进程无条件继承 os.Environ()，agent 一条 env 就能读到。
func ScrubSecretEnv() {
	envAPIKeys()
	// 再抹一次：envAPIKeys 命中缓存时不会走到它内部的 unset，这里保证
	// 「无论是否用得上，进程环境里都不留明文 key」这条不变量。
	_ = os.Unsetenv("ANTHROPIC_API_KEY")
	_ = os.Unsetenv("OPENAI_API_KEY")
}

func FromEnv() (Config, bool) {
	prov := os.Getenv("ARTEX_LLM_PROVIDER")
	anthKey, oaiKey := envAPIKeys()

	if prov == "" {
		switch {
		case anthKey != "":
			prov = "anthropic"
		case oaiKey != "":
			prov = "openai"
		default:
			return Config{}, false
		}
	}

	c := Config{
		BaseURL: os.Getenv("ARTEX_LLM_BASE_URL"),
		Model:   os.Getenv("ARTEX_LLM_MODEL"),
		Proxy:   strings.TrimSpace(os.Getenv("ARTEX_LLM_PROXY")),
		// 默认流式;ARTEX_LLM_STREAM=false/0/off 显式关闭走非流式。
		Stream: !isFalsy(os.Getenv("ARTEX_LLM_STREAM")),
	}
	switch prov {
	case "openai":
		c.Format = llm.FormatOpenAI
		c.APIKey = oaiKey
		if c.Model == "" {
			c.Model = "gpt-4o"
		}
	case "openai-responses":
		c.Format = llm.FormatOpenAIResponses
		c.APIKey = oaiKey
		if c.Model == "" {
			c.Model = "gpt-5"
		}
	default:
		c.Format = llm.FormatAnthropic
		c.APIKey = anthKey
		if c.Model == "" {
			c.Model = "claude-opus-4-8"
		}
	}
	if c.APIKey == "" {
		return Config{}, false
	}
	return c, true
}

// ConfigFrom builds a Config from UI-provided strings (provider defaults to
// anthropic; model defaults per provider). Inputs are trimmed and the base URL
// is normalized to the API base the provider expects (the provider appends the
// endpoint path itself), so a full endpoint URL is tolerated.
func ConfigFrom(provider, model, baseURL, apiKey, proxy string) Config {
	c := Config{
		Model:   strings.TrimSpace(model),
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:  strings.TrimSpace(apiKey),
		Proxy:   strings.TrimSpace(proxy),
		Stream:  true, // 默认流式;调用方按 profile 覆盖
	}
	switch strings.TrimSpace(provider) {
	case "openai":
		c.Format = llm.FormatOpenAI
		// provider appends "/chat/completions"; tolerate a full endpoint URL.
		c.BaseURL = strings.TrimRight(strings.TrimSuffix(c.BaseURL, "/chat/completions"), "/")
		if c.Model == "" {
			c.Model = "gpt-4o"
		}
	case "openai-responses":
		c.Format = llm.FormatOpenAIResponses
		// provider appends "/responses"; tolerate a full endpoint URL.
		c.BaseURL = strings.TrimRight(strings.TrimSuffix(c.BaseURL, "/responses"), "/")
		if c.Model == "" {
			c.Model = "gpt-5"
		}
	default:
		c.Format = llm.FormatAnthropic
		// provider appends "/v1/messages".
		c.BaseURL = strings.TrimRight(strings.TrimSuffix(c.BaseURL, "/v1/messages"), "/")
		if c.Model == "" {
			c.Model = "claude-opus-4-8"
		}
	}
	return c
}

// isFalsy reports whether an env-var string explicitly requests "off". Empty or
// unrecognized → false (so an unset var keeps the streaming default).
func isFalsy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// Provider returns the short provider name ("anthropic"/"openai").
func (c Config) Provider() string {
	switch c.Format {
	case llm.FormatOpenAI:
		return "openai"
	case llm.FormatOpenAIResponses:
		return "openai-responses"
	}
	return "anthropic"
}

// NewProvider builds an llm.Provider from the config. When a rate is set, the
// limiter lives on the single provider instance — so planner + all workers +
// main agent (which share this provider) are bounded by one shared rate limit.
func (c Config) NewProvider() (llm.Provider, error) {
	client, err := quotaAwareHTTPClient(c.Proxy, c.SessionHeaderKey)
	if err != nil {
		return nil, err
	}
	lc := llm.Config{
		Format:     c.Format,
		BaseURL:    c.BaseURL,
		APIKey:     c.APIKey,
		Model:      c.Model,
		HTTPClient: client,
	}
	// 思考开关与强度两个字段各自透传(空 = 该字段不发送)。二者解耦:
	// 可只发 thinking.type、只发 effort、都发、或都不发。
	lc.ThinkingType = c.ThinkingType
	lc.ReasoningEffort = c.ReasoningEffort
	// 输出上限的字段名选择(空 = 用 max_tokens)。上限的「值」不在这里:它每轮随
	// agentcore.Options.MaxTokens 走,provider 只决定把它塞进哪个键。
	lc.MaxTokensField = c.MaxTokensField
	// 消息尾缓存断点开关(0.15.12)原样透传:provider 侧只在 anthropic 格式生效。
	lc.CacheMessages = c.CacheMessages
	// 重试参数与 SDK 同语义(次数 0=默认/负=关闭,间隔 0=指数退避/>0=固定),原样透传。
	lc.MaxRetries = c.Retry.ConnectAttempts
	lc.RetryInterval = c.Retry.ConnectInterval
	lc.EmptyResponseRetries = c.Retry.EmptyAttempts
	lc.EmptyResponseInterval = c.Retry.EmptyInterval
	if c.SharedRateLimit != nil {
		// E1 多模型：同一 profile 的多个模型变体共享同一个限流器（上游并发
		// 预算属于 key，不属于模型）。SharedRateLimit 优先于按配置新建。
		lc.RateLimit = c.SharedRateLimit
	} else if c.RatePerSecond > 0 || c.RatePerMinute > 0 {
		lc.RateLimit = &llm.RateLimit{PerSecond: c.RatePerSecond, PerMinute: c.RatePerMinute}
	}
	return llm.NewProvider(lc)
}

// IsQuotaExhaustedMessage deliberately recognizes only explicit balance,
// billing, credit, or quota-exhaustion signals. Generic 429/rate-limit text,
// authentication failures, network errors, and server failures are excluded.
var nonFailoverHTTPStatus = regexp.MustCompile(`(?:status(?:\s+code)?|http(?:\s+status)?)\s*[=:]?\s*(?:401|403|5\d\d)\b`)
var transientQuotaLimit = regexp.MustCompile(`(?i)(?:\b(?:rpm|tpm|rpd|qps)\b|quota[_\s-]*metric|rate[_\s-]*limit|too many requests|(?:requests?|tokens?)\s+(?:per|/)\s*(?:second|minute)|(?:per|/)\s*(?:second|minute)\s+(?:requests?|tokens?)|generate[_\s-]*requests[_\s-]*per[_\s-]*(?:minute|second)|tokens?[_\s-]*per[_\s-]*(?:minute|second))`)

func IsQuotaExhaustedMessage(message string) bool {
	return isQuotaExhaustedLower(strings.ToLower(message))
}

// isQuotaVetoMessage 收集所有单调的负向否决条件：一旦在扫描前缀上命中，
// 后续追加字节不可能翻案，流式扫描可立即停止。
func isQuotaVetoMessage(lower string) bool {
	// 群组预算豁免：任务大厅的群组 token 预算用尽时，错误是**平台自己**抛出的，
	// 与供应商额度无关。若不豁免，markers 里的「额度不足 / 额度已用尽」会把它
	// 误判成供应商额度耗尽 → 当前 profile 被标 quota_exhausted 并切走，
	// 既污染 task_llm_profiles（别的任务也失去这个供应商），也让群组预算的语义
	// 与供应商额度混在一起。这道检查放在最前面：标记是平台自己注入的权威信号，
	// 优先级高于任何供应商文案。
	if llmrec.IsGroupQuotaMessage(lower) {
		return true
	}
	// Authentication/authorization and provider-side 5xx failures never rotate,
	// even when a gateway happens to echo a quota-looking phrase in the body.
	if nonFailoverHTTPStatus.MatchString(lower) {
		return true
	}
	// Provider APIs frequently describe an ordinary rate limit as "quota
	// exceeded", especially Google-style responses containing a quota metric.
	// These limits recover with time and must stay on the current provider.
	return transientQuotaLimit.MatchString(lower)
}

func isQuotaExhaustedLower(lower string) bool {
	if isQuotaVetoMessage(lower) {
		return false
	}
	markers := []string{
		"insufficient_quota", "quota_exceeded", "quota exceeded", "quota exhausted",
		"exceeded your current quota", "billing_hard_limit_reached",
		"billing hard limit", "billing_not_active", "credit balance", "insufficient credit",
		"insufficient balance", "balance is too low", "payment required", "status 402",
		"余额不足", "额度不足", "额度已用尽", "欠费",
	}
	for _, marker := range markers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// gRPC RESOURCE_EXHAUSTED is overloaded for both account quota and ordinary
	// request-rate limiting. Preserve it as an explicit exhaustion signal only
	// when the same error does not identify a transient rate limit.
	return strings.Contains(lower, "resource_exhausted") &&
		!strings.Contains(lower, "rate limit") &&
		!strings.Contains(lower, "too many requests")
}

// quotaAwareTransport preserves Norma's normal retry behavior except for a 429
// whose body explicitly says the account quota/balance is exhausted. Norma's
// retry loop treats every 429 as transient; normalizing only that response to
// 402 lets a task router fail over immediately while retaining the original
// response body for provider-specific classification and audit logs.
// W4D-7：429 分支流式扫描上界提到 1MiB — 部分网关在错误 JSON 前塞入大段
// HTML/调试信息，只读 64KiB 会漏掉真正的配额文案。扫描从第一块起即按
// IsQuotaExhaustedMessage 的完整语义匹配关键字（含负向否决），但只保留前
// quotaErrorBodyHeadBytes（64KiB）作为替换后的响应体，内存有界，绝不 OOM。
const (
	maxQuotaErrorBodyBytes   = 1 << 20
	quotaErrorBodyHeadBytes  = 64 << 10
	quotaErrorScanChunkBytes = 8 << 10
	// quotaErrorScanWindowBytes 是逐块扫描的滚动上下文窗口：覆盖最长配额
	// marker 与否决正则的实际跨度（远小于 8KiB 块长），避免每块重建并小写化
	// 整个 1MiB 前缀造成 O(n²) 成本。
	quotaErrorScanWindowBytes = 1024
)

// quotaErrorUTF8Carry 返回 b 末尾最多 3 字节的不完整 UTF-8 序列；与下一块
// 拼合后再入扫描/小写化，防止 8KiB 分块割裂中文配额关键字。
func quotaErrorUTF8Carry(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return nil
	}
	cont := 0
	for cont < 3 && n-1-cont >= 0 && b[n-1-cont]&0xC0 == 0x80 {
		cont++
	}
	lead := n - 1 - cont
	if lead < 0 {
		return nil
	}
	want, ok := quotaErrorUTF8LeadLen(b[lead])
	if !ok || want <= 1+cont {
		return nil
	}
	return b[lead:]
}

func quotaErrorUTF8LeadLen(lead byte) (int, bool) {
	switch {
	case lead < 0x80:
		return 1, true
	case lead >= 0xC2 && lead <= 0xDF:
		return 2, true
	case lead >= 0xE0 && lead <= 0xEF:
		return 3, true
	case lead >= 0xF0 && lead <= 0xF4:
		return 4, true
	default:
		return 0, false
	}
}

// scanQuotaErrorBody 流式扫描 429 响应体，最多读 maxQuotaErrorBodyBytes：
// 逐块在「窗口 + 上一块不完整 UTF-8 carry」上做配额与否决判定，跨块关键字与
// 负向条件都能正确识别；只回传前 quotaErrorBodyHeadBytes 原始字节作为替换体。
func scanQuotaErrorBody(rc io.ReadCloser) (head []byte, quota bool, readErr error) {
	defer rc.Close()
	limited := io.LimitReader(rc, maxQuotaErrorBodyBytes)
	chunk := make([]byte, quotaErrorScanChunkBytes)
	var carry []byte
	var window bytes.Buffer
	for {
		n, err := limited.Read(chunk)
		if n > 0 {
			data := chunk[:n]
			if remain := quotaErrorBodyHeadBytes - len(head); remain > 0 {
				head = append(head, data[:min(n, remain)]...)
			}
			window.Write(carry)
			window.Write(data)
			lower := strings.ToLower(window.String())
			if isQuotaVetoMessage(lower) {
				// 负向否决单调：后续字节不可能翻案，立即停读。
				return head, false, nil
			}
			if isQuotaExhaustedLower(lower) {
				quota = true
			}
			// 滚动窗口收敛到尾部 quotaErrorScanWindowBytes（按 UTF-8 rune
			// 边界切），末尾最多 3 字节不完整序列留作 carry 与下一块拼合。
			b := window.Bytes()
			if len(b) > quotaErrorScanWindowBytes {
				cut := len(b) - quotaErrorScanWindowBytes
				for cut < len(b) && !utf8.RuneStart(b[cut]) {
					cut++
				}
				b = b[cut:]
			}
			carry = append(carry[:0], quotaErrorUTF8Carry(b)...)
			window.Reset()
			window.Write(b[:len(b)-len(carry)])
		}
		if err != nil {
			if err == io.EOF {
				return head, quota, nil
			}
			return head, false, err
		}
	}
}

type quotaAwareTransport struct {
	base http.RoundTripper
	// sessionHeaderKey, when non-empty, is the HTTP header name each request
	// carries; its value is the session id read from the request context. Empty
	// disables it. See Config.SessionHeaderKey.
	sessionHeaderKey string
	// proxyHostGuard marks the proxied path：目标由代理端解析，拨号守卫看不见
	// 真实目的地，故每请求在 RoundTrip 入口按 CheckURLHost 做字面预检。
	proxyHostGuard bool
}

func (t quotaAwareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.proxyHostGuard {
		if err := netguard.AgentEgress.CheckURLHost(req.URL.String()); err != nil {
			return nil, err
		}
	}
	// Custom session-id header: name is user-configured, value is THIS run's
	// session id (norma stashes it on the context via transcript.WithSessionID).
	// Stable across a session's turns and distinct across sessions — exactly what
	// a session-keyed prompt cache wants. Skipped when no session id is present.
	if t.sessionHeaderKey != "" {
		if sid := transcript.SessionIDFrom(req.Context()); sid != "" {
			req.Header.Set(t.sessionHeaderKey, sid)
		}
	}
	// When LLM recording is on, the Recorder puts a Capture on the context so the
	// raw wire bodies can be persisted. This is the only layer that still sees
	// them: norma builds the request body internally and decodes the SSE response
	// before either reaches the recorder.
	capt := llmrec.CaptureFrom(req.Context())
	// llm_record=false 时 ctx 无 Capture；此时跳过整份请求体拷贝（纯 CPU/GC 损耗，
	// capture.go SetRequest 本就是 no-op）。sessionHeaderKey 注入与 429→402 归一化
	// 逐字不变。
	if capt != nil {
		capt.SetRequest(requestBodySnapshot(req))
	}

	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	// Tee rather than read: a 200 is an SSE stream that must keep streaming. The
	// 429 branch below reads through this wrapper, so its body lands in the
	// capture before being replaced.
	resp.Body = capt.TeeResponse(resp.StatusCode, resp.Body)

	if resp.StatusCode != http.StatusTooManyRequests {
		return resp, nil
	}
	head, quota, readErr := scanQuotaErrorBody(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(head))
	resp.ContentLength = int64(len(head))
	if readErr != nil {
		return resp, nil
	}
	if quota {
		resp.StatusCode = http.StatusPaymentRequired
		resp.Status = "402 Payment Required"
	}
	return resp, nil
}

// requestBodySnapshot copies an outgoing request body without consuming it.
// norma builds every model request from a *bytes.Reader, so net/http populates
// GetBody and the copy has no effect on what gets sent.
func requestBodySnapshot(req *http.Request) string {
	if req.GetBody == nil {
		return ""
	}
	rc, err := req.GetBody()
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return ""
	}
	return string(b)
}

// redactExternalURL 剥掉 URL 的 userinfo 与 query/fragment，供错误与日志使用：
// 代理 URL 常带 user:pass@，BaseURL 常带 ?api_key=...，两者都不得进日志/前端。
func redactExternalURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return "(URL 解析失败，已省略)"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// llmURLUserInfoRe 匹配 scheme://user:pass@host 形态的 userinfo（网关错误正文里
// 也可能回显代理/端点凭据）。
var llmURLUserInfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@]+@`)

// redactWireLog 抹掉响应正文中的代理/BaseURL 原文与 URL userinfo，避免网关回显
// 被 logTestConnection 落到服务端日志。
func redactWireLog(s string, rawURLs ...string) string {
	for _, raw := range rawURLs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if clean := redactExternalURL(raw); clean != raw {
			s = strings.ReplaceAll(s, raw, clean)
		}
	}
	return llmURLUserInfoRe.ReplaceAllString(s, "$1***@")
}

func quotaAwareHTTPClient(proxy, sessionHeaderKey string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	proxy = strings.TrimSpace(proxy)
	var base http.RoundTripper
	proxyHostGuard := false
	if proxy == "" {
		transport.Proxy = nil // 留空=直连,不回退 HTTP_PROXY/HTTPS_PROXY 环境变量
		// 无代理：netguard 拨号守卫（ResolveOnce + Control）是权威判据，
		// 覆盖受限段/环回/DNS 重绑定；Transport 内部已清 Proxy。
		base = netguard.AgentEgress.Transport(nil)
	} else {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			// url.Parse 的错误串带原文，只回脱敏形态，不包 %w（避免代理凭据外泄）。
			return nil, fmt.Errorf("llm: invalid proxy %q: parse failed", redactExternalURL(proxy))
		}
		switch proxyURL.Scheme {
		case "http", "https", "socks5":
		case "":
			return nil, fmt.Errorf("llm: proxy %q missing scheme (use http://, https:// or socks5://)", redactExternalURL(proxy))
		default:
			return nil, fmt.Errorf("llm: unsupported proxy scheme %q (use http, https or socks5)", proxyURL.Scheme)
		}
		// 有代理：netguard.Policy.Transport 会把 clone.Proxy 置 nil，不能套；
		// 保留请求方/录制代理，由 quotaAwareTransport 逐请求 CheckURLHost 预检，
		// CheckRedirect 再挡跨主机跳转与 https→明文降级。
		transport.Proxy = http.ProxyURL(proxyURL)
		base = transport
		proxyHostGuard = true
	}
	return &http.Client{
		Transport: quotaAwareTransport{
			base:             base,
			sessionHeaderKey: strings.TrimSpace(sessionHeaderKey),
			proxyHostGuard:   proxyHostGuard,
		},
		CheckRedirect: netguard.AgentEgress.CheckRedirect,
	}, nil
}

// logTestConnection prints the raw HTTP status code(s) and response body of a
// connection test to the server log, so "点击测试" leaves a diagnosable trail of
// exactly what the gateway returned — 401 bodies, quota text, empty frames — not
// just the collapsed ok/err the UI shows. Bodies are clipped and URL credentials
// are redacted before logging.
func logTestConnection(c Config, capt *llmrec.Capture) {
	base := redactExternalURL(c.BaseURL)
	attempts := capt.Attempts()
	if len(attempts) == 0 {
		log.Printf("[llm-test] %s / %s @ %s — 未发出任何 HTTP 请求(配置解析或建连即失败)",
			c.Provider(), c.Model, base)
		return
	}
	for i, a := range attempts {
		log.Printf("[llm-test] %s / %s @ %s — 尝试 %d/%d HTTP %d\n响应体: %s",
			c.Provider(), c.Model, base, i+1, len(attempts), a.Status,
			clipBody(redactWireLog(a.Body, c.Proxy, c.BaseURL)))
	}
}

// clipBody trims a wire body for logging. 4K is plenty to show an error JSON or
// the head of an SSE stream while bounding a runaway response.
func clipBody(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(空)"
	}
	const max = 4096
	if len(s) > max {
		return s[:max] + fmt.Sprintf("…(截断,共 %d 字节)", len(s))
	}
	return s
}

// TestConnection makes a minimal real completion to verify the provider/model/
// endpoint/key actually work. Returns the round-trip latency and the model's
// reply text.
func TestConnection(ctx context.Context, c Config) (time.Duration, string, error) {
	prov, err := c.NewProvider()
	if err != nil {
		return 0, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// 抓取原始 wire 报文:连接测试最需要看到的就是网关到底回了什么(状态码+响应体),
	// 而 norma 把响应解码成 StreamEvent 后这些就没了。quotaAwareTransport 会在
	// context 里找到这个 Capture 并填入每次 HTTP 尝试的状态码与 body。
	ctx, capt := llmrec.NewCapture(ctx)
	defer logTestConnection(c, capt)
	// 连接测试是一条单发路径,不经过 agentcore 的会话循环,因此没人往 context 上挂
	// session id。对配了 SessionHeaderKey 的端点(如 opencode zen 强制要求
	// x-opencode-session 头,缺了直接 400 MissingSessionID),这会导致"对话正常、
	// 点击测试却 400"的落差。这里补挂一个一次性随机 session id,让测试与真实对话走同
	// 一套发头逻辑;未配 SessionHeaderKey 的端点不读它,无副作用。
	ctx = transcript.WithSessionID(ctx, "conntest-"+transcript.NewSessionID())
	start := time.Now()
	// MaxTokens 要给足：推理模型(如 deepseek-v4-pro)在给出答案前会先产出一大段
	// 思考(实测对一句 "ping" 也能烧 ~2900 token)。若只给 32,模型会一直卡在"思考阶段"
	// 就撞到输出上限(finish=length)、被截断,连接测试虽仍算通(err=nil)但显示成
	// "已中断/length/resume" 一团糟。给足预算让它把 OK 干净吐完(finish=stop)。
	// EscalateMaxTokens 保持 false:不因截断而抬额重试,避免 resume 循环空烧。
	reply, err := agentcore.Run(ctx, agentcore.Options{
		Provider:       prov,
		SystemPrompt:   []string{"你是连接测试。直接输出两个字符 OK 即可，不要思考、不要解释、不要别的。"},
		PermissionMode: acperm.ModeBypass,
		MaxTurns:       1,
		MaxTokens:      8192,
		NonStreaming:   !c.Stream, // 用该 profile 的真实收发模式做连接测试
	}, "ping")
	lat := time.Since(start)
	if err != nil {
		return lat, "", err
	}
	// err==nil 还不够：请求通了但模型一个字都不吐的情况真实存在(思考把预算烧光、
	// 正文被安全策略吞掉、兼容层把 content 丢了)。这种配置在会话里就是"不回话",
	// 测试却报成功——正是本项要消除的落差。没有可见正文一律判失败。
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return lat, "", fmt.Errorf("模型无回复内容（请求已通，但未返回任何文本）")
	}
	return lat, reply, nil
}
