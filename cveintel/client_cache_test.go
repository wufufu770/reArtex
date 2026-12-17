package cveintel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cacheFakeMCP 是可计数、可编程的 Streamable MCP /mcp fake（仅本测试文件用）。
type cacheFakeMCP struct {
	srv     *httptest.Server
	hits    atomic.Int64
	mu      sync.Mutex
	respond func(name string, args map[string]any, hit int64) (int, string)
}

func newCacheFakeMCP(t *testing.T, respond func(name string, args map[string]any, hit int64) (int, string)) *cacheFakeMCP {
	t.Helper()
	f := &cacheFakeMCP{respond: respond}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		hit := f.hits.Add(1)
		status := http.StatusOK
		text := cacheDefaultText(req.Params.Name, req.Params.Arguments)
		if f.respond != nil {
			f.mu.Lock()
			status, text = f.respond(req.Params.Name, req.Params.Arguments, hit)
			f.mu.Unlock()
		}
		if status != 0 && status != http.StatusOK {
			http.Error(w, "boom", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		textJSON, _ := json.Marshal(text)
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":%s}]}}`, textJSON)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func cacheDefaultText(name string, args map[string]any) string {
	switch name {
	case "cve_lookup":
		id, _ := args["cve_id"].(string)
		return fmt.Sprintf(`{"schema_version":"cve_intel.v1","cve_id":%q,"title":"t","cwe_ids":[],"in_cisa_kev":false,"affected_ranges":[],"fixed_versions":[],"references":[],"related_skills":[],"source_provenance":"nvd"}`, id)
	case "cve_search":
		return `[{"cve_id":"CVE-2024-0001","title":"cached","cwe_ids":[],"in_cisa_kev":false,"affected_ranges":[],"fixed_versions":[],"references":[],"related_skills":[],"source_provenance":"nvd"}]`
	case "cve_match_component":
		return `[{"verdict":"affected","reason":"r","cve":{"schema_version":"cve_intel.v1","cve_id":"CVE-2021-44228","cwe_ids":[],"in_cisa_kev":false,"affected_ranges":[],"fixed_versions":[],"references":[],"related_skills":[],"source_provenance":"nvd"}}]`
	case "cve_sync_status":
		return `{"sources":{"kev":{"last_sync":"","last_success":"","last_attempt":"","last_error":"","records":0,"stale":false}},"total_records":0}`
	default:
		return `{}`
	}
}

func newCacheClient(t *testing.T, f *cacheFakeMCP) *Client {
	t.Helper()
	c, err := New(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// 命中不出网 + TTL 到期后重新出网。
func TestResultCacheHitAndTTL(t *testing.T) {
	f := newCacheFakeMCP(t, nil)
	c := newCacheClient(t, f)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		rec, err := c.Lookup(ctx, "CVE-2021-44228")
		if err != nil || rec == nil || rec.CVEID != "CVE-2021-44228" {
			t.Fatalf("lookup[%d] = %+v, %v", i, rec, err)
		}
	}
	if got := f.hits.Load(); got != 1 {
		t.Fatalf("命中缓存不应出网: hits=%d want 1", got)
	}
	now = now.Add(cacheTTL - time.Second)
	if _, err := c.Lookup(ctx, "CVE-2021-44228"); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 1 {
		t.Fatalf("TTL 未到期应继续命中: hits=%d want 1", got)
	}
	now = now.Add(2 * time.Second) // 越过 TTL
	if _, err := c.Lookup(ctx, "CVE-2021-44228"); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("TTL 到期后应重新出网: hits=%d want 2", got)
	}
}

// 错误不缓存：先 5xx 再 200，第二次必须真正出网并成功；协议错误同样不缓存。
func TestResultCacheErrorsNotCached(t *testing.T) {
	f := newCacheFakeMCP(t, func(name string, args map[string]any, hit int64) (int, string) {
		if hit == 1 {
			return http.StatusInternalServerError, ""
		}
		return http.StatusOK, cacheDefaultText(name, args)
	})
	c := newCacheClient(t, f)
	ctx := context.Background()

	if _, err := c.Lookup(ctx, "CVE-2021-44228"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("首次 500 必须 ErrUnavailable: %v", err)
	}
	if got := f.hits.Load(); got != 1 {
		t.Fatalf("hits=%d want 1", got)
	}
	rec, err := c.Lookup(ctx, "CVE-2021-44228")
	if err != nil || rec == nil || rec.CVEID != "CVE-2021-44228" {
		t.Fatalf("错误后第二次必须重新出网并成功: %+v, %v", rec, err)
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("hits=%d want 2", got)
	}
	if _, err := c.Lookup(ctx, "CVE-2021-44228"); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("成功结果应被缓存: hits=%d want 2", got)
	}

	// 协议错误（非法 JSON 文本）不缓存。
	fp := newCacheFakeMCP(t, func(name string, args map[string]any, hit int64) (int, string) {
		if hit == 1 {
			return http.StatusOK, "{bad-json"
		}
		return http.StatusOK, cacheDefaultText(name, args)
	})
	cp := newCacheClient(t, fp)
	if _, err := cp.Search(ctx, "q", 10); !errors.Is(err, ErrProtocol) {
		t.Fatalf("首次非法输出必须 ErrProtocol: %v", err)
	}
	if recs, err := cp.Search(ctx, "q", 10); err != nil || len(recs) != 1 {
		t.Fatalf("协议错误后第二次必须重新出网并成功: %+v, %v", recs, err)
	}
	if got := fp.hits.Load(); got != 2 {
		t.Fatalf("协议错误不得缓存: hits=%d want 2", got)
	}
}

// found:false 不缓存（可能随 sidecar 同步变为 found）。
func TestResultCacheLookupNotFoundNotCached(t *testing.T) {
	f := newCacheFakeMCP(t, func(name string, args map[string]any, hit int64) (int, string) {
		return http.StatusOK, `{"schema_version":"cve_intel.v1","found":false,"cve_id":"CVE-2099-0001"}`
	})
	c := newCacheClient(t, f)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		rec, err := c.Lookup(ctx, "CVE-2099-0001")
		if rec != nil || err != nil {
			t.Fatalf("not-found 必须 (nil,nil): %+v, %v", rec, err)
		}
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("found:false 不得缓存: hits=%d want 2", got)
	}
}

// SearchRecent（水位推进原语）与 SyncStatus（状态探测）不缓存。
func TestResultCacheSearchRecentAndSyncStatusNotCached(t *testing.T) {
	f := newCacheFakeMCP(t, nil)
	c := newCacheClient(t, f)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := c.SearchRecent(ctx, "2026-01-01T00:00:00Z", 10); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("SearchRecent 不得缓存: hits=%d want 2", got)
	}
	before := f.hits.Load()
	for i := 0; i < 2; i++ {
		if _, err := c.SyncStatus(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.hits.Load() - before; got != 2 {
		t.Fatalf("SyncStatus 不得缓存: hits=%d want 2", got)
	}
}

// 不同入参不串用（lookup / search / match / evaluate ranges）。
func TestResultCacheArgsIsolated(t *testing.T) {
	f := newCacheFakeMCP(t, nil)
	c := newCacheClient(t, f)
	ctx := context.Background()

	r1, err := c.Lookup(ctx, "CVE-2021-44228")
	if err != nil || r1.CVEID != "CVE-2021-44228" {
		t.Fatalf("lookup A = %+v, %v", r1, err)
	}
	r2, err := c.Lookup(ctx, "CVE-2022-0001")
	if err != nil || r2.CVEID != "CVE-2022-0001" {
		t.Fatalf("lookup B = %+v, %v", r2, err)
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("不同 cve_id 必须各自出网: hits=%d want 2", got)
	}
	r1b, err := c.Lookup(ctx, "CVE-2021-44228")
	if err != nil || r1b.CVEID != "CVE-2021-44228" || f.hits.Load() != 2 {
		t.Fatalf("lookup A 命中缓存错误: %+v, %v, hits=%d", r1b, err, f.hits.Load())
	}

	for _, q := range []string{"alpha", "beta"} {
		if _, err := c.Search(ctx, q, 10); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Search(ctx, "alpha", 20); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 5 {
		t.Fatalf("不同 query/limit 不得串用: hits=%d want 5", got)
	}
	if _, err := c.Search(ctx, "alpha", 10); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 5 {
		t.Fatalf("相同 query+limit 应命中: hits=%d want 5", got)
	}

	for _, v := range []string{"2.14.1", "2.15.0"} {
		if _, err := c.MatchComponent(ctx, "maven", "log4j-core", v); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.hits.Load(); got != 7 {
		t.Fatalf("不同 version 不得串用: hits=%d want 7", got)
	}
	if _, err := c.MatchComponent(ctx, "maven", "log4j-core", "2.14.1"); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 7 {
		t.Fatalf("相同组件版本应命中: hits=%d want 7", got)
	}

	rangesA := []Range{{Events: []RangeEvent{{"introduced": "1.0"}, {"fixed": "2.0"}}}}
	rangesB := []Range{{From: "1.0", To: "1.9"}}
	if _, _, err := c.EvaluateRanges(ctx, "npm", "1.5.0", rangesA); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.EvaluateRanges(ctx, "npm", "1.5.0", rangesB); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 9 {
		t.Fatalf("不同 ranges 不得串用: hits=%d want 9", got)
	}
	if _, _, err := c.EvaluateRanges(ctx, "npm", "1.5.0", rangesA); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != 9 {
		t.Fatalf("相同 ranges 应命中: hits=%d want 9", got)
	}
}

// 命中返回的是重新解码的新副本：改写 RelatedSkills 等字段不污染缓存。
func TestResultCacheReturnsFreshCopies(t *testing.T) {
	f := newCacheFakeMCP(t, nil)
	c := newCacheClient(t, f)
	ctx := context.Background()

	rec1, err := c.Lookup(ctx, "CVE-2021-44228")
	if err != nil {
		t.Fatal(err)
	}
	rec1.Title = "mutated"
	rec1.RelatedSkills = append(rec1.RelatedSkills, "injected-skill")
	rec2, err := c.Lookup(ctx, "CVE-2021-44228")
	if err != nil {
		t.Fatal(err)
	}
	if rec2.Title != "t" || len(rec2.RelatedSkills) != 0 {
		t.Fatalf("lookup 命中必须是新副本: %+v", rec2)
	}
	if got := f.hits.Load(); got != 1 {
		t.Fatalf("hits=%d want 1", got)
	}

	recs1, err := c.Search(ctx, "q", 10)
	if err != nil {
		t.Fatal(err)
	}
	recs1[0].Title = "mutated"
	recs1[0].RelatedSkills = append(recs1[0].RelatedSkills, "mutated-skill")
	recs2, err := c.Search(ctx, "q", 10)
	if err != nil {
		t.Fatal(err)
	}
	if recs2[0].Title != "cached" || len(recs2[0].RelatedSkills) != 0 {
		t.Fatalf("search 命中必须是新副本: %+v", recs2[0])
	}
	if got := f.hits.Load(); got != 2 {
		t.Fatalf("hits=%d want 2", got)
	}

	items1, err := c.MatchComponent(ctx, "maven", "p", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	items1[0].Verdict = "maybe"
	items1[0].Cve.RelatedSkills = append(items1[0].Cve.RelatedSkills, "mutated-skill")
	items2, err := c.MatchComponent(ctx, "maven", "p", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	if items2[0].Verdict != "affected" || len(items2[0].Cve.RelatedSkills) != 0 {
		t.Fatalf("match 命中必须是新副本: %+v", items2[0])
	}
	if got := f.hits.Load(); got != 3 {
		t.Fatalf("hits=%d want 3", got)
	}
}

// 条目上限驱逐：达到 512 后插入第 513 条，淘汰插入序号最小者（最旧）。
func TestResultCacheEvictionAtCapacity(t *testing.T) {
	f := newCacheFakeMCP(t, nil)
	c := newCacheClient(t, f)
	ctx := context.Background()
	const n = cacheMaxEntries + 1
	q := func(i int) string { return fmt.Sprintf("q-%04d", i) }
	for i := 0; i < n; i++ {
		if _, err := c.Search(ctx, q(i), 10); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.hits.Load(); got != int64(n) {
		t.Fatalf("首轮应各出网一次: hits=%d want %d", got, n)
	}
	// 未到上限前写入的 q(1) 与 q(n-1) 仍在缓存。
	if _, err := c.Search(ctx, q(1), 10); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Search(ctx, q(n-1), 10); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != int64(n) {
		t.Fatalf("q(1)/q(n-1) 应仍在缓存: hits=%d want %d", got, n)
	}
	// 最旧的 q(0) 已被淘汰 ⇒ 重新出网。
	if _, err := c.Search(ctx, q(0), 10); err != nil {
		t.Fatal(err)
	}
	if got := f.hits.Load(); got != int64(n+1) {
		t.Fatalf("最旧条目应被淘汰: hits=%d want %d", got, n+1)
	}
}

// 并发安全：多 goroutine 并发读写同一 Client 的缓存，结果一致且无错误。
func TestResultCacheConcurrentSafe(t *testing.T) {
	f := newCacheFakeMCP(t, nil)
	c := newCacheClient(t, f)
	ctx := context.Background()
	const goroutines = 16
	const perG = 25
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*perG)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				id := fmt.Sprintf("CVE-2021-%04d", (g+i)%8)
				rec, err := c.Lookup(ctx, id)
				if err != nil {
					errs <- err
					return
				}
				if rec == nil || rec.CVEID != id {
					errs <- fmt.Errorf("lookup %s = %+v", id, rec)
					return
				}
				rec.RelatedSkills = append(rec.RelatedSkills, fmt.Sprintf("s-%d-%d", g, i))
				if _, err := c.Search(ctx, fmt.Sprintf("q%d", (g+i)%4), 10); err != nil {
					errs <- err
					return
				}
				if _, err := c.MatchComponent(ctx, "maven", "p", fmt.Sprintf("1.%d", (g+i)%3)); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发调用失败: %v", err)
	}
	if hits := f.hits.Load(); hits == 0 || hits > int64(goroutines*perG*3) {
		t.Fatalf("并发请求计数异常: hits=%d", hits)
	}
}
