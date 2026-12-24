package tool

// WEBFETCH-HEALTH-1：WebFetch 错误分类、同代理有界重试、配置错误不静默、
// 读错误不吞、meta 行可解析的回归测试。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// wfMetaOf parses the [WF_META] trailer out of a WebFetch result.
func wfMetaOf(t *testing.T, out string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "[WF_META] ")
		if !ok {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(rest), &m); err != nil {
			t.Fatalf("meta 行不是合法 JSON: %q (%v)", rest, err)
		}
		return m
	}
	t.Fatalf("结果里没有 [WF_META] 行:\n%s", out)
	return nil
}

func fetchCall(t *testing.T, cfg WebFetchConfig, target string) (Result, string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"url": target})
	res, err := NewWebFetch(cfg).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("webfetch 返回 Go 错误（应为工具错误结果）: %v", err)
	}
	return res, res.Flatten()
}

// TestWebFetchHTTPStatusIsError pins that a 4xx/5xx response is a tool error
// carrying the status code and a bounded body, not "content".
func TestWebFetchHTTPStatusIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom-detail"))
	}))
	defer srv.Close()

	res, out := fetchCall(t, WebFetchConfig{}, srv.URL)
	if !res.IsError {
		t.Fatalf("HTTP 500 必须是工具错误，实际输出: %q", out)
	}
	if !strings.Contains(out, "HTTP 500") || !strings.Contains(out, "boom-detail") {
		t.Fatalf("错误必须带状态码与正文: %q", out)
	}
	m := wfMetaOf(t, out)
	if m["class"] != wfHTTPStatus {
		t.Fatalf("class=%v，期望 %s", m["class"], wfHTTPStatus)
	}
	if got, _ := m["status"].(float64); int(got) != http.StatusInternalServerError {
		t.Fatalf("meta.status=%v，期望 500", m["status"])
	}
}

// TestWebFetchEgressDenyIsVisible pins that an egress-scope denial from the
// recording proxy is reported as WF_EGRESS_DENY (both the header marker and
// the body marker are recognized), not as a generic HTTP error.
func TestWebFetchEgressDenyIsVisible(t *testing.T) {
	cases := []struct {
		name   string
		header bool
		body   string
	}{
		{name: "header", header: true, body: "blocked"},
		{name: "body-only", body: "出网被任务范围拦截：目标不在范围"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header {
					w.Header().Set("X-Artex-Egress-Reason", "scope_deny")
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			res, out := fetchCall(t, WebFetchConfig{}, srv.URL)
			if !res.IsError {
				t.Fatalf("出网拒绝必须是工具错误: %q", out)
			}
			m := wfMetaOf(t, out)
			if m["class"] != wfEgressDeny {
				t.Fatalf("class=%v，期望 %s（输出 %q）", m["class"], wfEgressDeny, out)
			}
		})
	}
}

// TestWebFetchTimeoutClassified pins that a caller deadline is WF_TIMEOUT.
func TestWebFetchTimeoutClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	raw, _ := json.Marshal(map[string]any{"url": srv.URL})
	res, err := NewWebFetch(WebFetchConfig{}).Call(ctx, raw, &ToolContext{})
	if err != nil {
		t.Fatalf("webfetch 返回 Go 错误: %v", err)
	}
	out := res.Flatten()
	if !res.IsError {
		t.Fatalf("超时必须报错: %q", out)
	}
	if m := wfMetaOf(t, out); m["class"] != wfTimeout {
		t.Fatalf("class=%v，期望 %s", m["class"], wfTimeout)
	}
}

// TestWebFetchRetriesTransientOnSameProxy pins the bounded retry: a 502 from
// the proxy is retried ONCE, through the SAME proxy. The target server must
// never be contacted directly (that would be ungoverned egress).
func TestWebFetchRetriesTransientOnSameProxy(t *testing.T) {
	t.Setenv("NORMA_WEBFETCH_DIRECT_FALLBACK", "")

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("direct-hit"))
	}))
	defer target.Close()

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if proxyHits.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("proxy hiccup"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("retried-through-proxy"))
	}))
	defer proxySrv.Close()

	res, out := fetchCall(t, WebFetchConfig{Proxy: proxySrv.URL}, target.URL)
	if res.IsError {
		t.Fatalf("第二次尝试成功，结果不该是错误: %q", out)
	}
	if !strings.Contains(out, "retried-through-proxy") {
		t.Fatalf("应从代理拿到第二次的响应: %q", out)
	}
	if got := proxyHits.Load(); got != 2 {
		t.Fatalf("代理应收到 2 次请求（1 次失败 + 1 次重试），实际 %d", got)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("重试必须留在同一代理上，不能直连目标（目标收到 %d 次）", got)
	}
	m := wfMetaOf(t, out)
	if m["class"] != wfOK {
		t.Fatalf("class=%v，期望 ok", m["class"])
	}
	if got, _ := m["attempts"].(float64); int(got) != 2 {
		t.Fatalf("meta.attempts=%v，期望 2", m["attempts"])
	}
}

// TestWebFetchEgressDenyNotRetried pins that a scope denial is final: the
// proxy is asked exactly once.
func TestWebFetchEgressDenyNotRetried(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("X-Artex-Egress-Reason", "scope_deny")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("出网被任务范围拦截"))
	}))
	defer proxySrv.Close()

	res, out := fetchCall(t, WebFetchConfig{Proxy: proxySrv.URL}, "http://denied.example.invalid/x")
	if !res.IsError {
		t.Fatalf("范围拒绝必须是错误: %q", out)
	}
	if got := proxyHits.Load(); got != 1 {
		t.Fatalf("范围拒绝不该重试，代理实际收到 %d 次", got)
	}
	if m := wfMetaOf(t, out); m["class"] != wfEgressDeny {
		t.Fatalf("class=%v，期望 %s", m["class"], wfEgressDeny)
	}
}

// TestWebFetchProxyConfigErrorNeverGoesDirect pins that an unparsable proxy
// URL is reported on every call and NEVER degrades into a direct connection.
func TestWebFetchProxyConfigErrorNeverGoesDirect(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("must-not-be-reached"))
	}))
	defer target.Close()

	res, out := fetchCall(t, WebFetchConfig{Proxy: "http://[::1"}, target.URL)
	if !res.IsError {
		t.Fatalf("代理配置错误必须报错，实际: %q", out)
	}
	if !strings.Contains(out, "["+wfProxy+"]") || !strings.Contains(out, "拒绝直连") {
		t.Fatalf("错误必须点名代理配置且明确拒绝直连: %q", out)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("代理配置错误绝不能直连（目标收到 %d 次）", got)
	}
	if m := wfMetaOf(t, out); m["class"] != wfProxy {
		t.Fatalf("class=%v，期望 %s", m["class"], wfProxy)
	}
}

// TestWebFetchCACertConfigErrorExplicitForHTTPS pins that a broken CA file is
// loud for HTTPS but does not block plain HTTP.
func TestWebFetchCACertConfigErrorExplicitForHTTPS(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<h1>secure</h1>"))
	}))
	defer tlsSrv.Close()
	missing := filepath.Join(t.TempDir(), "missing-ca.pem")

	res, out := fetchCall(t, WebFetchConfig{CACert: missing}, tlsSrv.URL)
	if !res.IsError {
		t.Fatalf("CA 配置失败时 HTTPS 必须报错: %q", out)
	}
	if !strings.Contains(out, "["+wfTLS+"]") {
		t.Fatalf("错误必须点名 TLS/CA 配置: %q", out)
	}

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<h1>plain</h1>"))
	}))
	defer plain.Close()
	if res, out := fetchCall(t, WebFetchConfig{CACert: missing}, plain.URL); res.IsError {
		t.Fatalf("纯 HTTP 不该被 CA 配置拖垮: %q", out)
	}
}

// TestWebFetchReadErrorNotSwallowed pins that a body read failure (server
// declares more bytes than it sends) is WF_READ with the bytes already read,
// instead of silently returning a short body as success.
func TestWebFetchReadErrorNotSwallowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1024")
		_, _ = w.Write([]byte("short"))
	}))
	defer srv.Close()

	res, out := fetchCall(t, WebFetchConfig{}, srv.URL)
	if !res.IsError {
		t.Fatalf("读正文失败必须报错，实际: %q", out)
	}
	if !strings.Contains(out, "["+wfRead+"]") || !strings.Contains(out, "已读") {
		t.Fatalf("错误必须点名 WF_READ 且带已读字节: %q", out)
	}
	m := wfMetaOf(t, out)
	if got, _ := m["bytes"].(float64); int(got) <= 0 {
		t.Fatalf("meta.bytes 应记录已读字节，实际 %v", m["bytes"])
	}
}

// TestWebFetchSuccessCarriesMeta pins that a successful fetch ends with a
// parseable [WF_META] line (class ok, real status/attempts/bytes).
func TestWebFetchSuccessCarriesMeta(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<html><body><h1>Title</h1><p>Hello</p></body></html>"))
	}))
	defer srv.Close()

	res, out := fetchCall(t, WebFetchConfig{}, srv.URL)
	if res.IsError {
		t.Fatalf("正常页面不该是错误: %q", out)
	}
	m := wfMetaOf(t, out)
	if m["class"] != wfOK {
		t.Fatalf("class=%v，期望 ok", m["class"])
	}
	if got, _ := m["status"].(float64); int(got) != http.StatusOK {
		t.Fatalf("status=%v，期望 200", m["status"])
	}
	if got, _ := m["attempts"].(float64); int(got) != 1 {
		t.Fatalf("attempts=%v，期望 1", m["attempts"])
	}
	if got, _ := m["bytes"].(float64); int(got) <= 0 {
		t.Fatalf("bytes=%v，期望 >0", m["bytes"])
	}
	if tr, ok := m["truncated"].(bool); !ok || tr {
		t.Fatalf("truncated=%v，期望 false", m["truncated"])
	}
}

// TestWebFetchURLSchemeClassified pins the pre-network validation classes.
func TestWebFetchURLSchemeClassified(t *testing.T) {
	res, out := fetchCall(t, WebFetchConfig{}, "ftp://example.com/x")
	if !res.IsError {
		t.Fatalf("非 http(s) URL 必须报错: %q", out)
	}
	if m := wfMetaOf(t, out); m["class"] != wfURLScheme {
		t.Fatalf("class=%v，期望 %s", m["class"], wfURLScheme)
	}
}
