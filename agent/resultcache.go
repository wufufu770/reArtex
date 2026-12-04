package agent

// G-05 确定性结果缓存（严格分类，白名单制）——重复的只读工具调用零执行零重
// 推理成本。三条铁律（卡面口径）：
//
//  1. 默认拒绝：只有 resultCacheAllowlist 里的工具可缓存（初始 3 个已核对的
//     只读工具；扩白名单 = 改代码常量 + 评审，不接受运行时热改）；其余一律
//     ResultCacheNonCacheable；被 agent/sensitive_result.go 判定为敏感输出
//     的工具一律 ResultCacheNever。
//  2. 命中 ≠ 跳过安全检查：缓存壳插在 enforceToolPolicy 内侧（CheckPermissions
//     在更外层先行）——命中跳过的只是「重复执行」，读权限收紧后命中照样被拒。
//  3. 内容防线：写缓存前扫输出，命中秘密模式（私钥/AWS key/通用令牌赋值）
//     静默丢弃并记 meter——「缓存未命中」不是故障，不报错不打断。
//
// 键复用 loopguard 的 loopSignature（工具名 + 键排序 canonical 参数 JSON 的
// SHA-256，H-03 同源）；值 = 完整内容块 JSON + cached_at + ttl；进程内
// sync.Map + 条目上限（量大了再落库，不一步到位）。

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// ResultCacheClass 是结果缓存的严格分类。
type ResultCacheClass int

const (
	ResultCacheNever      ResultCacheClass = iota // 永不缓存（含敏感工具）
	ResultCacheNonCacheable                        // 默认：不缓存（白名单外）
	ResultCacheCacheable                           // 白名单：可缓存
)

// resultCacheAllowlist 是唯一可缓存的白名单：工具名 → TTL（只读查询 15 分钟，
// 静态按需加载 60 分钟）。名单以 agent/tools.go 等的实际注册名为准，逐一核对：
//   - node_detail  —— readExpTool 只读，按 id 取探索节点完整内容（节点正文
//     append-only，15 分钟内的状态漂移由 TTL 兜底）；
//   - list_goals   —— readExpTool 只读，目标节点清单；
//   - strategy_get —— readExpTool 只读、defaultUnbound，策略正文按 id 静态
//     加载（learn 才 bump version）——静态分析档 60 分钟。
//   - （expand_digest 虽只读语义但注册为 writeExpTool——写入面注册的工具不进
//     白名单，宁缺勿滥。）
var resultCacheAllowlist = map[string]time.Duration{
	"node_detail": 15 * time.Minute,
	"list_goals":  15 * time.Minute,
	"strategy_get": 60 * time.Minute,
}

// resultCacheMaxEntries 是进程内缓存的条目上限（超限后放弃写入——缓存是纯
// 优化层，丢写入只是回退成真执行）。
const resultCacheMaxEntries = 512

// classifyResultCache 判定工具结果的可缓存类别（sensitive_never 优先级最高）。
func classifyResultCache(tool string) ResultCacheClass {
	if isSensitiveResultTool(tool) { // 复用 agent/sensitive_result.go 的现有判定
		return ResultCacheNever
	}
	if _, ok := resultCacheAllowlist[tool]; ok {
		return ResultCacheCacheable
	}
	return ResultCacheNonCacheable
}

// resultCacheEntryPatterns 是输出内容扫描的秘密模式表（代码常量；命中即静默
// 丢弃不入缓存——宁可反复真执行，也不让凭据落进跨会话共享的进程内缓存）。
// 扩表 = 改代码 + 评审，与白名单同纪律。
var resultCacheSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),         // 私钥 PEM
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),                           // AWS AccessKeyId
	regexp.MustCompile(`ghp_[A-Za-z0-9]{30,}`),                       // GitHub PAT
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),               // Slack token
	regexp.MustCompile(`(?i)(api[_-]?key|secret|passwd|password|token)\s*[=:]\s*["']?[A-Za-z0-9+/_.-]{16,}`), // 通用令牌赋值
}

// resultCacheOutputHasSecret 报告输出是否命中秘密模式（静默丢弃的判据）。
func resultCacheOutputHasSecret(output []byte) bool {
	for _, re := range resultCacheSecretPatterns {
		if re.Match(output) {
			return true
		}
	}
	return false
}

// resultCacheEntry 是一条缓存（完整内容块的 JSON + 时间 + TTL）。
type resultCacheEntry struct {
	Content  json.RawMessage `json:"content"`
	CachedAt time.Time       `json:"cached_at"`
	TTL      time.Duration   `json:"ttl"`
}

// ResultCache 是进程内确定性结果缓存。
type ResultCache struct {
	m     sync.Map
	size  atomic.Int64
	hits  sync.Map // tool -> *atomic.Int64（命中计数）
	drops sync.Map // tool -> *atomic.Int64（秘密丢弃计数）
}

func (c *ResultCache) key(tool string, args json.RawMessage) string {
	return loopSignature(tool, args) // 与 H-03 loopguard 共用规范化 + SHA-256
}

func (c *ResultCache) count(m *sync.Map, tool string) {
	v, _ := m.LoadOrStore(tool, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

// get 取一条未过期缓存；返回内容块与指纹前 8 位。
func (c *ResultCache) get(tool string, args json.RawMessage) ([]llm.ContentBlock, string, bool) {
	if classifyResultCache(tool) != ResultCacheCacheable {
		return nil, "", false
	}
	k := c.key(tool, args)
	v, ok := c.m.Load(k)
	if !ok {
		return nil, "", false
	}
	e := v.(resultCacheEntry)
	if time.Since(e.CachedAt) > e.TTL {
		c.m.Delete(k)
		c.size.Add(-1)
		return nil, "", false
	}
	var blocks []llm.ContentBlock
	if err := json.Unmarshal(e.Content, &blocks); err != nil {
		c.m.Delete(k)
		c.size.Add(-1)
		return nil, "", false
	}
	c.count(&c.hits, tool)
	return blocks, k[:8], true
}

// put 写一条缓存（白名单外/错误结果/带 Extra 注入的结果/命中秘密模式均不写）。
func (c *ResultCache) put(tool string, args json.RawMessage, res actool.Result) {
	if classifyResultCache(tool) != ResultCacheCacheable || res.IsError || len(res.Extra) > 0 {
		return
	}
	b, err := json.Marshal(res.Content)
	if err != nil {
		return
	}
	if resultCacheOutputHasSecret(b) {
		// 静默丢弃并记 meter：这不是故障，只是这次不缓存。
		c.drop(tool)
		return
	}
	if c.size.Load() >= resultCacheMaxEntries {
		return
	}
	k := c.key(tool, args)
	if _, loaded := c.m.LoadOrStore(k, resultCacheEntry{Content: b, CachedAt: time.Now(), TTL: resultCacheAllowlist[tool]}); !loaded {
		c.size.Add(1)
	}
}

func (c *ResultCache) drop(tool string) {
	v, _ := c.drops.LoadOrStore(tool, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

// globalResultCache 是进程级唯一实例（工具结果跨 run 共享——同一平台进程内
// 相同只读查询天然同答）。
var globalResultCache = NewResultCache()

// NewResultCache 建空缓存（测试隔离用；生产路径用 globalResultCache）。
func NewResultCache() *ResultCache { return &ResultCache{} }

// ResultCacheStat 是单工具的缓存观测（G-08 优化顾问消费）。
type ResultCacheStat struct {
	Hits, SecretDrops int64
}

// SnapshotResultCacheStats 返回各工具命中/丢弃计数的快照（副本）。
func SnapshotResultCacheStats() map[string]ResultCacheStat {
	out := map[string]ResultCacheStat{}
	globalResultCache.hits.Range(func(k, v any) bool {
		s := out[k.(string)]
		s.Hits = v.(*atomic.Int64).Load()
		out[k.(string)] = s
		return true
	})
	globalResultCache.drops.Range(func(k, v any) bool {
		s := out[k.(string)]
		s.SecretDrops = v.(*atomic.Int64).Load()
		out[k.(string)] = s
		return true
	})
	return out
}

// resultCachedTool 是缓存壳装饰器：白名单工具在命中时直返缓存内容（附
// cached 标注块），否则执行真实工具并尝试写缓存。
type resultCachedTool struct{ actool.CoreTool }

// cachedResultMarker 是命中标注文本块：模型可见「这是缓存」+ 指纹前 8 位
// （卡面「cached:true, cache_key:<前8位>」；actool.Result 无元数据通道，
// 以追加块落地——首个内容块逐字节不变，「返回内容一致」验收按块级口径）。
func cachedResultMarker(key8 string) llm.ContentBlock {
	return llm.TextBlock("\n\n[cached=true cache_key=" + key8 + "]")
}

func (w *resultCachedTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	if classifyResultCache(w.Name()) != ResultCacheCacheable {
		return w.CoreTool.Call(ctx, in, tc)
	}
	if blocks, key8, ok := globalResultCache.get(w.Name(), in); ok {
		return actool.Result{Content: append(blocks, cachedResultMarker(key8))}, nil
	}
	res, err := w.CoreTool.Call(ctx, in, tc)
	if err == nil && !res.IsError {
		globalResultCache.put(w.Name(), in, res)
	}
	return res, err
}

// resultCacheWrap 给工具套缓存壳。装饰位置在 enforceToolPolicy 内侧
//（agent/assembly.go）：权限判定先行，命中不绕过任何安全检查。
func resultCacheWrap(t actool.CoreTool) actool.CoreTool { return &resultCachedTool{CoreTool: t} }
