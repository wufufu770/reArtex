package peaksearch

// 任务 3.1 红断言：peaksearch 三路检索结果跨任务共享缓存（确定性键 + TTL +
// 有界容量 + 失效），人工专属纪律（无 agent 工具）零放宽。

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

type countingRetriever struct {
	name  string
	calls int
	fail  bool
}

func (r *countingRetriever) Name() string { return r.name }
func (r *countingRetriever) Fetch(_ context.Context, query string) ([]SourceDocument, error) {
	r.calls++
	if r.fail {
		return nil, fmt.Errorf("retriever down")
	}
	return []SourceDocument{{URL: query, PathwayUsed: r.name, RawText: "body:" + query}}, nil
}

type peakMemCache struct {
	mu      sync.Mutex
	entries map[string]struct {
		result  json.RawMessage
		scope   string
		expires time.Time
	}
	now func() time.Time
	max int
}

func newPeakMemCache() *peakMemCache {
	return &peakMemCache{entries: map[string]struct {
		result  json.RawMessage
		scope   string
		expires time.Time
	}{}, now: time.Now, max: 16}
}

func (m *peakMemCache) PeakCacheGet(key string) (json.RawMessage, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	if !ok {
		return nil, false, nil
	}
	if !m.now().Before(e.expires) {
		delete(m.entries, key)
		return nil, false, nil
	}
	return e.result, true, nil
}

func (m *peakMemCache) PeakCachePut(key, scope, pathway string, result json.RawMessage, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, e := range m.entries {
		if !now.Before(e.expires) {
			delete(m.entries, k)
		}
	}
	if _, ok := m.entries[key]; !ok && len(m.entries) >= m.max {
		for k := range m.entries {
			delete(m.entries, k)
			break
		}
	}
	m.entries[key] = struct {
		result  json.RawMessage
		scope   string
		expires time.Time
	}{result: result, scope: scope, expires: now.Add(ttl)}
	return nil
}

func (m *peakMemCache) invalidate(scope string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.entries {
		if scope == "" || e.scope == scope {
			delete(m.entries, k)
		}
	}
}

func TestChainCacheCrossTaskAndIsolation(t *testing.T) {
	cache := newPeakMemCache()
	r1 := &countingRetriever{name: "builtin_webfetch"}
	r2 := &countingRetriever{name: "domain_direct"}
	chain1 := NewChain(r1, r2)
	chain1.SetCache("network:hosts-a", CacheTTLDefault, cache)

	docs, pathway, cached, err := chain1.FetchWithCacheStatus(t.Context(), "http://docs.example/a")
	if err != nil || len(docs) != 1 || pathway != "builtin_webfetch" || cached {
		t.Fatalf("首次检索失败: docs=%v pathway=%q cached=%v err=%v", docs, pathway, cached, err)
	}
	if r1.calls != 1 {
		t.Fatalf("首次应调用检索路径 1 次: %d", r1.calls)
	}

	// 跨任务/跨实例：同 scope 同 query 直接命中共享缓存，零网络调用。
	chain2 := NewChain(&countingRetriever{name: "builtin_webfetch"}, &countingRetriever{name: "domain_direct"})
	chain2.SetCache("network:hosts-a", CacheTTLDefault, cache)
	docs2, pathway2, cached2, err := chain2.FetchWithCacheStatus(t.Context(), " http://docs.example/a ")
	if err != nil || len(docs2) != 1 || pathway2 != "builtin_webfetch" || !cached2 {
		t.Fatalf("跨任务缓存命中失败: docs=%v pathway=%q cached=%v err=%v", docs2, pathway2, cached2, err)
	}
	// 不同 scope（授权范围变更）不得串缓存。
	chain3 := NewChain(&countingRetriever{name: "builtin_webfetch"})
	chain3.SetCache("network:hosts-b", CacheTTLDefault, cache)
	_, _, cached3, err := chain3.FetchWithCacheStatus(t.Context(), "http://docs.example/a")
	if err != nil || cached3 {
		t.Fatalf("不同 scope 不得串缓存: cached=%v err=%v", cached3, err)
	}
}

func TestChainCacheTTLInvalidateAndFailureNotCached(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newPeakMemCache()
	cache.now = func() time.Time { return now }
	cache.max = 1
	r := &countingRetriever{name: "builtin_webfetch"}
	chain := NewChain(r)
	chain.SetCache("scope-a", time.Minute, cache)

	if _, _, _, err := chain.FetchWithCacheStatus(t.Context(), "http://docs.example/a"); err != nil {
		t.Fatal(err)
	}
	if r.calls != 1 {
		t.Fatalf("calls=%d", r.calls)
	}
	now = now.Add(2 * time.Minute) // TTL 过期
	if _, _, cached, err := chain.FetchWithCacheStatus(t.Context(), "http://docs.example/a"); err != nil || cached {
		t.Fatalf("TTL 过期应重新检索: cached=%v err=%v", cached, err)
	}
	if r.calls != 2 {
		t.Fatalf("TTL 过期后应再次调用检索路径: calls=%d", r.calls)
	}
	// 写失效。
	cache.invalidate("scope-a")
	if _, _, cached, err := chain.FetchWithCacheStatus(t.Context(), "http://docs.example/a"); err != nil || cached {
		t.Fatalf("失效后应重新检索: cached=%v err=%v", cached, err)
	}
	if r.calls != 3 {
		t.Fatalf("失效后 calls=%d want 3", r.calls)
	}
	// 检索失败绝不写缓存。
	r.fail = true
	if _, _, _, err := chain.FetchWithCacheStatus(t.Context(), "http://docs.example/fail"); err == nil {
		t.Fatal("检索失败必须报错")
	}
	if len(cache.entries) != 1 {
		t.Fatalf("失败不得写缓存: entries=%d", len(cache.entries))
	}
	// 容量上限：新 query 写入后仅保留 1 条。
	r.fail = false
	if _, _, _, err := chain.FetchWithCacheStatus(t.Context(), "http://docs.example/b"); err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) > cache.max {
		t.Fatalf("缓存容量超限: %d", len(cache.entries))
	}
}
