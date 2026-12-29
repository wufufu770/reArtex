// Package cveintel 提供对 reartex-cve-mcp sidecar 的最小只读客户端（B-01D）。
//
// 形态：经 B-01B 的无状态 Streamable HTTP MCP /mcp 面发 tools/call（与
// server/amber_client.go 同款 JSON-RPC 信封），只封装 lookup / search /
// match-component（含 B-03D ranges 纯求值）/ sync-status 四个只读方法——
// 不实现 sync、不写表、不引入本地 SQLite；版本精判不在单体复制（B-05 判定
// 归 sidecar 的 version 包，经 B-03D 同一 handler 调用）。
//
// 端点纪律（防 SSRF）：New 只接受明确受控的 http(s) 端点——scheme 必须
// http/https、host 必填、拒绝 userinfo/query/fragment；loopback 允许（sidecar
// 同机部署是本客户端的设计目标，与 agent 出网限制不同层：本客户端不消费
// agent 可控 URL，只消费运维配置的固定端点）。地址来自调用方（CVE_MCP_URL
// 经 URLFromEnv 提供），不写死。
//
// 错误模型（有类型）：ErrUnavailable（超时/连接失败/5xx/429——上游不健康，
// 调用方应降级为 unavailable 语义，绝不伪造空结果）、ErrProtocol（非 JSON/
// content-type 错/信封坏/工具级 is_error）、ErrTooLarge（响应超上限）、
// ErrIncompatible（schema_version 非 cve_intel.v1——lookup 面）。所有错误
// 文本不含 token（请求本身零凭据头，服务是本机只读面）。
//
// 响应校验（卡要求 6）：content-type 必须 application/json；响应体经
// LimitReader 硬上限；lookup 输出校验 schema_version==cve_intel.v1；search
// 列表项要求 cve_id 非空（search 面是存储形态列表——无 schema_version 键，
// 如实按 legacy 形态校验，B-03C 边界既定）。
package cveintel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/netguard"
)

// 契约与上限常量。
const (
	// SchemaVersion 是 cve_intel.v1 冻结契约版本（与 sidecar contract.go 同值
	// ——双端各自持有常量，跨模块不 import）。
	SchemaVersion = "cve_intel.v1"
	// DefaultTimeout 是单请求缺省超时。
	DefaultTimeout = 5 * time.Second
	// MaxResponseBytes 是响应体硬上限（lookup 全量记录 + search 列表均远小于此）。
	MaxResponseBytes = 8 << 20
	// cacheTTL 是进程内结果缓存的存活时间。
	cacheTTL = 5 * time.Minute
	// cacheMaxEntries 是结果缓存的条目上限（超限时先清过期、再按插入序号驱逐）。
	cacheMaxEntries = 512
	// SharedCacheTTL 是按「组件名 + 精确版本」跨任务共享缓存的存活时间
	// （沿用 db/knowledge_cache.go 的 30 分钟口径；由持久层清扫过期行）。
	SharedCacheTTL = 30 * time.Minute
	// 共享缓存 scope：不同语义的判定绝不共用同一键空间。
	CacheScopeMatchComponent = "match_component" // MatchComponent（组件×精确版本×情报库）
	CacheScopeEvaluateRanges = "evaluate_ranges" // EvaluateRanges（组件×精确版本×区间纯求值）
)

// ComponentCacheStore 是跨任务共享缓存的持久面（由 db.DB 实现）。本包不 import
// db（db 已 import 本包，避免循环依赖），由 server 构造客户端时挂接。
// 缓存是纯优化层：Get/Put 错误一律降级为 miss/跳过，绝不影响上游判定与
// fail-closed 语义；上游不可达时调用方绝不走到 Put。
type ComponentCacheStore interface {
	CVEComponentCacheGet(key string) (json.RawMessage, bool, error)
	CVEComponentCachePut(key, scope, component, exactVersion, cveID, verdict, source string, result json.RawMessage, ttl time.Duration) error
	CVEComponentCacheInvalidateComponent(component, exactVersion string) error
}

// 有类型错误（调用方按 errors.Is 分派降级语义）。
var (
	ErrUnavailable  = errors.New("cve 服务不可用")
	ErrProtocol     = errors.New("cve 服务协议错误")
	ErrTooLarge     = errors.New("cve 服务响应过大")
	ErrIncompatible = errors.New("cve 服务契约版本不兼容")
)

// Client 是只读客户端。零值不可用，须经 New 构造。
// cache 为指针字段：WithTimeout 会值拷贝 Client，带 mutex 的缓存必须共享指针
// 才不触发 copylocks，且超时副本复用同一份缓存。
type Client struct {
	base   string
	hc     *http.Client
	max    int64
	cache  *resultCache
	shared *sharedCacheRef
	now    func() time.Time // 未导出时钟（测试可替换；New 置 time.Now）
}

// sharedCacheRef 是指针字段：WithTimeout 会值拷贝 Client，带锁的共享缓存句柄
// 必须共享指针（同 resultCache，避免 copylocks 且超时副本复用同一共享层）。
type sharedCacheRef struct {
	mu    sync.RWMutex
	store ComponentCacheStore
}

// resultCache 是 per-Client 的进程内结果缓存：键为工具名 + 入参规范化 JSON，
// 值为原始响应文本（每次命中重新解码，绝不缓存已解码结构体）。
type resultCache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
	seq     uint64
}

type cacheEntry struct {
	text    string
	expires time.Time
	seq     uint64
}

// New 构造客户端。baseURL 校验：仅 http/https、host 必填、无 userinfo/
// query/fragment（防 SSRF：不接受任意 scheme 与不受控形态）；loopback 明确
// 允许（同机 sidecar 是设计目标）。
func New(baseURL string) (*Client, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return nil, fmt.Errorf("cveintel: base URL 为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("cveintel: base URL 不可解析: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("cveintel: base URL scheme 必须为 http/https: %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("cveintel: base URL 缺 host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("cveintel: base URL 不得含 userinfo/query/fragment")
	}
	return &Client{
		base: strings.TrimRight(raw, "/"),
		// 不自动跟随重定向（拒绝跨主机与协议降级）；请求本身零凭据头，
		// 因而不会因重定向泄漏任何认证信息。
		hc:     &http.Client{Timeout: DefaultTimeout, CheckRedirect: netguard.AgentEgress.CheckRedirect},
		max:    MaxResponseBytes,
		cache:  &resultCache{entries: make(map[string]cacheEntry)},
		shared: &sharedCacheRef{},
		now:    time.Now,
	}, nil
}

// SetSharedCache 挂接跨任务共享缓存（幂等；nil 表示仅用进程内缓存）。
func (c *Client) SetSharedCache(store ComponentCacheStore) {
	if c.shared == nil {
		c.shared = &sharedCacheRef{}
	}
	c.shared.mu.Lock()
	c.shared.store = store
	c.shared.mu.Unlock()
}

// SharedCacheEnabled 报告当前客户端是否已挂接跨任务共享缓存。
func (c *Client) SharedCacheEnabled() bool {
	if c.shared == nil {
		return false
	}
	c.shared.mu.RLock()
	defer c.shared.mu.RUnlock()
	return c.shared.store != nil
}

// normalizeCacheTerm 归一化生态/组件名（小写 + 空白折叠）：大小写与空白抖动
// 必须命中同一条共享缓存；精确版本只去首尾空白、保留大小写与点分形态。
func normalizeCacheTerm(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// ComponentCacheKey 生成按「组件名 + 精确版本」的确定性 SHA-256 共享缓存键。
// scope 区分 match_component / evaluate_ranges；extra 为求值区间的规范化 JSON
// （区间不同 ⇒ 判定不同，必须入键，绝不跨 CVE 区间串缓存）。
func ComponentCacheKey(scope, ecosystem, component, exactVersion, extra string) string {
	parts := []string{scope, normalizeCacheTerm(ecosystem), normalizeCacheTerm(component),
		strings.TrimSpace(exactVersion), extra}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

func (c *Client) sharedGet(key string) (string, bool) {
	if c.shared == nil || key == "" {
		return "", false
	}
	c.shared.mu.RLock()
	store := c.shared.store
	c.shared.mu.RUnlock()
	if store == nil {
		return "", false
	}
	raw, ok, err := store.CVEComponentCacheGet(key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[cveintel] 共享缓存读失败（降级为 miss）: %v\n", err)
		return "", false
	}
	if !ok {
		return "", false
	}
	return string(raw), true
}

func (c *Client) sharedPut(key, scope, component, exactVersion, verdict, source, text string) {
	if c.shared == nil || key == "" {
		return
	}
	c.shared.mu.RLock()
	store := c.shared.store
	c.shared.mu.RUnlock()
	if store == nil {
		return
	}
	if err := store.CVEComponentCachePut(key, scope, component, exactVersion, "", verdict, source,
		json.RawMessage(text), SharedCacheTTL); err != nil {
		log.Printf("[cveintel] 共享缓存写失败（忽略）: %v", err)
	}
}

// mcpAuthToken 读 CVE sidecar bearer token：优先 0600 文件，兼容显式 env。
func mcpAuthToken() string {
	if p := strings.TrimSpace(os.Getenv("CVE_MCP_TOKEN_FILE")); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return strings.TrimSpace(os.Getenv("CVE_MCP_TOKEN"))
}

// URLFromEnv 读 CVE_MCP_URL（运维配置的唯一入口；空 = 未配置——调用方据此
// 走降级路径，绝不回退写死地址）。
func URLFromEnv() string {
	return strings.TrimSpace(os.Getenv("CVE_MCP_URL"))
}

// WithTimeout 返回带自定义超时的副本（测试与特殊调用用；常规路径用 ctx）。
func (c *Client) WithTimeout(d time.Duration) *Client {
	cp := *c
	cp.hc = &http.Client{Timeout: d, CheckRedirect: netguard.AgentEgress.CheckRedirect}
	return &cp
}

// cacheKey 生成缓存键：工具名 + 入参规范化 JSON（encoding/json 对 map 键排序，
// 相同入参必得相同键）。marshal 失败（实践中不会发生）返回 ok=false，调用方不缓存。
func cacheKey(tool string, args map[string]any) (string, bool) {
	b, err := json.Marshal(args)
	if err != nil {
		return "", false
	}
	return tool + ":" + string(b), true
}

func (c *Client) cacheNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// cacheGet 命中且未过期时返回原始响应文本；过期条目顺手清除。
func (c *Client) cacheGet(key string) (string, bool) {
	if c.cache == nil || key == "" {
		return "", false
	}
	now := c.cacheNow()
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	e, ok := c.cache.entries[key]
	if !ok {
		return "", false
	}
	if !now.Before(e.expires) {
		delete(c.cache.entries, key)
		return "", false
	}
	return e.text, true
}

// cachePut 写入原始响应文本（仅成功结果由调用方走到这里）。写入前先清过期项；
// 仍达上限则按插入序号淘汰最旧的一条（确定性，插入序号唯一递增）。
func (c *Client) cachePut(key, text string) {
	if c.cache == nil || key == "" {
		return
	}
	now := c.cacheNow()
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	for k, e := range c.cache.entries {
		if !now.Before(e.expires) {
			delete(c.cache.entries, k)
		}
	}
	if _, exists := c.cache.entries[key]; !exists && len(c.cache.entries) >= cacheMaxEntries {
		var victim string
		var victimSeq uint64
		first := true
		for k, e := range c.cache.entries {
			if first || e.seq < victimSeq {
				victim, victimSeq, first = k, e.seq, false
			}
		}
		if victim != "" {
			delete(c.cache.entries, victim)
		}
	}
	c.cache.seq++
	c.cache.entries[key] = cacheEntry{text: text, expires: now.Add(cacheTTL), seq: c.cache.seq}
}

// cveRequest/cveResponse 是 JSON-RPC 信封（与 amber_client 同形态）。
type cveEnvelope struct {
	Result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"is_error"`
	} `json:"result"`
	Err *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// call 发一次 tools/call 并抽出 result.content[0].text。
func (c *Client) call(ctx context.Context, tool string, args map[string]any) (string, error) {
	rpc := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	}
	body, err := json.Marshal(rpc)
	if err != nil {
		return "", fmt.Errorf("cveintel: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/mcp", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("cveintel: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// P2-4：固定 sidecar 端点带 Bearer token（优先 0600 secret 文件，避免进进程环境块）。
	if tok := mcpAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode >= 500:
		return "", fmt.Errorf("%w: HTTP %d", ErrUnavailable, resp.StatusCode)
	default:
		return "", fmt.Errorf("%w: HTTP %d", ErrProtocol, resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return "", fmt.Errorf("%w: content-type %q", ErrProtocol, ct)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.max+1))
	if err != nil {
		return "", fmt.Errorf("%w: 读响应失败: %v", ErrUnavailable, err)
	}
	if int64(len(raw)) > c.max {
		return "", ErrTooLarge
	}
	var env cveEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("%w: 非法 JSON 信封: %v", ErrProtocol, err)
	}
	if env.Err != nil {
		return "", fmt.Errorf("%w: jsonrpc 错误 %d: %s", ErrProtocol, env.Err.Code, env.Err.Message)
	}
	if env.Result.IsError {
		text := ""
		if len(env.Result.Content) > 0 {
			text = env.Result.Content[0].Text
		}
		return "", fmt.Errorf("%w: 工具错误: %s", ErrProtocol, text)
	}
	if len(env.Result.Content) == 0 || env.Result.Content[0].Type != "text" {
		return "", fmt.Errorf("%w: result.content 缺 text 块", ErrProtocol)
	}
	return env.Result.Content[0].Text, nil
}

// Record 是 cve_intel.v1 记录的客户端侧只读视图（必需数组/可选字段与冻结
// 契约同名；本包不 import sidecar 的任何类型——独立 module 边界）。
type Record struct {
	SchemaVersion    string          `json:"schema_version"`
	CVEID            string          `json:"cve_id"`
	Title            string          `json:"title,omitempty"`
	Description      string          `json:"description,omitempty"`
	CVSSv3           *float64        `json:"cvss_v3,omitempty"`
	CVSSv4           *float64        `json:"cvss_v4,omitempty"`
	CWEIDs           []string        `json:"cwe_ids"`
	InKEV            bool            `json:"in_cisa_kev"`
	KEVDueDate       string          `json:"kev_due_date,omitempty"`
	AffectedRanges   []AffectedRange `json:"affected_ranges"`
	FixedVersions    []string        `json:"fixed_versions"`
	References       []string        `json:"references"`
	RelatedSkills    []string        `json:"related_skills"`
	SourceProvenance string          `json:"source_provenance"`
	SyncedAt         string          `json:"synced_at,omitempty"`
	Published        string          `json:"published,omitempty"` // search legacy 面可能携带（B-03C）
}

// AffectedRange 是区间只读视图（from/to/fixed 键与冻结契约一致）。
type AffectedRange struct {
	Ecosystem string `json:"ecosystem,omitempty"`
	Package   string `json:"package,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Fixed     string `json:"fixed,omitempty"`
}

// Lookup 按 CVE id 精确查（B-03B 契约面）。found=false 返回 (nil, nil)——
// not-found ≠ unavailable（B-03B 同源语义）。schema_version 非 cve_intel.v1
// → ErrIncompatible。
func (c *Client) Lookup(ctx context.Context, cveID string) (*Record, error) {
	id := strings.ToUpper(strings.TrimSpace(cveID))
	if !cveIDForm.MatchString(id) {
		return nil, fmt.Errorf("cveintel: cve_id 非法形态")
	}
	args := map[string]any{"cve_id": id}
	key, cacheable := cacheKey("cve_lookup", args)
	text, cached := c.cacheGet(key)
	if !cached {
		var err error
		text, err = c.call(ctx, "cve_lookup", args)
		if err != nil {
			return nil, err
		}
	}
	var probe struct {
		SchemaVersion string `json:"schema_version"`
		Found         *bool  `json:"found"`
		CVEID         string `json:"cve_id"`
	}
	if err := json.Unmarshal([]byte(text), &probe); err != nil {
		return nil, fmt.Errorf("%w: lookup 输出非法: %v", ErrProtocol, err)
	}
	if probe.Found != nil && !*probe.Found {
		return nil, nil // not-found 显式语义（不缓存：可能随 sidecar 同步变为 found）
	}
	if probe.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: %q", ErrIncompatible, probe.SchemaVersion)
	}
	var rec Record
	if err := json.Unmarshal([]byte(text), &rec); err != nil {
		return nil, fmt.Errorf("%w: 记录非法: %v", ErrProtocol, err)
	}
	if rec.CVEID == "" {
		return nil, fmt.Errorf("%w: 缺 cve_id", ErrProtocol)
	}
	if cacheable && !cached {
		c.cachePut(key, text)
	}
	return &rec, nil
}

// Search 全文+结构化过滤（legacy 存储形态列表——无 schema_version 键，逐项
// 校验 cve_id 非空；limit 1-100）。
func (c *Client) Search(ctx context.Context, q string, limit int) ([]Record, error) {
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("cveintel: limit 必须为 1-100")
	}
	args := map[string]any{"query": q, "limit": fmt.Sprint(limit)}
	key, cacheable := cacheKey("cve_search", args)
	text, cached := c.cacheGet(key)
	if !cached {
		var err error
		text, err = c.call(ctx, "cve_search", args)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(text) == "null" {
		if cacheable && !cached {
			c.cachePut(key, text)
		}
		return []Record{}, nil // sidecar 空结果形态（B-03C 既有行为）
	}
	var recs []Record
	if err := json.Unmarshal([]byte(text), &recs); err != nil {
		return nil, fmt.Errorf("%w: search 输出非法: %v", ErrProtocol, err)
	}
	for i, r := range recs {
		if r.CVEID == "" {
			return nil, fmt.Errorf("%w: search[%d] 缺 cve_id", ErrProtocol, i)
		}
	}
	if cacheable && !cached {
		c.cachePut(key, text)
	}
	return recs, nil
}

// MatchItem 是 match_component 输出条目（三态判定 + reason + 可选契约记录）。
type MatchItem struct {
	Verdict string  `json:"verdict"`
	Reason  string  `json:"reason"`
	Package string  `json:"package,omitempty"`
	Cve     *Record `json:"cve,omitempty"`
}

// 三态白名单（B-05 纪律：判定只允许这三值；未知值=协议错误不静默放过）。
var verdictSet = map[string]bool{"affected": true, "not_affected": true, "maybe": true}

// matchCacheSpec 从 match_component 入参推导共享缓存键与元数据。
func matchCacheSpec(args map[string]any) (scope, component, exactVersion, extra, key, source string, ok bool) {
	eco, _ := args["ecosystem"].(string)
	ver, _ := args["version"].(string)
	if _, hasRanges := args["ranges"]; hasRanges {
		canonical, err := json.Marshal(args["ranges"])
		if err != nil {
			return "", "", "", "", "", "", false
		}
		extra = string(canonical)
		scope, source = CacheScopeEvaluateRanges, "version_range_eval"
	} else {
		pkg, _ := args["package_or_cpe"].(string)
		if strings.TrimSpace(pkg) == "" {
			return "", "", "", "", "", "", false
		}
		component = pkg
		scope, source = CacheScopeMatchComponent, "reartex-cve-mcp"
	}
	return scope, component, ver, extra, ComponentCacheKey(scope, eco, component, ver, extra), source, true
}

// decodeMatchItems 是共享缓存命中与上游响应的同一校验入口（绝不缓存未校验内容）。
func decodeMatchItems(text string) ([]MatchItem, error) {
	var items []MatchItem
	if err := json.Unmarshal([]byte(text), &items); err != nil {
		return nil, fmt.Errorf("%w: match 输出非法: %v", ErrProtocol, err)
	}
	for i, it := range items {
		if !verdictSet[it.Verdict] {
			return nil, fmt.Errorf("%w: match[%d] 非法三态 %q", ErrProtocol, i, it.Verdict)
		}
	}
	return items, nil
}

// matchItemsVerdict 聚合三态供共享缓存 verdict 列观测使用（绝不产生第四态）。
func matchItemsVerdict(items []MatchItem) string {
	if len(items) == 0 {
		return "unverified"
	}
	affected, maybe, notAffected := false, false, false
	for _, it := range items {
		switch it.Verdict {
		case "affected":
			affected = true
		case "maybe":
			maybe = true
		case "not_affected":
			notAffected = true
		}
	}
	switch {
	case affected:
		return "affected"
	case maybe:
		return "maybe"
	case notAffected:
		return "not_affected"
	default:
		return "unverified"
	}
}

func (c *Client) matchCall(ctx context.Context, args map[string]any) ([]MatchItem, error) {
	key, cacheable := cacheKey("cve_match_component", args)
	sharedKey, sharedScope, sharedComp, sharedVer, sharedSource, shareable := "", "", "", "", "", false
	sharedScope, sharedComp, sharedVer, _, sharedKey, sharedSource, shareable = matchCacheSpec(args)
	// 挂接共享缓存后，DB 层是 match/ranges 的单一缓存权威（TTL 与写失效即时生效，
	// 不被同进程 5min 进程内缓存掩盖）；未挂接时沿用原进程内缓存。
	sharedActive := shareable && c.SharedCacheEnabled()
	text, cached := "", false
	if sharedActive {
		if sharedText, hit := c.sharedGet(sharedKey); hit {
			items, err := decodeMatchItems(sharedText)
			if err == nil {
				return items, nil
			}
			// 缓存内容损坏：不 fatal，回落上游。
		}
	} else {
		text, cached = c.cacheGet(key)
	}
	if !cached {
		var err error
		text, err = c.call(ctx, "cve_match_component", args)
		if err != nil {
			return nil, err // 上游不可达/协议错误绝不缓存
		}
	}
	items, err := decodeMatchItems(text)
	if err != nil {
		return nil, err
	}
	if cacheable && !cached && !sharedActive {
		c.cachePut(key, text)
	}
	if sharedActive {
		c.sharedPut(sharedKey, sharedScope, sharedComp, sharedVer, matchItemsVerdict(items), sharedSource, text)
	}
	return items, nil
}

// SearchRecent 按 published_after 时间窗枚举记录（B-03C 既有服务端参数，本方法
// 只是把它暴露给单体批次消费方——B-04G「新 CVE 批次」的枚举原语）。q 为空＝无
// 全文过滤；publishedAfter 须 RFC3339 UTC 形态（空/非法 fail-closed 报错，
// 绝不回退全库扫描）；limit 1-100（sidecar 硬顶）。输出与 Search 同构：legacy
// 存储形态列表，逐项校验 cve_id 非空。
func (c *Client) SearchRecent(ctx context.Context, publishedAfter string, limit int) ([]Record, error) {
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("cveintel: limit 必须为 1-100")
	}
	if strings.TrimSpace(publishedAfter) == "" {
		return nil, fmt.Errorf("cveintel: published_after 必填（绝不回退全库枚举）")
	}
	args := map[string]any{"published_after": publishedAfter, "limit": fmt.Sprint(limit)}
	text, err := c.call(ctx, "cve_search", args)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "null" {
		return []Record{}, nil
	}
	var recs []Record
	if err := json.Unmarshal([]byte(text), &recs); err != nil {
		return nil, fmt.Errorf("%w: search 输出非法: %v", ErrProtocol, err)
	}
	for i, r := range recs {
		if r.CVEID == "" {
			return nil, fmt.Errorf("%w: search[%d] 缺 cve_id", ErrProtocol, i)
		}
	}
	return recs, nil
}

// MatchComponent 组件匹配（B-05 三态精判）。
func (c *Client) MatchComponent(ctx context.Context, ecosystem, pkg, version string) ([]MatchItem, error) {
	return c.matchCall(ctx, map[string]any{
		"ecosystem": ecosystem, "package_or_cpe": pkg, "version": version,
	})
}

// RangeEvent 是调用方区间的事件（单键形态：introduced/fixed/last_affected → 版本）。
type RangeEvent map[string]string

// Range 是调用方区间（from/to/fixed 或 events 形态；键与 B-03D 适配层一致）。
type Range struct {
	From        string       `json:"from,omitempty"`
	To          string       `json:"to,omitempty"`
	Fixed       string       `json:"fixed,omitempty"`
	ToInclusive bool         `json:"to_inclusive,omitempty"`
	Ecosystem   string       `json:"ecosystem,omitempty"`
	Events      []RangeEvent `json:"events,omitempty"`
}

// EvaluateRanges 调用方区间纯求值——经 B-03D 同一 cve_match_component handler
// 调 B-05（不在单体复制版本判定代码）。items 恰一条（verdict+reason）。
func (c *Client) EvaluateRanges(ctx context.Context, ecosystem, version string, ranges []Range) (verdict, reason string, err error) {
	if len(ranges) == 0 {
		return "", "", fmt.Errorf("cveintel: ranges 为空")
	}
	items, err := c.matchCall(ctx, map[string]any{
		"ecosystem": ecosystem, "version": version,
		"ranges": ranges,
	})
	if err != nil {
		return "", "", err
	}
	if len(items) == 0 {
		return "", "", fmt.Errorf("%w: 求值零输出", ErrProtocol)
	}
	return items[0].Verdict, items[0].Reason, nil
}

// Status 是 sync-status 只读契约视图（B-03E：缺源显式 unknown）。
type Status struct {
	Sources      map[string]SourceStatus `json:"sources"`
	TotalRecords int                     `json:"total_records"`
}

// SourceStatus 是单源状态。
type SourceStatus struct {
	LastSync    string `json:"last_sync"`
	LastSuccess string `json:"last_success"`
	LastAttempt string `json:"last_attempt"`
	LastError   string `json:"last_error"`
	Records     int    `json:"records"`
	Stale       bool   `json:"stale"`
	Status      string `json:"status,omitempty"`
}

// SyncStatus 读同步新鲜度（只读；永不触发同步——sidecar B-03E 契约保证）。
func (c *Client) SyncStatus(ctx context.Context) (*Status, error) {
	text, err := c.call(ctx, "cve_sync_status", map[string]any{})
	if err != nil {
		return nil, err
	}
	var st Status
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		return nil, fmt.Errorf("%w: status 输出非法: %v", ErrProtocol, err)
	}
	if st.Sources == nil {
		return nil, fmt.Errorf("%w: status 缺 sources", ErrProtocol)
	}
	return &st, nil
}

// cveIDForm 与 sidecar cveIDRe 同形（CVE-\d{4}-\d{4,}；客户端快速失败，服务
// 端仍权威校验）。
var cveIDForm = regexp.MustCompile(`^CVE-\d{4}-\d{4,}$`)
