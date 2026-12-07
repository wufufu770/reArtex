package server

// K-07（模型判官 token 单独计量）测试：
//   - GET /api/metrics/adjudicator：真路由表 + JWT；五项与库内 SUM 一致（基线
//     差额口径——同库其它用例可能已有判官行）；零填充 30 行；普通 worker 行
//     不计入（分账验收）；days 夹取 1..90 / 非法回落 30；无 token 401。
//   - 判官调用 → llm_usage worker='adjudicator' 写入点：走 D-11-W3 Adjudicator
//     客户端真链路（adjudicator.go 自带 lane 标签）——假成员 provider 经
//     llmrec.Wrap 挂真实计量层，裁决一次后 usage 行 lane='adjudicator'。
//     注意：live 合并闸装配线（wireMergedGateDeps→sodAuditorAdjudicator）是
//     Tier-0 硬锁，lane 写点在装配面的一行补丁需人工 A-16 决策（差异登记）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
	"github.com/google/uuid"
)

type k07AdjudicatorResp struct {
	Days  int `json:"days"`
	Total struct {
		Day          string `json:"day"`
		Calls        int    `json:"calls"`
		InputTokens  int64  `json:"input_tokens"`
		OutputTokens int64  `json:"output_tokens"`
		CacheRead    int64  `json:"cache_read"`
		CacheWrite   int64  `json:"cache_write"`
	} `json:"total"`
	Daily []struct {
		Day          string `json:"day"`
		Calls        int    `json:"calls"`
		InputTokens  int64  `json:"input_tokens"`
		OutputTokens int64  `json:"output_tokens"`
		CacheRead    int64  `json:"cache_read"`
		CacheWrite   int64  `json:"cache_write"`
	} `json:"daily"`
}

func k07MetricsDo(t *testing.T, s *Server, tok, query string) k07AdjudicatorResp {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/metrics/adjudicator"+query, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/metrics/adjudicator%s 应 200: %d %s", query, rec.Code, rec.Body.String())
	}
	var res k07AdjudicatorResp
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	return res
}

func TestAdjudicatorMetricsEndpoint(t *testing.T) {
	s, pg := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	prof := "k07-metrics-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, prof)
	})

	// 基线差额：同库其它用例可能已有判官行，断言用 delta 不用绝对值。
	before := k07MetricsDo(t, s, tok, "?days=30")
	if len(before.Daily) != 30 {
		t.Fatalf("零填充应恒 30 行: %d", len(before.Daily))
	}

	row := func(worker string, in, out, cr, cw int) *db.LLMUsage {
		return &db.LLMUsage{Worker: worker, Model: "k07-model", ProfileName: prof,
			InputTokens: in, OutputTokens: out, CacheRead: cr, CacheWrite: cw, Status: "ok"}
	}
	// 判官一行 + 普通 worker/planner 各一行（分账：后两者不得计入）。
	if err := pg.InsertLLMUsage(row("adjudicator", 500, 60, 5, 2)); err != nil {
		t.Fatal(err)
	}
	after := k07MetricsDo(t, s, tok, "?days=30")
	if d := after.Total.InputTokens - before.Total.InputTokens; d != 500 {
		t.Fatalf("判官输入 delta=%d, want 500", d)
	}
	if d := after.Total.OutputTokens - before.Total.OutputTokens; d != 60 {
		t.Fatalf("判官输出 delta=%d, want 60", d)
	}
	if d := after.Total.CacheRead - before.Total.CacheRead; d != 5 {
		t.Fatalf("判官缓存读 delta=%d, want 5", d)
	}
	if d := after.Total.CacheWrite - before.Total.CacheWrite; d != 2 {
		t.Fatalf("判官缓存写 delta=%d, want 2", d)
	}
	if d := after.Total.Calls - before.Total.Calls; d != 1 {
		t.Fatalf("判官次数 delta=%d, want 1", d)
	}
	// 逐日桶与 total 一致（五项数字与库内 sum 一致的接口形态验收）。
	var daySum struct{ calls, in, out, cr, cw int64 }
	for _, d := range after.Daily {
		daySum.calls += int64(d.Calls)
		daySum.in += d.InputTokens
		daySum.out += d.OutputTokens
		daySum.cr += d.CacheRead
		daySum.cw += d.CacheWrite
	}
	if daySum.calls != int64(after.Total.Calls) || daySum.in != after.Total.InputTokens ||
		daySum.out != after.Total.OutputTokens || daySum.cr != after.Total.CacheRead || daySum.cw != after.Total.CacheWrite {
		t.Fatalf("逐日求和 ≠ total: %+v vs %+v", daySum, after.Total)
	}

	// 分账：普通 worker 行插入后判官五项**零变化**（验收标准②）。
	if err := pg.InsertLLMUsage(row("worker", 123_456, 65_432, 999, 888)); err != nil {
		t.Fatal(err)
	}
	if err := pg.InsertLLMUsage(row("planner", 50_000, 5_000, 0, 0)); err != nil {
		t.Fatal(err)
	}
	afterWorker := k07MetricsDo(t, s, tok, "?days=30")
	if afterWorker.Total.InputTokens != after.Total.InputTokens ||
		afterWorker.Total.OutputTokens != after.Total.OutputTokens ||
		afterWorker.Total.Calls != after.Total.Calls {
		t.Fatalf("普通 worker 行混入判官统计: before=%+v after=%+v", after.Total, afterWorker.Total)
	}

	// days 夹取：>90 → 90 行；非法/0 → 默认 30 行。
	if res := k07MetricsDo(t, s, tok, "?days=999"); len(res.Daily) != 90 || res.Days != 90 {
		t.Fatalf("days=999 应夹到 90: days=%d 行数=%d", res.Days, len(res.Daily))
	}
	if res := k07MetricsDo(t, s, tok, "?days=abc"); len(res.Daily) != 30 || res.Days != 30 {
		t.Fatalf("days=abc 应回落 30: days=%d 行数=%d", res.Days, len(res.Daily))
	}
	if res := k07MetricsDo(t, s, tok, "?days=0"); res.Days != 30 {
		t.Fatalf("days=0 应回落 30: %d", res.Days)
	}

	// 无 token 401（metrics 面不豁免鉴权）。
	req := httptest.NewRequest("GET", "/api/metrics/adjudicator", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401: %d", rec.Code)
	}
}

// TestAdjudicatorClientLaneMetering 验收锚：跑一次模型判官裁决，llm_usage 新增
// worker='adjudicator' 的行（K-07 写入点）。链路全真：D-11-W3 Adjudicator 客户端
// → llmrec.Recorder（真实计量层，真 pg）→ 假上游 SSE 文本结论。
func TestAdjudicatorClientLaneMetering(t *testing.T) {
	s, pg := taskHallTestServer(t)
	profName := "k07-client-prof-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, profName)
	})

	// 假上游：OpenAI SSE 文本流，正文是一行严格裁决 JSON（allow + scope_verified）
	// ——streamCollectText 收集文本，parseAdjudicationVerdict 严格解析。
	var sawAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sawAuth.Store("seen")
		verdict := `{"action":"allow","risk_class":"low","scope_verified":true,"reason":"k07 裁决通过"}`
		sse := "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0," +
			"\"delta\":{\"role\":\"assistant\",\"content\":" + jsonMustQuote(verdict) + "}}]}\n\n" +
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]," +
			"\"usage\":{\"prompt_tokens\":90,\"completion_tokens\":25,\"total_tokens\":115}}\n\n" +
			"data: [DONE]\n"
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer upstream.Close()

	// 真 norma provider（走完整 buildBody/doStream 路径）包 llmrec.Recorder——
	// usage 行由真实计量层写 pg，profile_name 即 Recorder 的 profName。
	cfg, err := agent.ConfigFrom("openai", "k07-model", upstream.URL, "k07-key-1234", "").NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	member := llmrec.Wrap(cfg, pg, "k07-model", profName, "", "", func() bool { return false })

	adj := NewAdjudicator()
	adj.Profile = func(context.Context) (int64, bool) { return 42, true }
	adj.Member = func(context.Context, int64) (llm.Provider, bool) { return member, true }
	var meteredFlag atomic.Bool
	adj.AuditSink = func(a AdjudicationAudit) { meteredFlag.Store(a.Metered) }

	v, rec := adj.Adjudicate(context.Background(), AdjudicationRequest{
		TaskID: "k07", ToolKey: "nuclei_scan", ActionSummary: "k07 测试裁决",
		ScopeAssessed: true, ScopeIn: true, ActionClass: "execute", // AUTO-29 授权前提（计量语义无关，但 allow 需确定性前提在位）
	})
	if v.Action != "allow" || !v.ScopeVerified {
		t.Fatalf("裁决结论错: %+v（fail_reason=%q）", v, rec.FailReason)
	}
	if !rec.Metered || !meteredFlag.Load() {
		t.Fatalf("裁决应挂独立 lane（Metered=true，含审计留痕口径）")
	}
	if sawAuth.Load() == nil {
		t.Fatalf("上游未被调用")
	}

	// 验收锚：llm_usage 行 lane='adjudicator'，五项与假上游 usage 一致。
	var worker string
	var in, out int64
	if err := pg.QueryRow(`SELECT worker, input_tokens, output_tokens FROM llm_usage
WHERE profile_name=$1 ORDER BY id DESC LIMIT 1`, profName).Scan(&worker, &in, &out); err != nil {
		t.Fatalf("llm_usage 应有本次裁决的计量行: %v", err)
	}
	if worker != AdjudicatorUsageLane {
		t.Fatalf("usage lane = %q, want %q（判官分账写入点）", worker, AdjudicatorUsageLane)
	}
	if in != 90 || out != 25 {
		t.Fatalf("usage 五项与上游 usage 不一致: in=%d out=%d, want 90/25", in, out)
	}

	// 聚合面闭环：/api/metrics/adjudicator 能看到刚才那次裁决（次数 ≥ 1）。
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	res := k07MetricsDo(t, s, tok, "?days=30")
	if res.Total.Calls < 1 {
		t.Fatalf("聚合应含本次裁决: %+v", res.Total)
	}
}

// jsonMustQuote 把字符串序列化成 JSON 字符串字面量（塞进 SSE 帧里嵌裁决 JSON 用）。
func jsonMustQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
