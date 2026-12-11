package peaksearch

// I-04（0.15.214）检索链测试：域名直取器的范围门（空范围 fail-closed / 范围外
// 拒 / 范围内通过）、MCP 检索解析（结构化 / 宽容整段）、路径 1 失败降级路径 3、
// 熔断窗与重置。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDomainRetrieverScopeGate(t *testing.T) {
	dr := &DomainRetriever{} // 空范围 = 本路关闭（fail-closed）
	if _, err := dr.Fetch(context.Background(), "https://127.0.0.1/x"); err == nil {
		t.Fatal("空范围应 fail-closed 拒绝")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>目标域正文 peak</html>"))
	}))
	defer srv.Close()
	ok := &DomainRetriever{Client: srv.Client(), AllowedHosts: []string{"127.0.0.1"}}
	docs, err := ok.Fetch(context.Background(), srv.URL)
	if err != nil || len(docs) != 1 {
		t.Fatalf("范围内直取应通过: %v", err)
	}
	if docs[0].PathwayUsed != "domain_direct" || !strings.Contains(docs[0].RawText, "目标域正文") {
		t.Fatalf("归一化文档不一致: %+v", docs[0])
	}
	out := &DomainRetriever{Client: srv.Client(), AllowedHosts: []string{"example.com"}}
	if _, err := out.Fetch(context.Background(), srv.URL); err == nil || !strings.Contains(err.Error(), "不在授权目标域范围") {
		t.Fatalf("范围外应拒绝: %v", err)
	}
	// 子域后缀匹配：allow=example.com 覆盖 a.example.com（判定单测，不发请求）。
	sub := &DomainRetriever{AllowedHosts: []string{"example.com"}}
	if !sub.inScope("a.example.com") || sub.inScope("example.com.evil.io") || sub.inScope("127.0.0.1") {
		t.Fatal("host 后缀匹配判定不对")
	}
}

func TestMCPRetrieverParsesResults(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotQuery = body["query"]
		w.Write([]byte(`{"results":[{"url":"http://a/x","title":"T1","snippet":"片段一"},{"url":"","title":"","content":"正文二"}]}`))
	}))
	defer srv.Close()
	m := &MCPRetriever{NameStr: "mcp:searxng", Endpoint: srv.URL, Client: srv.Client()}
	docs, err := m.Fetch(context.Background(), "尖峰检索词")
	if err != nil || len(docs) != 2 {
		t.Fatalf("结构化结果应解析出 2 条: %d %v", len(docs), err)
	}
	if docs[0].Title != "T1" || docs[0].RawText != "片段一" || docs[0].PathwayUsed != "mcp:searxng" {
		t.Fatalf("首条解析不一致: %+v", docs[0])
	}
	if docs[1].RawText != "正文二" {
		t.Fatalf("content 兜底不一致: %+v", docs[1])
	}
	if gotQuery != "尖峰检索词" {
		t.Fatalf("查询词应透传: %q", gotQuery)
	}
	// 非结构化响应：整段当原文（宽容口径）。
	raw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("纯文本检索结果正文"))
	}))
	defer raw.Close()
	m2 := &MCPRetriever{Endpoint: raw.URL, Client: raw.Client()}
	docs2, err := m2.Fetch(context.Background(), "q")
	if err != nil || len(docs2) != 1 || !strings.Contains(docs2[0].RawText, "纯文本检索结果") {
		t.Fatalf("非结构化应整段成文: %v %+v", err, docs2)
	}
	// HTTP 500 → 错误（链据此降级）。
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer bad.Close()
	m3 := &MCPRetriever{Endpoint: bad.URL, Client: bad.Client()}
	if _, err := m3.Fetch(context.Background(), "q"); err == nil {
		t.Fatal("HTTP 500 应报错")
	}
}

func TestChainDegradesFromWebFetchToDomain(t *testing.T) {
	// 路径 1 首次命中 429（模拟限流）→ 链降级路径 3 域名直取（同 host 200）。
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt64(&hits, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("降级后拿到的目标域正文"))
	}))
	defer srv.Close()
	chain := NewChain(
		&WebFetchRetriever{Client: srv.Client()},
		&DomainRetriever{Client: srv.Client(), AllowedHosts: []string{"127.0.0.1"}},
	)
	docs, used, err := chain.Fetch(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("降级应成功: %v", err)
	}
	if used != "domain_direct" || docs[0].PathwayUsed != "domain_direct" {
		t.Fatalf("应命中路径 3: used=%s doc=%+v", used, docs[0])
	}
	if !strings.Contains(docs[0].RawText, "降级后拿到") {
		t.Fatalf("正文不一致: %+v", docs[0])
	}
}

func TestChainBreakerCooldownAndReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	chain := NewChain(&WebFetchRetriever{Client: srv.Client()}, &ManualRetriever{})
	ctx := context.Background()
	// 连续 3 次失败 → webfetch 进 5 分钟熔断窗；此后 manual 兜底仍可用。
	for i := 0; i < 3; i++ {
		_, _, _ = chain.Fetch(ctx, "https://127.0.0.1/x")
	}
	chain.mu.Lock()
	cooling := chain.cooldown["builtin_webfetch"]
	chain.mu.Unlock()
	if time.Until(cooling) <= 0 {
		t.Fatal("三次失败后 webfetch 应进熔断窗")
	}
	// 熔断中的提供者被跳过：直接落到 manual（query 非 URL，manual 恒兜底）。
	_, used, err := chain.Fetch(ctx, "粘贴文本兜底")
	if err != nil || used != "manual" {
		t.Fatalf("熔断后应落 manual: used=%s err=%v", used, err)
	}
	chain.ResetCooldowns()
	chain.mu.Lock()
	n := len(chain.cooldown)
	chain.mu.Unlock()
	if n != 0 {
		t.Fatalf("重置后应无熔断窗: %d", n)
	}
}

func TestChainAllFailReportsHonestly(t *testing.T) {
	// 全路失败：webfetch 拒非 URL、manual 拒空文本 → 明确报错（不返回空结果当结论）。
	chain := NewChain(&WebFetchRetriever{}, &ManualRetriever{})
	if _, _, err := chain.Fetch(context.Background(), ""); err == nil {
		t.Fatal("全路失败应报错")
	}
}

func TestRetrieversFailClosedWithoutClient(t *testing.T) {
	// 0.18.2：nil 客户端不得回落 http.DefaultClient——那是无超时、不过 netguard、
	// 无重定向策略的裸出网，正文还会随提议回显。三条网络路径一律 fail-closed。
	ctx := context.Background()
	wf := &WebFetchRetriever{}
	if _, err := wf.Fetch(ctx, "https://127.0.0.1:1/x"); err == nil || !strings.Contains(err.Error(), "出口客户端未注入") {
		t.Fatalf("WebFetch nil 客户端应 fail-closed: %v", err)
	}
	dr := &DomainRetriever{AllowedHosts: []string{"127.0.0.1"}}
	if _, err := dr.Fetch(ctx, "https://127.0.0.1:1/x"); err == nil || !strings.Contains(err.Error(), "出口客户端未注入") {
		t.Fatalf("Domain nil 客户端应 fail-closed: %v", err)
	}
	mr := &MCPRetriever{Endpoint: "http://127.0.0.1:1/mcp"}
	if _, err := mr.Fetch(ctx, "q"); err == nil || !strings.Contains(err.Error(), "出口客户端未注入") {
		t.Fatalf("MCP nil 客户端应 fail-closed: %v", err)
	}
}

func TestFetchRejectsMalformedURLWithoutPanic(t *testing.T) {
	// 0.18.2：旧实现 `req, _ := http.NewRequestWithContext(...)` 吞错后直接
	// req.Header.Set ⇒ 非法 URL 触发 nil 解引用 panic。
	ctx := context.Background()
	const bad = "http://[::1"
	if _, err := (&WebFetchRetriever{Client: http.DefaultClient}).Fetch(ctx, bad); err == nil {
		t.Fatal("WebFetch 非法 URL 应报错")
	}
	if _, err := (&DomainRetriever{Client: http.DefaultClient, AllowedHosts: []string{"127.0.0.1"}}).Fetch(ctx, bad); err == nil {
		t.Fatal("Domain 非法 URL 应报错")
	}
	if _, err := (&MCPRetriever{Endpoint: bad, Client: http.DefaultClient}).Fetch(ctx, "q"); err == nil {
		t.Fatal("MCP 非法端点应报错")
	}
}

func TestFetchReadsFullBodyAcrossChunks(t *testing.T) {
	// 0.18.2：旧实现只 Read 一次 ⇒ TCP 分片时正文被静默截断。分片写入 + Flush
	// 逼出多次读，断言读满。
	const chunks = 6
	part := strings.Repeat("a", 64*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, _ := w.(http.Flusher)
		for i := 0; i < chunks; i++ {
			_, _ = w.Write([]byte(part))
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()
	want := chunks * len(part)
	docs, err := (&WebFetchRetriever{Client: srv.Client()}).Fetch(context.Background(), srv.URL)
	if err != nil || len(docs) != 1 {
		t.Fatalf("WebFetch 应取回正文: %v", err)
	}
	if len(docs[0].RawText) != want {
		t.Fatalf("WebFetch 正文应读满 %d 字节，实际 %d（单次 Read 会截断）", want, len(docs[0].RawText))
	}
	docs2, err := (&DomainRetriever{Client: srv.Client(), AllowedHosts: []string{"127.0.0.1"}}).Fetch(context.Background(), srv.URL)
	if err != nil || len(docs2) != 1 || len(docs2[0].RawText) != want {
		t.Fatalf("Domain 正文应读满 %d 字节: %v", want, err)
	}
}
