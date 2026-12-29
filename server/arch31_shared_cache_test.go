package server

// 任务 3.1 红断言（端到端 PG + fake 上游）：
// ① 同 (组件名, 精确版本) 跨任务命中共享缓存、不重复上游调用；
// ② 不同版本/组件名不串缓存；
// ③ 上游不可达 ⇒ cveFeed {unavailable:true} fail-closed，且不写缓存；
// ④ peaksearch 三路检索跨任务共享缓存 + 单任务 ≤3 次持久化上限，
//    X-Peak-Search-UI: 1 与人工批准门槛零放宽。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/cveintel"
	"github.com/Autumn-27/artex/db"
)

func arch31FakeCVEMCP(t *testing.T, respond func(name string, args map[string]any, n int64) (int, string)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := calls.Add(1)
		status, text := respond(req.Params.Name, req.Params.Arguments, n)
		if status != 0 && status != http.StatusOK {
			http.Error(w, "upstream down", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		txt, _ := json.Marshal(text)
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":%s}]}}`, txt)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestArch31CVECrossTaskSharedCache(t *testing.T) {
	s, pg := taskHallTestServer(t)
	taskA := taskHallCreateTask(t, pg, "arch31-cve-task-a")
	taskB := taskHallCreateTask(t, pg, "arch31-cve-task-b")
	assetID, err := pg.Assets().UpsertHTTPService(db.UpsertHTTPServiceReq{
		URL:          "https://arch31-cve.example.com/",
		Technologies: []string{"arch31lib 2.14.0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Assets().DeleteByIDs([]int64{assetID}) })
	for _, tid := range []int64{taskA.ID, taskB.ID} {
		if _, err := pg.Assets().AttachAssetsToTask(tid, []int64{assetID}, "arch31 跨任务共享缓存夹具"); err != nil {
			t.Fatal(err)
		}
	}

	var unavailable atomic.Bool
	var calls atomic.Int64 // 仅计 cve_match_component 上游判定调用；SearchRecent 不算
	srv, _ := arch31FakeCVEMCP(t, func(name string, args map[string]any, n int64) (int, string) {
		if name == "cve_match_component" {
			calls.Add(1)
		}
		if unavailable.Load() {
			return http.StatusServiceUnavailable, ""
		}
		if name == "cve_search" {
			return http.StatusOK, `[{"cve_id":"CVE-2026-31001","title":"arch31","cwe_ids":[],"in_cisa_kev":false,"affected_ranges":[],"fixed_versions":[],"references":[],"related_skills":[],"source_provenance":"nvd"}]`
		}
		ver, _ := args["version"].(string)
		if ver == "2.14.0" {
			return http.StatusOK, `[{"verdict":"affected","reason":"in range"}]`
		}
		return http.StatusOK, `[{"verdict":"not_affected","reason":"fixed"}]`
	})
	t.Setenv("CVE_MCP_URL", srv.URL)
	// 起始即清干净（派生库可能跨重复执行留存上次用例的 EvaluateRanges 缓存行）。
	if _, err := pg.Exec(`DELETE FROM cve_component_cache`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM cve_component_cache`) })

	cl, err := s.cveIntelClient()
	if err != nil || !cl.SharedCacheEnabled() {
		t.Fatalf("cveIntelClient 必须挂接跨任务共享缓存: err=%v", err)
	}
	in := db.CVEMatchInput{
		CVEID:         "CVE-2026-31001",
		Ecosystem:     "maven",
		ProductTokens: []string{"arch31lib"},
		Ranges:        []cveintel.Range{{From: "1.0", To: "2.14.1"}},
	}
	// 任务 A：首次按 (组件,精确版本) 判定 → 1 次上游。
	if _, err := pg.MatchCVEToAssets(t.Context(), cl, in); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("首次应查上游 1 次: %d", calls.Load())
	}
	// 任务 B：同 (组件,精确版本) 再匹配 → 命中共享缓存，零上游。
	if _, err := pg.MatchCVEToAssets(t.Context(), cl, in); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("同组件同精确版本跨任务不得重复上游: calls=%d", calls.Load())
	}
	var entries, hits int
	if err := pg.QueryRow(`SELECT count(*), COALESCE(sum(hit_count),0)
		FROM cve_component_cache WHERE component='arch31lib' AND exact_version='2.14.0'`).Scan(&entries, &hits); err != nil {
		t.Fatal(err)
	}
	if entries != 1 || hits < 1 {
		t.Fatalf("共享缓存应有 1 行且被命中: entries=%d hits=%d", entries, hits)
	}
	// cve_feed 的 MatchCVEToAssets 链同样复用该共享缓存（不重复上游版本判定）。
	rec := httptest.NewRecorder()
	s.cveFeed(rec, httptest.NewRequest("GET", "/api/cve/feed?days=3", nil))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"unavailable":true`) {
		t.Fatalf("cveFeed 应 200 且非 unavailable: %d %s", rec.Code, rec.Body.String())
	}
	// 不同精确版本必须重新判定（不串缓存）。
	in2 := in
	in2.Ranges = []cveintel.Range{{From: "2.14.1", To: "3.0"}}
	if _, err := pg.MatchCVEToAssets(t.Context(), cl, in2); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("不同区间/版本不得串缓存: calls=%d", calls.Load())
	}

	// 上游不可达 ⇒ cveFeed {unavailable:true} fail-closed，且不写/不覆盖缓存。
	unavailable.Store(true)
	var before int
	if err := pg.QueryRow(`SELECT count(*) FROM cve_component_cache`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	s.cveFeed(rec, httptest.NewRequest("GET", "/api/cve/feed?days=3", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"unavailable":true`) {
		t.Fatalf("上游不可达必须 {unavailable:true}: %d %s", rec.Code, rec.Body.String())
	}
	var after int
	if err := pg.QueryRow(`SELECT count(*) FROM cve_component_cache`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("上游不可达不得写缓存: before=%d after=%d", before, after)
	}
}

func arch31PeakProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			w.Header().Set("X-Artex-Egress-Decision", "deny")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		gets.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintf(w, "arch31-peak-doc:%s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv, &gets
}

func arch31PeakSearch(t *testing.T, s *Server, query string, taskID int64, withUI bool) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "repo": "strategy", "task_id": taskID})
	r := httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(string(body)))
	if withUI {
		r.Header.Set(peakSearchUIHeader, "1")
		// 本用例直调 handler 专测共享缓存/配额，不经 peakOperatorGate；
		// 注入通过双要素与四条件的闸门上下文（真实 HTTP 路由仍由 peakOperatorGate fail-closed）。
		nonce := peakIssueNonce("ARTEX")
		r = r.WithContext(context.WithValue(r.Context(), peakGateContextKey{}, peakGateInfo{
			Session:    peakOperatorSession{Subject: "ARTEX", Role: "operator", Nonce: nonce},
			Conditions: peakFourConditions{EgressApplicable: true},
		}))
	}
	rec := httptest.NewRecorder()
	s.peakSearch(rec, r)
	return rec
}

func TestArch31PeakSearchSharedCacheAndTaskQuota(t *testing.T) {
	peakResetForTest()
	s, pg := taskHallTestServer(t)
	taskA := taskHallCreateTask(t, pg, "arch31-peak-a")
	taskB := taskHallCreateTask(t, pg, "arch31-peak-b")
	proxy, gets := arch31PeakProxy(t)
	origProxy := s.m.globalProxy
	s.m.globalProxy = proxy.URL
	_, _ = pg.Exec(`DELETE FROM peak_search_cache`)
	_, _ = pg.Exec(`DELETE FROM peak_task_usage WHERE task_id IN ($1,$2)`, taskA.ID, taskB.ID)
	t.Cleanup(func() {
		s.m.globalProxy = origProxy
		_, _ = pg.Exec(`DELETE FROM peak_search_cache`)
		_, _ = pg.Exec(`DELETE FROM peak_task_usage WHERE task_id IN ($1,$2)`, taskA.ID, taskB.ID)
	})

	const url = "http://arch31.example/guide"
	// 任务 A 首次检索：1 次网络检索，结果落共享缓存。
	rec := arch31PeakSearch(t, s, url, taskA.ID, true)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"cache_hit":true`) {
		t.Fatalf("首次检索应 200 且非缓存命中: %d %s", rec.Code, rec.Body.String())
	}
	if gets.Load() != 1 {
		t.Fatalf("首次应触达代理 1 次: %d", gets.Load())
	}
	// 任务 B 同 query：跨任务命中共享缓存，零网络调用。
	rec = arch31PeakSearch(t, s, url, taskB.ID, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"cache_hit":true`) {
		t.Fatalf("跨任务应命中共享缓存: %d %s", rec.Code, rec.Body.String())
	}
	if gets.Load() != 1 {
		t.Fatalf("跨任务命中不得重复三路检索: gets=%d", gets.Load())
	}
	var nA, nB int
	if err := pg.QueryRow(`SELECT search_count FROM peak_task_usage WHERE task_id=$1`, taskA.ID).Scan(&nA); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`SELECT search_count FROM peak_task_usage WHERE task_id=$1`, taskB.ID).Scan(&nB); err != nil {
		t.Fatal(err)
	}
	if nA != 1 || nB != 1 {
		t.Fatalf("单任务计数应各为 1: A=%d B=%d", nA, nB)
	}

	// 单任务上限 ≤3（持久化库）：任务 A 第 2/3 次允许，第 4 次 429。
	for i := 2; i <= 3; i++ {
		if rec := arch31PeakSearch(t, s, fmt.Sprintf("http://arch31.example/p%d", i), taskA.ID, true); rec.Code != 200 {
			t.Fatalf("第 %d 次应允许: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := arch31PeakSearch(t, s, "http://arch31.example/overflow", taskA.ID, true); rec.Code != 429 {
		t.Fatalf("第 4 次必须 429（单任务 ≤3）: %d %s", rec.Code, rec.Body.String())
	}
	if err := pg.QueryRow(`SELECT search_count FROM peak_task_usage WHERE task_id=$1`, taskA.ID).Scan(&nA); err != nil || nA != 3 {
		t.Fatalf("配额计数应封顶 3: %d %v", nA, err)
	}

	// 跨重启持久：新 Server 实例（同 PG）仍拒绝任务 A。
	s2, _ := taskHallTestServer(t)
	if rec := arch31PeakSearch(t, s2, "http://arch31.example/restart", taskA.ID, true); rec.Code != 429 {
		t.Fatalf("跨重启配额必须持久: %d %s", rec.Code, rec.Body.String())
	}
	// UI 头门槛零放宽，且拒绝不消耗配额。
	if rec := arch31PeakSearch(t, s, "http://arch31.example/no-ui", taskB.ID, false); rec.Code != 403 {
		t.Fatalf("缺 UI 头必须 403: %d %s", rec.Code, rec.Body.String())
	}
	if err := pg.QueryRow(`SELECT search_count FROM peak_task_usage WHERE task_id=$1`, taskB.ID).Scan(&nB); err != nil || nB != 1 {
		t.Fatalf("403 不得消耗配额: %d %v", nB, err)
	}
}
