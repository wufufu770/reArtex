package agent

// W1B-EGRESS：公共 LLM 出网层 quotaAwareHTTPClient 的 netguard/重定向守卫。
//
// 既有 agent 包内的 httptest 用例直接打 127.0.0.1 且未自设环回逃生口；
// 这里在未显式配置时给测试二进制打开 netguard 既有的环回逃生口，
// 使合法 loopback 靶场/录制代理不因本批守卫回归，生产语义零改动。
// 需要断言环回被拒的用例用 t.Setenv 显式关闭。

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

func w1bDirectClient(t *testing.T) *http.Client {
	t.Helper()
	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	return client
}

func w1bProxyServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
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

func TestW1BQuotaAwareDirectBlocksRestrictedSegments(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	client := w1bDirectClient(t)
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:1/v1/messages",
		"http://[::]/v1/messages",
	} {
		resp, err := client.Get(target)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("直连受限目标 %q 必须被拒，实际 HTTP %d", target, resp.StatusCode)
		}
		if !strings.Contains(err.Error(), "受限") && !strings.Contains(err.Error(), "拒绝") {
			t.Fatalf("受限目标 %q 拒绝原因异常: %v", target, err)
		}
	}
}

func TestW1BQuotaAwareDirectBlocksCrossHostRedirect(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, "redirected")
	}))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/messages", http.StatusFound)
	}))
	defer src.Close()

	resp, err := w1bDirectClient(t).Get(src.URL + "/v1/messages")
	if err == nil {
		resp.Body.Close()
		t.Fatal("跨主机重定向必须被拒")
	}
	if !strings.Contains(err.Error(), "跨主机重定向") {
		t.Fatalf("拒绝原因必须点名跨主机重定向: %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("重定向目标不得被访问，实际 %d 次", targetHits.Load())
	}
}

func TestW1BQuotaAwareProxyPreflightAndRedirect(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")

	// 合法录制/请求方代理路径不得被 netguard.Transport 清掉 Proxy 而回归。
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.WriteString(w, "proxied-ok")
	}))
	defer upstream.Close()
	proxy, hits := w1bProxyServer(t, nil)
	client, err := quotaAwareHTTPClient(proxy.URL, "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	resp, err := client.Get(upstream.URL + "/v1/messages")
	if err != nil {
		t.Fatalf("合法代理路径不应回归: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "proxied-ok" || upstreamHits.Load() != 1 {
		t.Fatalf("合法代理路径异常: status=%d body=%q hits=%d", resp.StatusCode, body, upstreamHits.Load())
	}

	// 代理路径下受限段目标必须在预检阶段被拒，代理零命中。
	resp, err = client.Get("http://169.254.169.254/latest/meta-data/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("代理路径下链路本地目标必须被拒")
	}
	if !strings.Contains(err.Error(), "受限") {
		t.Fatalf("拒绝原因异常: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("受限目标不得抵达代理，代理累计命中应为 1，实际 %d", hits.Load())
	}

	// 代理路径下跨主机跳转被 CheckRedirect 拒绝。
	redirProxy, redirHits := w1bProxyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://other.example.com/v1/messages")
		w.WriteHeader(http.StatusFound)
	})
	client2, err := quotaAwareHTTPClient(redirProxy.URL, "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	resp, err = client2.Get("http://public.example/v1/messages")
	if err == nil {
		resp.Body.Close()
		t.Fatal("代理路径下跨主机重定向必须被拒")
	}
	if !strings.Contains(err.Error(), "跨主机重定向") {
		t.Fatalf("拒绝原因必须点名跨主机重定向: %v", err)
	}
	if redirHits.Load() != 1 {
		t.Fatalf("跨主机重定向不得发起第二跳，代理命中应为 1，实际 %d", redirHits.Load())
	}
}
