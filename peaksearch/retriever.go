// Package peaksearch：尖峰探索（人工专属知识蒸馏器）的检索链（0.15.38，批次 I；
// 0.15.214 I-04 增量补路）。
//
// 4 路径故障链（C 方案口径）：内置 WebFetch/WebSearch → 外部 MCP 提供者 →
// 域名直取器 → 手动离线摄入。落地路径 1 + 3 + 4（0.15.214 补路径 3 域名直取）；
// 路径 2（MCP 故障转移）为**可选路径**：仅当 mcp_servers 表注册了 http/sse
// 传输的检索类 MCP 时由 server 侧装配（本机未注册 ⇒ 链=3 路，差异登记）；
// 每提供者 5 分钟熔断（连续失败 3 次开窗）。
//
// 人工专属纪律（C 方案 5.1）：本包不注册任何 agent 工具定义——只有 HTTP API
//（X-Peak-Search-UI 显式头校验）触达；写面硬绑 strategies/legacy 双库。

package peaksearch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// SourceDocument 是所有路径归一化后的来源文档。
type SourceDocument struct {
	URL         string `json:"url"`
	Title       string `json:"title,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	RetrievedAt string `json:"retrieved_at,omitempty"`
	PathwayUsed string `json:"pathway_used"`
	RawText     string `json:"raw_text,omitempty"`
}

// Retriever 是检索提供者接口（4 路径实现同一契约）。
type Retriever interface {
	Name() string
	Fetch(ctx context.Context, query string) ([]SourceDocument, error)
}

// 跨任务共享缓存常量（任务 3.1；沿用 knowledge_cache 30 分钟 TTL 口径）。
const (
	CacheTTLDefault      = 30 * time.Minute
	maxCachePayloadBytes = 1 << 20 // 单条结果 JSON 上限 1MiB，超限不缓存
)

// ChainCache 是检索结果的跨任务共享缓存持久面（由 db.DB 实现）。
// 缓存是纯优化层：读失败降级 miss、写失败忽略；失败检索绝不写缓存。
type ChainCache interface {
	PeakCacheGet(key string) (json.RawMessage, bool, error)
	PeakCachePut(key, scope, pathway string, result json.RawMessage, ttl time.Duration) error
}

// ChainCacheKey 生成确定性缓存键：SHA-256(scope + 归一化 query)。
// scope 由调用方注入（授权 host 集合/检索链指纹），范围变更即自然失效；
// 归一化只影响键，不影响传给检索路径的原文。
func ChainCacheKey(scope, query string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(query))), " ")
	sum := sha256.Sum256([]byte(scope + "\n" + norm))
	return hex.EncodeToString(sum[:])
}

type cachedChainResult struct {
	Docs    []SourceDocument `json:"docs"`
	Pathway string           `json:"pathway"`
}

// Chain 是按优先级故障切换的检索链。
type Chain struct {
	mu         sync.Mutex
	retrievers []Retriever
	cooldown   map[string]time.Time // 提供者熔断窗
	fails      map[string]int       // 连续失败计数
	cache      ChainCache           // 可选跨任务共享缓存（nil = 关闭）
	cacheScope string
	cacheTTL   time.Duration
}

// NewChain 组装（顺序即优先级）。
func NewChain(retrievers ...Retriever) *Chain {
	return &Chain{retrievers: retrievers, cooldown: map[string]time.Time{}, fails: map[string]int{}, cacheTTL: CacheTTLDefault}
}

// SetCache 挂接跨任务共享缓存；scope 必须非空（隔离授权范围/检索链指纹），
// cache=nil 显式禁用。人工离线粘贴路径（ManualRetriever）不得挂接缓存。
func (c *Chain) SetCache(scope string, ttl time.Duration, cache ChainCache) {
	c.cache, c.cacheScope, c.cacheTTL = cache, scope, ttl
	if c.cacheTTL <= 0 {
		c.cacheTTL = CacheTTLDefault
	}
}

// Fetch 按优先级试路径；失败/空结果自动下探；熔断中的提供者跳过。
func (c *Chain) Fetch(ctx context.Context, query string) ([]SourceDocument, string, error) {
	docs, pathway, _, err := c.FetchWithCacheStatus(ctx, query)
	return docs, pathway, err
}

// FetchWithCacheStatus 在 Fetch 基础上返回是否命中跨任务共享缓存（观测口径）。
func (c *Chain) FetchWithCacheStatus(ctx context.Context, query string) ([]SourceDocument, string, bool, error) {
	if c.cache != nil && c.cacheScope != "" {
		key := ChainCacheKey(c.cacheScope, query)
		if raw, ok, err := c.cache.PeakCacheGet(key); err == nil && ok {
			var hit cachedChainResult
			if jerr := json.Unmarshal(raw, &hit); jerr == nil && len(hit.Docs) > 0 && hit.Pathway != "" {
				return hit.Docs, hit.Pathway, true, nil
			}
		} else if err != nil {
			log.Printf("[peaksearch] 共享缓存读失败（降级 miss）: %v", err)
		}
	}
	var lastErr error
	for _, r := range c.retrievers {
		cooling := false
		c.mu.Lock()
		if t, ok := c.cooldown[r.Name()]; ok && time.Now().Before(t) {
			cooling = true
		}
		c.mu.Unlock()
		if cooling {
			continue
		}
		docs, err := r.Fetch(ctx, query)
		if err != nil {
			lastErr = err
			c.recordFailure(r.Name())
			continue
		}
		if len(docs) == 0 {
			lastErr = fmt.Errorf("路径 %s 空结果", r.Name())
			continue
		}
		if c.cache != nil && c.cacheScope != "" {
			if payload, err := json.Marshal(cachedChainResult{Docs: docs, Pathway: r.Name()}); err == nil && len(payload) <= maxCachePayloadBytes {
				if err := c.cache.PeakCachePut(ChainCacheKey(c.cacheScope, query), c.cacheScope, r.Name(), payload, c.cacheTTL); err != nil {
					log.Printf("[peaksearch] 共享缓存写失败（忽略）: %v", err)
				}
			}
		}
		return docs, r.Name(), false, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("全部路径不可用")
	}
	return nil, "", false, lastErr
}

// recordFailure 记失败：连续 3 次开 5 分钟熔断窗。
func (c *Chain) recordFailure(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fails[name]++
	if c.fails[name] >= 3 {
		c.cooldown[name] = time.Now().Add(5 * time.Minute)
		c.fails[name] = 0
	}
}

// ResetCooldowns 清熔断（手动/测试）。
func (c *Chain) ResetCooldowns() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cooldown = map[string]time.Time{}
	c.fails = map[string]int{}
}

// ── 路径 1：内置 WebFetch ───────────────────────────────────────────────────

// maxBodyBytes 是单次抓取的正文上限（512 KiB，与旧实现的缓冲区同量级）。
const maxBodyBytes = 512 * 1024

// readBody 限长读满响应体。旧实现只调一次 resp.Body.Read —— TCP 分片时第一片
// 不足缓冲区就返回，正文被静默截断（检索结果与蒸馏草稿都建立在半截正文上）。
func readBody(resp *http.Response) ([]byte, error) {
	return io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
}

// WebFetchRetriever 走平台内置 WebFetch（egress 治理复用）。
type WebFetchRetriever struct {
	Client *http.Client
}

func (w *WebFetchRetriever) Name() string { return "builtin_webfetch" }

func (w *WebFetchRetriever) Fetch(ctx context.Context, query string) ([]SourceDocument, error) {
	// V1：query 为 URL 时直接抓取；纯关键词场景走 WebSearch（框架位 V2）。
	u := strings.TrimSpace(query)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, fmt.Errorf("非 URL 查询走 WebSearch 路径（V2）")
	}
	if w.Client == nil {
		// 出口客户端必须由装配方注入（带超时 + netguard 拨号守卫）；回落
		// http.DefaultClient 等于绕开全部出网治理，正文还会随提议回显。
		return nil, fmt.Errorf("出口客户端未注入（本路 fail-closed 关闭）")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "reartex-peaksearch")
	resp, err := w.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := readBody(resp)
	if err != nil {
		return nil, err
	}
	text := strings.ToValidUTF8(string(body), "")
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("空响应")
	}
	return []SourceDocument{{
		URL: u, RetrievedAt: time.Now().UTC().Format(time.RFC3339),
		PathwayUsed: "builtin_webfetch", RawText: text,
	}}, nil
}

// ── 路径 4：手动离线摄入 ────────────────────────────────────────────────────

// ManualRetriever 直接用人工粘贴的文本（零网络依赖的兜底路径）。
type ManualRetriever struct{}

func (m *ManualRetriever) Name() string { return "manual" }

func (m *ManualRetriever) Fetch(ctx context.Context, query string) ([]SourceDocument, error) {
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("空文本")
	}
	return []SourceDocument{{
		URL: "manual://paste", RetrievedAt: time.Now().UTC().Format(time.RFC3339),
		PathwayUsed: "manual", RawText: query,
	}}, nil
}

// ── 路径 3：目标域直取器（0.15.214 I-04 补路）───────────────────────────────

// DomainRetriever 直取授权范围内目标域的 URL（与 WebFetchRetriever 的差异：
// host 必须**已在授权范围**——AssetScope 注入的 host 后缀白名单，空名单 =
// 本路 fail-closed 关闭；出口客户端由 server 侧按录制代理口径装配，无代理时
// 过 netguard 段守卫）。
type DomainRetriever struct {
	Client       *http.Client
	AllowedHosts []string // 授权范围 host 后缀（小写）；空 = 本路关闭
}

func (d *DomainRetriever) Name() string { return "domain_direct" }

// inScope 判定 URL host 是否落在授权范围（精确或子域后缀匹配，大小写不敏感）。
func (d *DomainRetriever) inScope(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	for _, allow := range d.AllowedHosts {
		allow = strings.ToLower(strings.TrimSpace(allow))
		if allow == "" {
			continue
		}
		if host == allow || strings.HasSuffix(host, "."+strings.TrimPrefix(allow, ".")) {
			return true
		}
	}
	return false
}

func (d *DomainRetriever) Fetch(ctx context.Context, query string) ([]SourceDocument, error) {
	if len(d.AllowedHosts) == 0 {
		return nil, fmt.Errorf("目标域范围未注入（本路关闭）")
	}
	u := strings.TrimSpace(query)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, fmt.Errorf("非 URL 查询不走域名直取")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Hostname() == "" || !d.inScope(req.URL.Hostname()) {
		return nil, fmt.Errorf("host %s 不在授权目标域范围", req.URL.Hostname())
	}
	req.Header.Set("User-Agent", "reartex-peaksearch")
	if d.Client == nil {
		return nil, fmt.Errorf("出口客户端未注入（本路 fail-closed 关闭）")
	}
	resp, err := d.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// 重定向后的最终 URL 必须复验范围：即使调用方注入的客户端跟随了跨主机
	// 跳转，也不得把范围外主机正文当作授权来源回显。
	final := u
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
		if !d.inScope(resp.Request.URL.Hostname()) {
			return nil, fmt.Errorf("最终 URL %q 的 host %s 不在授权目标域范围", final, resp.Request.URL.Hostname())
		}
	} else if !d.inScope(req.URL.Hostname()) {
		return nil, fmt.Errorf("最终 URL %q 的 host 不在授权目标域范围", final)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := readBody(resp)
	if err != nil {
		return nil, err
	}
	text := strings.ToValidUTF8(string(body), "")
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("空响应")
	}
	return []SourceDocument{{
		URL: final, RetrievedAt: time.Now().UTC().Format(time.RFC3339),
		PathwayUsed: "domain_direct", RawText: text,
	}}, nil
}

// ── 路径 2：外部检索 MCP 故障转移（可选路径，0.15.214 I-04）────────────────

// MCPRetriever 调 http/sse 传输的检索类 MCP（SearXNG/Brave/Tavily/Exa/Firecrawl
// 形态）：POST {"query": q}，宽容解析 {"results":[{url,title,snippet|content}]}
// （兼容 results 缺省时把响应当单文档原文）。是否装配由 server 侧按 mcp_servers
// 表（enabled + http/sse + 检索类关键字）决定——未注册 ⇒ 本路径不在链上。
type MCPRetriever struct {
	NameStr  string // 注册名（熔断窗口径）
	Endpoint string // http/sse url
	Client   *http.Client
}

func (m *MCPRetriever) Name() string {
	if m.NameStr != "" {
		return m.NameStr
	}
	return "mcp_retrieval"
}

func (m *MCPRetriever) Fetch(ctx context.Context, query string) ([]SourceDocument, error) {
	if strings.TrimSpace(m.Endpoint) == "" {
		return nil, fmt.Errorf("MCP 检索端点未配置")
	}
	payload, _ := json.Marshal(map[string]string{"query": query})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "reartex-peaksearch")
	if m.Client == nil {
		return nil, fmt.Errorf("出口客户端未注入（本路 fail-closed 关闭）")
	}
	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("MCP HTTP %d", resp.StatusCode)
	}
	body, err := readBody(resp)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			URL     string `json:"url"`
			Title   string `json:"title"`
			Snippet string `json:"snippet"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Results) == 0 {
		// 非结构化响应：整段当原文（宽容口径，MCP 形态不一）。
		text := strings.ToValidUTF8(string(body), "")
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("MCP 空响应")
		}
		return []SourceDocument{{
			URL: m.Endpoint, RetrievedAt: time.Now().UTC().Format(time.RFC3339),
			PathwayUsed: m.Name(), RawText: text,
		}}, nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	docs := make([]SourceDocument, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		text := r.Content
		if text == "" {
			text = r.Snippet
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		docs = append(docs, SourceDocument{
			URL: r.URL, Title: r.Title, RetrievedAt: now,
			PathwayUsed: m.Name(), RawText: text,
		})
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("MCP 结果全空")
	}
	return docs, nil
}

// sortStrings 是输出稳定助手。
func sortStrings(s []string) { sort.Strings(s) }
