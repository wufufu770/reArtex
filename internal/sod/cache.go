package sod

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
)

// cacheKeyVersion 是缓存键的版本串。
//
// 为什么带版本：键的构成会演进（多一个分量、改一个口径）。版本串一变 ⇒ 旧键
// 全部 miss ⇒ 老结果不会被新口径复用。少了它，改口径的那一刻就有一批按旧
// 口径算出来的结果继续被命中。
const cacheKeyVersion = "sod-normalizer-v3"

// Cache 是规整结果的进程内有界 LRU 缓存。
//
// ⚠️ **只缓存规整结果，绝不缓存裁决** —— 裁决依赖实时状态（额度 / 熔断 /
// scope 行 / finding 证据），缓存裁决 = 用过期状态放行。每一次调用都重跑
// 全部五道检查（见 chain.go 的 PreToolUse）。
//
// 无 TTL：失效靠键里的 scope_digest / task_id / prompt_digest。TTL 会引入
// 「同一命令在不同时间得到不同结论」的不确定性 —— 而这个缓存的全部价值就是
// 「同样的动作得到同样的规整结果」。
type Cache struct {
	mu sync.Mutex
	// CARD-07：精确键与模式键分池，避免高基数精确键把模式键挤出 LRU；
	// 键前缀 "pattern:" 标识模式池，其余进精确池（旧调用方 API 不变）。
	exactMax       int
	patternMax     int
	exactOrder     *list.List
	exactEntries   map[string]*list.Element
	patternOrder   *list.List
	patternEntries map[string]*list.Element
	// promptDigest 是规整提示词的摘要（缓存键的一个分量）。
	//
	// 为什么挂在缓存上而不是每次现算：它必须与「写缓存时的规整器」是同一份
	// 提示词。构造时注入 ⇒ 键与内容同源；现算则要求每次调用都拿着同一份
	// 提示词，调用方一旦换了提示词却忘了换缓存，就会命中旧结果。
	promptDigest string
}

// cacheEntry 是缓存里的一条规整结果。
type cacheEntry struct {
	key string
	val NormalizerResult
}

// NewCache 构造缓存。
//
// maxEntries <= 0 ⇒ 退化成 1 条（仍然可用，只是几乎不缓存）。
//
// ⚠️ promptDigest 由构造时注入（而不是每次现算）：它是「这份缓存属于哪个
// 规整器」的标识，与键的其余分量同源。选定这一种形态并在测试里钉住。
func NewCache(maxEntries int, promptDigest string) *Cache {
	if maxEntries <= 0 {
		maxEntries = 1
	}
	return &Cache{
		exactMax:       maxEntries,
		patternMax:     maxEntries * 4,
		exactOrder:     list.New(),
		exactEntries:   map[string]*list.Element{},
		patternOrder:   list.New(),
		patternEntries: map[string]*list.Element{},
		promptDigest:   promptDigest,
	}
}

// Key 算缓存键。
//
// ⚠️ **必须**包含：版本串、工具名、载荷摘要、task_id、scope_digest、
// source_agent、提示词摘要。**scope_digest 缺失 = 范围旁路** —— 一个「范围
// 收紧前生成的规整结果」会被范围收紧后复用。
//
// 分量之间用 NUL 分隔：七个分量都是自由文本（agent key、工具名），不带分隔
// 符的话 ("a", "bc") 与 ("ab", "c") 会撞成同一个键。
func (c *Cache) Key(toolName, payloadDigest string, taskID int64, scopeDigest, sourceAgent string) string {
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(cacheKeyVersion)
	write(toolName)
	write(payloadDigest)
	write(strconv.FormatInt(taskID, 10))
	write(scopeDigest)
	write(sourceAgent)
	write(c.promptDigest)
	return hex.EncodeToString(h.Sum(nil))
}

// PatternKey 算「模式键」（方案 v10 §14 R2 —— 模式级规整缓存）：
//
//	模式键 = tool + "|" + shape + "|" + hostOf(payload) + "|" + method
//
// （键本体仍是 NUL 分量 + SHA-256，与精确键同一套构造；"pattern" 哨兵分量把
// 两种键的分量序列区分开，防形状巧合对撞。）
//
// 【严格 fail-closed】只有 patternShape 判定为单目标只读安全形态（Bash 仅
// !fastPathDenied 且 DeterministicFastPath 已判定的 curl GET/HEAD、nmap
// -sn/-p、dig/nslookup/whois/host；WebFetch 仅单 URL 只读 GET/HEAD）才生成
// 模式键。带 body / 管道 / 重定向 / 复合段 / 未知旗 / 多目标的载荷一律返回
// ("", false) ⇒ 必须走 LLM 规整，且 chain.go normalize 因 hasPattern=false
// 不会把模型的 AnomalyFlag / MultiIntent 结论写进模式池。
//
// 与精确键（Key）的差别：不含载荷摘要 / task_id / scope_digest / source_agent
// —— 同工具、同只读形态、同目标 host、同方法的【不同载荷】共享同一条规整结果。
// 为什么这是安全的：缓存里只有【规整结果】（结构化意图线索），没有裁决 —— 闸门
// 每次调用都重跑全部五道检查，scope 用【本次载荷】提取出的 host 判实时范围（键
// 里的 host 与意图的 TargetHint 出自同一个确定性提取函数 fastPathTargetHint ⇒
// 判的就是本次连接目标），熔断 / 额度 / tier2 读实时状态。模式命中改变的只是
// 「要不要再问一次模型」，不是任何一道检查的输入。
//
// shape 分量由既有确定性提取器产出（无 LLM 产出），确保同 host 的不同命令形态
// 不共用模式结果。host 提取不到 ⇒ 无模式键（ok=false）。promptDigest 仍在键里：
// 规整提示词一变，模式缓存与精确缓存一起失效。
func (c *Cache) PatternKey(toolName string, payload []byte) (string, bool) {
	// CARD-07 + 审计 B P1：非单目标只读安全形态绝不生成模式键（fail-closed）。
	shape, ok := patternShape(toolName, payload)
	if !ok {
		return "", false
	}
	host := fastPathTargetHint(toolName, payload)
	if host == "" {
		return "", false
	}
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(cacheKeyVersion)
	write("pattern")
	write(toolName)
	write(shape)
	write(host)
	write(fastPathMethod(toolName, payload))
	write(c.promptDigest)
	return "pattern:" + hex.EncodeToString(h.Sum(nil)), true
}

// pool 按 key 前缀路由到精确池或模式池。
func (c *Cache) pool(key string) (*list.List, map[string]*list.Element, int) {
	if strings.HasPrefix(key, "pattern:") {
		return c.patternOrder, c.patternEntries, c.patternMax
	}
	return c.exactOrder, c.exactEntries, c.exactMax
}

// Get 取一条规整结果（命中则把它移到所在池队尾，维持 LRU 序）。
func (c *Cache) Get(key string) (NormalizerResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	order, entries, _ := c.pool(key)
	el, ok := entries[key]
	if !ok {
		return NormalizerResult{}, false
	}
	order.MoveToBack(el)
	return el.Value.(*cacheEntry).val, true
}

// Put 写一条规整结果，所在池超上限时淘汰该池队首（精确与模式互不挤占）。
func (c *Cache) Put(key string, v NormalizerResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	order, entries, max := c.pool(key)
	if el, ok := entries[key]; ok {
		el.Value.(*cacheEntry).val = v
		order.MoveToBack(el)
		return
	}
	el := order.PushBack(&cacheEntry{key: key, val: v})
	entries[key] = el
	for order.Len() > max {
		front := order.Front()
		if front == nil {
			break
		}
		order.Remove(front)
		delete(entries, front.Value.(*cacheEntry).key)
	}
}

// Len 返回当前条目数（测试与观测用，含两个池）。
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.exactEntries) + len(c.patternEntries)
}

// PatternLen 返回模式池条目数（观测用）。
func (c *Cache) PatternLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.patternEntries)
}
