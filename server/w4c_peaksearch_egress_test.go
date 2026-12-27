package server

// W4c（替换后审查报告 §3.1 发现 2 + V3 复核）：先钉断言再改实现。
// peaksearch 三路检索出口须注入受限平台通道身份（同一 X-Artex-Channel 口径，
// 由 ARTEX_PLATFORM_CHANNELS 最小主机表裁决）+ CheckRedirect，
// X-Peak-Search-UI: 1 与人工批准门槛零放宽。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/peaksearch"
)

func TestW4cPeakProxyClientChannelAndRedirect(t *testing.T) {
	var innerChannel, connectChannel string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connectChannel = r.Header.Get("X-Artex-Channel")
			w.Header().Set("X-Artex-Egress-Decision", "deny")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		innerChannel = r.Header.Get("X-Artex-Channel")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"url":"http://10.99.0.7/a","snippet":"ok"}]}`))
	}))
	defer proxy.Close()

	s := &Server{m: &Manager{globalProxy: proxy.URL}}
	cl := s.peakProxyClient()

	if cl.CheckRedirect == nil {
		t.Fatal("peakProxyClient 缺 CheckRedirect（netguard.AgentEgress.CheckRedirect）")
	}
	to, _ := http.NewRequest(http.MethodGet, "http://other.example/x", nil)
	via, _ := http.NewRequest(http.MethodGet, "http://10.99.0.7/x", nil)
	if err := cl.CheckRedirect(to, []*http.Request{via}); err == nil {
		t.Fatal("peakProxyClient 必须拒绝跨主机重定向")
	}

	// 明文代理请求：须带通道声明且检索链可正常取回正文（非 403 fail-closed）。
	wf := &peaksearch.WebFetchRetriever{Client: cl}
	docs, err := wf.Fetch(t.Context(), "http://10.99.0.7/probe")
	if err != nil || len(docs) != 1 {
		t.Fatalf("受限平台通道身份下 WebFetch 应可用: docs=%+v err=%v", docs, err)
	}
	if innerChannel != "enrich" {
		t.Fatalf("peakProxyClient 明文请求缺 X-Artex-Channel: enrich，实际 %q", innerChannel)
	}

	// HTTPS CONNECT 同样要声明通道身份。
	req2, _ := http.NewRequest(http.MethodGet, "https://10.99.0.7/probe", nil)
	_, _ = cl.Do(req2)
	if connectChannel != "enrich" {
		t.Fatalf("peakProxyClient CONNECT 缺 X-Artex-Channel: enrich，实际 %q", connectChannel)
	}

	// 人工 UI 头门槛零放宽。
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/peak-search/search", strings.NewReader(`{}`))
	if requirePeakUI(rec, r) {
		t.Fatal("缺少 X-Peak-Search-UI: 1 必须被拒")
	}
	if rec.Code != 403 {
		t.Fatalf("缺 UI 头应 403，实际 %d", rec.Code)
	}
	r.Header.Set(peakSearchUIHeader, "1")
	if !requirePeakUI(httptest.NewRecorder(), r) {
		t.Fatal("显式 UI 头应放行守卫")
	}
}
