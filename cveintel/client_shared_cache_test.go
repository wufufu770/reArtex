package cveintel

// 任务 3.1 红断言：进程内缓存之上叠加 DB 跨任务共享层（按组件名 + 精确版本）。
// ① 同 (组件,精确版本) 跨实例/跨任务只查一次上游；
// ② 不同组件/精确版本不串缓存；
// ③ TTL / 容量 / 失效生效且上游不可达绝不写缓存。

import (
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sharedCacheMem 是测试用共享缓存持久面（模拟 PostgreSQL 跨任务/跨进程共享）。
type sharedCacheMem struct {
	mu      sync.Mutex
	entries map[string]sharedCacheMemEntry
	now     func() time.Time
	max     int
}

type sharedCacheMemEntry struct {
	scope, component, exactVersion, cveID, verdict, source string
	result                                                 json.RawMessage
	expires                                                time.Time
	seq                                                    uint64
}

func newSharedCacheMem() *sharedCacheMem {
	return &sharedCacheMem{entries: map[string]sharedCacheMemEntry{}, now: time.Now, max: 512}
}

func (m *sharedCacheMem) CVEComponentCacheGet(key string) (json.RawMessage, bool, error) {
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

func (m *sharedCacheMem) CVEComponentCachePut(key, scope, component, exactVersion, cveID, verdict, source string, result json.RawMessage, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, e := range m.entries {
		if !now.Before(e.expires) {
			delete(m.entries, k)
		}
	}
	if _, ok := m.entries[key]; !ok && len(m.entries) >= m.max {
		var oldest string
		var seq uint64
		first := true
		for k, e := range m.entries {
			if first || e.seq < seq {
				oldest, seq, first = k, e.seq, false
			}
		}
		if oldest != "" {
			delete(m.entries, oldest)
		}
	}
	m.entries[key] = sharedCacheMemEntry{scope: scope, component: component, exactVersion: exactVersion,
		cveID: cveID, verdict: verdict, source: source, result: result, expires: now.Add(ttl), seq: uint64(len(m.entries)) + 1}
	return nil
}

func (m *sharedCacheMem) CVEComponentCacheInvalidateComponent(component, exactVersion string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.entries {
		if e.component == component && (exactVersion == "" || e.exactVersion == exactVersion) {
			delete(m.entries, k)
		}
	}
	return nil
}

func (m *sharedCacheMem) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

// 版本感知的 fake：上游按精确版本返回三态判定，计数即「上游调用次数」。
func versionFakeMCP(t *testing.T) (*cacheFakeMCP, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	f := newCacheFakeMCP(t, func(name string, args map[string]any, hit int64) (int, string) {
		calls.Add(1)
		ver, _ := args["version"].(string)
		switch ver {
		case "2.14.0":
			return http.StatusOK, `[{"verdict":"affected","reason":"in range 2.14.0"}]`
		case "2.15.0":
			return http.StatusOK, `[{"verdict":"not_affected","reason":"fixed in 2.15.0"}]`
		default:
			return http.StatusOK, `[{"verdict":"maybe","reason":"unknown version"}]`
		}
	})
	return f, &calls
}

func TestSharedCacheMatchComponentCrossInstance(t *testing.T) {
	f, calls := versionFakeMCP(t)
	shared := newSharedCacheMem()
	c1 := newCacheClient(t, f)
	c1.SetSharedCache(shared)
	if !c1.SharedCacheEnabled() {
		t.Fatal("SetSharedCache 后 SharedCacheEnabled 应为 true")
	}
	// 任务 1：首次查询 (maven, log4j-core, 2.14.0) → 1 次上游。
	items, err := c1.MatchComponent(t.Context(), "maven", "log4j-core", "2.14.0")
	if err != nil || len(items) != 1 || items[0].Verdict != "affected" {
		t.Fatalf("首次判定失败: %+v %v", items, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("首次应调上游 1 次: %d", calls.Load())
	}
	if shared.len() != 1 {
		t.Fatalf("共享缓存应落 1 条: %d", shared.len())
	}
	// 任务 2：全新 Client（进程/任务隔离）复用同一共享缓存 → 零上游调用。
	c2 := newCacheClient(t, f)
	c2.SetSharedCache(shared)
	items2, err := c2.MatchComponent(t.Context(), "maven", "log4j-core", "2.14.0")
	if err != nil || len(items2) != 1 || items2[0].Verdict != "affected" {
		t.Fatalf("跨任务命中失败: %+v %v", items2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("同 (组件,精确版本) 跨任务不得重复上游: calls=%d", calls.Load())
	}
	// 不同精确版本 / 不同组件名不得串缓存。
	if _, err := c2.MatchComponent(t.Context(), "maven", "log4j-core", "2.15.0"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("不同版本必须重新查上游: calls=%d", calls.Load())
	}
	if _, err := c1.MatchComponent(t.Context(), "maven", "log4j", "2.14.0"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("不同组件名必须重新查上游: calls=%d", calls.Load())
	}
}

func TestSharedCacheEvaluateRangesCrossInstance(t *testing.T) {
	f, calls := versionFakeMCP(t)
	shared := newSharedCacheMem()
	c1 := newCacheClient(t, f)
	c1.SetSharedCache(shared)
	ranges := []Range{{From: "2.0", To: "2.15.0"}}
	if _, _, err := c1.EvaluateRanges(t.Context(), "maven", "2.14.0", ranges); err != nil {
		t.Fatal(err)
	}
	c2 := newCacheClient(t, f)
	c2.SetSharedCache(shared)
	v, _, err := c2.EvaluateRanges(t.Context(), "maven", "2.14.0", ranges)
	if err != nil || v != "affected" {
		t.Fatalf("跨任务区间求值缓存命中失败: %q %v", v, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("EvaluateRanges 跨任务不得重复上游: calls=%d", calls.Load())
	}
	if _, _, err := c2.EvaluateRanges(t.Context(), "maven", "2.15.0", ranges); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("不同精确版本不得串缓存: calls=%d", calls.Load())
	}
}

func TestSharedCacheTTLInvalidateCapacityAndUnavailable(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var callNum atomic.Int64
	f := newCacheFakeMCP(t, func(name string, args map[string]any, hit int64) (int, string) {
		n := callNum.Add(1)
		if n == 1 {
			return http.StatusServiceUnavailable, "" // 上游不可达
		}
		return http.StatusOK, `[{"verdict":"affected","reason":"ok"}]`
	})
	shared := newSharedCacheMem()
	shared.now = func() time.Time { return now }
	shared.max = 1
	c := newCacheClient(t, f)
	c.now = func() time.Time { return now }
	c.SetSharedCache(shared)

	// ① 上游不可达 ⇒ ErrUnavailable，绝不写缓存。
	if _, err := c.MatchComponent(t.Context(), "maven", "arch31-lib", "1.0.0"); err == nil || err.Error() == "" {
		t.Fatal("503 必须报错")
	}
	if shared.len() != 0 {
		t.Fatalf("上游不可达绝不能写共享缓存: entries=%d", shared.len())
	}
	// ② 成功才写；TTL 到点后重新出网。
	if _, err := c.MatchComponent(t.Context(), "maven", "arch31-lib", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if shared.len() != 1 {
		t.Fatalf("成功应写 1 条: %d", shared.len())
	}
	now = now.Add(SharedCacheTTL + time.Second)
	if _, err := c.MatchComponent(t.Context(), "maven", "arch31-lib", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if callNum.Load() != 3 {
		t.Fatalf("TTL 到点应重新出网: calls=%d", callNum.Load())
	}
	// ③ 容量上限 1：不同组件写入应驱逐最旧条目。
	if _, err := c.MatchComponent(t.Context(), "maven", "arch31-other", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if shared.len() != 1 {
		t.Fatalf("共享缓存应受容量上限约束: entries=%d", shared.len())
	}
	// ④ 写失效：按组件+精确版本失效后重新出网。
	if err := shared.CVEComponentCacheInvalidateComponent("arch31-other", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MatchComponent(t.Context(), "maven", "arch31-other", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if callNum.Load() != 5 {
		t.Fatalf("失效后必须重新出网: calls=%d", callNum.Load())
	}
}
