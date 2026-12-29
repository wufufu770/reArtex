package agent

// G-05 确定性结果缓存（严格分类，白名单制）——重复的只读工具调用零执行零重
// 推理成本。四条铁律：
//
//  1. 默认拒绝：只有 resultCacheAllowlist 里的工具可缓存（扩白名单 = 改代码
//     常量 + 评审，不接受运行时热改）；其余一律 ResultCacheNonCacheable；
//     被 agent/sensitive_result.go 判定为敏感输出的一律 ResultCacheNever。
//  2. 键必须绑定运行身份：工具名 + 任务身份（RunInfo.TaskID）+ 调用方角色
//     （AgentKeyFrom(ctx)）+ 规范化参数。任一身份在调用上下文中取不到 ⇒ 完全
//     绕过缓存（不读、不写），绝不退化成共享的 "unknown" 键。命中时跳过的是
//     工具处理器内部的可见性与角色投影校验，因此键必须与这些校验的输入同界。
//  3. 范围/状态敏感的工具不进白名单：node_detail（任务范围可见性 + planner
//     fact 分级投影）与 strategy_get（状态/版本会变）在范围指纹/版本换键机制
//     落地前不缓存；命中仍先经 enforceToolPolicy，但那只保留读权限判定。
//  4. 内容防线：写缓存前扫输出，命中秘密模式（私钥/AWS key/通用令牌赋值）
//     静默丢弃并记 meter——「缓存未命中」不是故障，不报错不打断。
//
// 键 = SHA-256(工具名 + taskID + role + 键排序 canonical 参数 JSON)；值 = 完整
// 内容块 JSON + cached_at + ttl + 身份字段（get 时二次比对）；进程内 sync.Map
// + 条目上限（量大了再落库，不一步到位）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// ResultCacheClass 是结果缓存的严格分类。
type ResultCacheClass int

const (
	ResultCacheNever        ResultCacheClass = iota // 永不缓存（含敏感工具）
	ResultCacheNonCacheable                         // 默认：不缓存（白名单外）
	ResultCacheCacheable                            // 白名单：可缓存
)

// resultCacheAllowlist 是唯一可缓存的白名单：工具名 → TTL。名单以
// agent/tools.go 等的实际注册名为准，逐一核对：
//   - list_goals —— readExpTool 只读；读实现是 ListByKind(KindGoal)（仅按本
//     探索图归属过滤，不做资产范围过滤，goal 也不是资产锚定节点），因此输出只
//     依赖任务身份，配合「taskID + 角色」键可安全保留 15 分钟加速。
//   - node_detail —— 移出白名单：受任务范围可见性（GetNodeWithSourcesVisible）
//     与角色投影（planner 对非 candidate fact 剥 detail/evidence）双重约束，
//     缓存命中会跳过 Call 内部这两项校验；在范围指纹机制就绪前不缓存。
//   - strategy_get —— 移出白名单：策略可被置 retired/quarantined 或 bump
//     version，缓存命中会直接返回旧状态/旧正文；缓存装饰器只拿到 CoreTool、
//     没有 ToolSet/DB 句柄，无法在 get/put 时做状态+版本换键，按卡面 fallback
//     移出，消除陈旧窗口。
//   - （expand_digest 虽只读语义但注册为 writeExpTool——写入面注册的工具不进
//     白名单，宁缺勿滥。）
var resultCacheAllowlist = map[string]time.Duration{
	"list_goals": 15 * time.Minute,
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
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),                                                 // 私钥 PEM
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),                                                                   // AWS AccessKeyId
	regexp.MustCompile(`ghp_[A-Za-z0-9]{30,}`),                                                               // GitHub PAT
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),                                                       // Slack token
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

// resultCacheEntry 是一条缓存（完整内容块的 JSON + 时间 + TTL + 身份副本）。
// TaskID/AgentKey 在 get 时与调用身份二次比对，防御键构建遗漏导致的串用。
// Gen 是写入时该任务的缓存代际号：evict 先翻代再删条目，get 拒绝代际过期的
// 陈旧条目，杜绝「evict 前开始的读在 evict 后 put 把旧状态写回」。
type resultCacheEntry struct {
	Tool     string          `json:"tool"`
	Content  json.RawMessage `json:"content"`
	CachedAt time.Time       `json:"cached_at"`
	TTL      time.Duration   `json:"ttl"`
	TaskID   int64           `json:"task_id"`
	AgentKey string          `json:"agent_key"`
	Gen      uint64          `json:"gen"`
}

// resultCacheIdentity 是缓存键的运行身份：任务身份 + 调用方角色。
// 任一缺失都视为无身份（fail-closed：完全绕过缓存）。
type resultCacheIdentity struct {
	TaskID   int64
	AgentKey string
}

func (id resultCacheIdentity) valid() bool {
	return id.TaskID > 0 && id.AgentKey != ""
}

// resultCacheIdentityFrom 从调用上下文取缓存键身份（taskID 取自 RunInfo，
// 角色取自 WithAgentKey）。取不全返回 false ⇒ 调用方必须绕过缓存。
func resultCacheIdentityFrom(ctx context.Context) (resultCacheIdentity, bool) {
	if ctx == nil {
		return resultCacheIdentity{}, false
	}
	id := resultCacheIdentity{
		TaskID:   RunInfoFrom(ctx).TaskID,
		AgentKey: AgentKeyFrom(ctx),
	}
	if !id.valid() {
		return resultCacheIdentity{}, false
	}
	return id, true
}

// ResultCache 是进程内确定性结果缓存。
type ResultCache struct {
	m     sync.Map
	size  atomic.Int64
	hits  sync.Map // tool -> *atomic.Int64（命中计数）
	drops sync.Map // tool -> *atomic.Int64（秘密丢弃计数）
	gen      sync.Map // taskID -> *atomic.Uint64（写后失效的代际号）
	genCount atomic.Int64
}

// generation 返回某任务的当前缓存代际号（首次访问时建 0 代）。
func (c *ResultCache) generation(taskID int64) *atomic.Uint64 {
	if v, ok := c.gen.Load(taskID); ok {
		return v.(*atomic.Uint64)
	}
	// P2-19：无在途缓存结果时清扫陈旧代际条目，避免历史 taskID 无限堆积；
	// 有缓存结果时不淘汰，防止代际号重置导致旧结果被误命中。
	if c.size.Load() == 0 && c.genCount.Load() > 8192 {
		removed := 0
		c.gen.Range(func(k, _ any) bool {
			c.gen.Delete(k)
			c.genCount.Add(-1)
			removed++
			return removed < 1024
		})
	}
	v, loaded := c.gen.LoadOrStore(taskID, &atomic.Uint64{})
	if !loaded {
		c.genCount.Add(1)
	}
	return v.(*atomic.Uint64)
}

func (c *ResultCache) key(tool string, id resultCacheIdentity, args json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte("resultcache-v2"))
	h.Write([]byte{0})
	h.Write([]byte(tool))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(id.TaskID, 10)))
	h.Write([]byte{0})
	h.Write([]byte(id.AgentKey))
	h.Write([]byte{0})
	h.Write(loopCanonicalJSON(args)) // 与 H-03 loopguard 共用 canonical 参数规范化
	return hex.EncodeToString(h.Sum(nil))
}

func (c *ResultCache) count(m *sync.Map, tool string) {
	v, _ := m.LoadOrStore(tool, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

// get 取一条未过期缓存；返回内容块与指纹前 8 位。身份缺失或条目身份与
// 调用身份不一致一律 miss（不触碰条目）。
func (c *ResultCache) get(tool string, id resultCacheIdentity, args json.RawMessage) ([]llm.ContentBlock, string, bool) {
	if !id.valid() || classifyResultCache(tool) != ResultCacheCacheable {
		return nil, "", false
	}
	k := c.key(tool, id, args)
	v, ok := c.m.Load(k)
	if !ok {
		return nil, "", false
	}
	e := v.(resultCacheEntry)
	if e.TaskID != id.TaskID || e.AgentKey != id.AgentKey {
		return nil, "", false // 身份二次比对：键构建遗漏/损坏条目不得出货
	}
	if e.Gen != c.generation(id.TaskID).Load() {
		// 代际已翻（evict 后旧读的迟到写入）：删掉陈旧条目，重新执行。
		if _, loaded := c.m.LoadAndDelete(k); loaded {
			c.size.Add(-1)
		}
		return nil, "", false
	}
	if time.Since(e.CachedAt) > e.TTL {
		// 仅当确实从 map 删掉了条目才递减 size：与 evict 并发命中同键时
		// LoadAndDelete 只有一方 loaded=true，杜绝双减下溢与 512 上限失守。
		if _, loaded := c.m.LoadAndDelete(k); loaded {
			c.size.Add(-1)
		}
		return nil, "", false
	}
	var blocks []llm.ContentBlock
	if err := json.Unmarshal(e.Content, &blocks); err != nil {
		if _, loaded := c.m.LoadAndDelete(k); loaded {
			c.size.Add(-1)
		}
		return nil, "", false
	}
	c.count(&c.hits, tool)
	return blocks, k[:8], true
}

// put 写一条缓存（身份缺失/白名单外/错误结果/带 Extra 注入的结果/命中秘密
// 模式均不写）。可选的 gen 是读开始前抓到的代际号；evict 已翻代则拒绝写入旧状态。
func (c *ResultCache) put(tool string, id resultCacheIdentity, args json.RawMessage, res actool.Result, gen ...uint64) {
	if !id.valid() || classifyResultCache(tool) != ResultCacheCacheable || res.IsError || len(res.Extra) > 0 {
		return
	}
	entryGen := c.generation(id.TaskID).Load()
	if len(gen) > 0 {
		entryGen = gen[0]
	}
	if c.generation(id.TaskID).Load() != entryGen {
		return // 读在 evict 前开始：旧状态不得回写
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
	k := c.key(tool, id, args)
	if _, loaded := c.m.LoadOrStore(k, resultCacheEntry{
		Tool:     tool,
		Content:  b,
		CachedAt: time.Now(),
		TTL:      resultCacheAllowlist[tool],
		TaskID:   id.TaskID,
		AgentKey: id.AgentKey,
		Gen:      entryGen,
	}); !loaded {
		c.size.Add(1)
	}
}

func (c *ResultCache) drop(tool string) {
	v, _ := c.drops.LoadOrStore(tool, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

// evict 淘汰指定 (tool, taskID) 的全部缓存条目（跨角色/参数）。
//
// G3-c 写后失效：list_goals 有 15 分钟 TTL，键不含 content_version，全仓也没有
// 其它失效通道；planner 标完目标不可达后若同参重读 list_goals 会拿到旧状态并
// 重新派活。drop() 只是计数 meter，不是淘汰，所以这里单独做 Range+Delete。
func (c *ResultCache) evict(tool string, taskID int64) {
	// 先翻代再删条目：此后任何旧代际的 put 都不得把写前读到的旧状态写回；
	// 即使极端竞态下旧条目漏进 map，get 也会按 Gen 拒绝并清掉。
	c.generation(taskID).Add(1)
	c.m.Range(func(k, v any) bool {
		e, ok := v.(resultCacheEntry)
		if !ok {
			return true
		}
		if e.Tool == tool && e.TaskID == taskID {
			if _, loaded := c.m.LoadAndDelete(k); loaded {
				c.size.Add(-1)
			}
		}
		return true
	})
}

// invalidateResultCache 是包内可调用的失效入口：淘汰全局缓存里 (tool, taskID)
// 的条目。taskID 非法（<=0）时不动作。
func invalidateResultCache(tool string, taskID int64) {
	if taskID <= 0 {
		return
	}
	globalResultCache.evict(tool, taskID)
}

// InvalidateGoalsResultCache 供 server 人工 CRUD 改 goal 节点后调用，幂等淘汰
// 指定任务的 list_goals 结果缓存（15 分钟 TTL，键不含 content_version）。
func InvalidateGoalsResultCache(taskID int64) {
	invalidateResultCache("list_goals", taskID)
}

// globalResultCache 是进程级唯一实例；条目按 (taskID, role, 工具, 参数) 隔离，
// 严禁同一查询跨任务/跨角色复用（工具输出依赖任务范围、角色投影与数据状态）。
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
	id, ok := resultCacheIdentityFrom(ctx)
	if !ok {
		// fail-closed：缺 taskID 或角色 ⇒ 不读不写，直接真执行。
		return w.CoreTool.Call(ctx, in, tc)
	}
	// 读开始前抓代际号：若其后发生写后失效，这次真执行的结果不得回写缓存。
	gen := globalResultCache.generation(id.TaskID).Load()
	if blocks, key8, ok := globalResultCache.get(w.Name(), id, in); ok {
		return actool.Result{Content: append(blocks, cachedResultMarker(key8))}, nil
	}
	res, err := w.CoreTool.Call(ctx, in, tc)
	if err == nil && !res.IsError {
		globalResultCache.put(w.Name(), id, in, res, gen)
	}
	return res, err
}

// resultCacheWrap 给工具套缓存壳。装饰位置在 enforceToolPolicy 内侧
// （agent/assembly.go）：工具层权限判定先行，但命中会跳过工具处理器内部的
// 范围可见性与角色投影校验——因此键必须绑定 (taskID, role)，且范围/状态
// 敏感工具不进白名单（见 resultCacheAllowlist 注释）。
func resultCacheWrap(t actool.CoreTool) actool.CoreTool { return &resultCachedTool{CoreTool: t} }
