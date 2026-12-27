package tool

// W1B-WEBFETCH：newFetchSetup 出网守卫（替换后审查报告 §3.4 P2-4、
// V1 P1-EXTRA）。norma 是独立 Go 模块，不能 import artex/netguard，
// 故本文件在 webfetch.go 内落地与 netguard.AgentEgress 同口径的守卫。
//
// 既有 norma/tool 单测用 httptest 环回靶场但未自设逃生口；这里在未显式
// 配置时打开 netguard 既有的 ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK 逃生口，
// 使合法 benign 单测不回归，生产语义零改动。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func init() {
	if strings.TrimSpace(os.Getenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK")) == "" {
		_ = os.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	}
}

func w1bWebFetchProxy(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if handler != nil {
			handler(w, r)
			return
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, r.RequestURI, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		outReq.Header = r.Header.Clone()
		outReq.Header.Del("Proxy-Authorization")
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, err.Error())
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestW1BWebFetchRestrictedTargetsDeniedOnBothPaths(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	proxy, proxyHits := w1bWebFetchProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<html><body>should-not-appear</body></html>")
	})

	for _, cfg := range []WebFetchConfig{{}, {Proxy: proxy.URL}} {
		for _, target := range []string{
			"http://169.254.169.254/latest/meta-data/",
			"http://localhost:1/page",
			"http://[::]/page",
		} {
			res, out := fetchCall(t, cfg, target)
			if !res.IsError || wfMetaOf(t, out)["class"] != wfEgressDeny {
				t.Fatalf("cfg.Proxy=%q 受限目标 %q 必须报 %s: %s", cfg.Proxy, target, wfEgressDeny, out)
			}
		}
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("受限目标不得抵达代理，实际 %d 次", proxyHits.Load())
	}
}

func TestW1BWebFetchCrossHostRedirectDeniedOnBothPaths(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, "<html><body>redirected</body></html>")
	}))
	defer target.Close()

	// 直连路径：同环回放行下，跨不同端口/主机跳转仍必须被拒。
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/landing", http.StatusFound)
	}))
	defer src.Close()
	res, out := fetchCall(t, WebFetchConfig{}, src.URL+"/page")
	if !res.IsError || !strings.Contains(out, "跨主机重定向") || wfMetaOf(t, out)["class"] != wfEgressDeny {
		t.Fatalf("直连跨主机重定向必须被拒: %s", out)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("直连重定向目标不得被访问，实际 %d 次", targetHits.Load())
	}

	// 代理路径：代理回 302 指向另一个主机。
	redirProxy, proxyHits := w1bWebFetchProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL+"/landing")
		w.WriteHeader(http.StatusFound)
	})
	res, out = fetchCall(t, WebFetchConfig{Proxy: redirProxy.URL}, "http://public.example/page")
	if !res.IsError || !strings.Contains(out, "跨主机重定向") || wfMetaOf(t, out)["class"] != wfEgressDeny {
		t.Fatalf("代理跨主机重定向必须被拒: %s", out)
	}
	if proxyHits.Load() != 1 || targetHits.Load() != 0 {
		t.Fatalf("跨主机重定向不得发起第二跳: proxy=%d target=%d", proxyHits.Load(), targetHits.Load())
	}
}

func TestW1BWebFetchPreservesProxyFailClosedAndRedaction(t *testing.T) {
	t.Setenv("NORMA_WEBFETCH_DIRECT_FALLBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, "<html><body>direct-hit</body></html>")
	}))
	defer target.Close()

	// 坏代理：WF_PROXY + 拒绝直连，且不回显代理 userinfo。
	const proxyPass = "PROXYSECRET"
	res, out := fetchCall(t, WebFetchConfig{Proxy: "http://pu:" + proxyPass + "@[::1"},
		target.URL+"/page?api_key=KEYSECRET")
	if !res.IsError || !strings.Contains(out, "["+wfProxy+"]") || !strings.Contains(out, "拒绝直连") {
		t.Fatalf("WF_PROXY/拒绝直连语义不得削弱: %s", out)
	}
	for _, secret := range []string{proxyPass, "KEYSECRET", "api_key="} {
		if strings.Contains(out, secret) {
			t.Fatalf("输出泄露凭据 %q: %s", secret, out)
		}
	}

	// 代理传输故障（可触发直连兜底的错误）在默认 opt-in 关闭时绝不直连。
	brokenProxy, _ := w1bWebFetchProxy(t, func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
		_ = r
	})
	res, out = fetchCall(t, WebFetchConfig{Proxy: brokenProxy.URL}, target.URL+"/page?api_key=KEYSECRET")
	if !res.IsError || strings.Contains(out, "KEYSECRET") || strings.Contains(out, "api_key=") {
		t.Fatalf("代理故障必须报错且脱敏: %s", out)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("opt-in 直连默认关闭，目标不得被直连（实际 %d 次）", targetHits.Load())
	}
}
