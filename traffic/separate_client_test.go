package traffic

// SEC-MITM-HOST-ISOLATION-1：明文 HTTP keep-alive 跨主机不得复用上游连接。

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

func TestOtherUpstreamPlainHTTPHostChange(t *testing.T) {
	s := &sink{}
	for _, c := range []struct {
		name, method, rawURL, upstream string
		tls                            bool
		want                           bool
	}{
		{"other host", http.MethodGet, "http://b.example/x", "a.example:80", false, true},
		{"other port", http.MethodGet, "http://a.example:8080/x", "a.example:80", false, true},
		{"same host default port", http.MethodGet, "http://a.example/x", "a.example:80", false, false},
		{"same host mixed case", http.MethodPost, "http://A.Example/x", "a.example:80", false, false},
		{"first request", http.MethodGet, "http://b.example/x", "", false, false},
		{"inside TLS tunnel", http.MethodGet, "https://b.example/x", "a.example:443", true, false},
		{"CONNECT", http.MethodConnect, "//b.example:443", "a.example:80", false, false},
	} {
		u, err := url.Parse(c.rawURL)
		if err != nil {
			t.Fatal(err)
		}
		cc := &mproxy.ConnContext{ClientConn: &mproxy.ClientConn{Tls: c.tls}}
		if c.upstream != "" {
			cc.ServerConn = &mproxy.ServerConn{Address: c.upstream}
		}
		f := &mproxy.Flow{Request: &mproxy.Request{Method: c.method, URL: u, Header: http.Header{}}, ConnContext: cc}
		s.Requestheaders(f)
		if f.UseSeparateClient != c.want {
			t.Errorf("%s: UseSeparateClient=%v want %v", c.name, f.UseSeparateClient, c.want)
		}
	}
}

func TestPlainHTTPKeepAliveDoesNotCrossHosts(t *testing.T) {
	// 本用例用环回 httptest 双端点验证 keep-alive 不跨主机，需显式放开环回出网守卫。
	t.Setenv("ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK", "1")
	type seen struct{ path, cookie, auth string }
	var mu sync.Mutex
	got := map[string][]seen{}
	server := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got[name] = append(got[name], seen{r.URL.Path, r.Header.Get("Cookie"), r.Header.Get("Authorization")})
			mu.Unlock()
			_, _ = io.WriteString(w, name)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	a, b := server("a"), server("b")

	// 先占后放的端口选择有极小概率被别的测试抢走；带有限重试，避免 flaky。
	var tr *Traffic
	var addr string
	for attempt := 0; attempt < 3; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = ln.Addr().String()
		_ = ln.Close()
		cand, err := Open(t.TempDir(), addr)
		if err != nil {
			t.Fatal(err)
		}
		cand.SetPlatformChannels(mustParseChannels(t, `[{"name":"test","hosts":["127.0.0.1"]}]`))
		go func() { _ = cand.Start() }()
		ready := false
		for i := 0; i < 40; i++ {
			conn, derr := net.DialTimeout("tcp", addr, 50*time.Millisecond)
			if derr == nil {
				_ = conn.Close()
				ready = true
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if ready {
			tr = cand
			break
		}
		_ = cand.Close()
	}
	if tr == nil {
		t.Fatal("代理在 3 次尝试内未就绪")
	}
	t.Cleanup(func() { _ = tr.Close() })
	proxyURL := &url.URL{Scheme: "http", Host: addr}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	t.Cleanup(client.CloseIdleConnections)
	body := func(req *http.Request) string {
		t.Helper()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}
	first, _ := http.NewRequest(http.MethodGet, a.URL+"/first", nil)
	first.Header.Set(platformChannelHeader, "test")
	if out := body(first); out != "a" {
		t.Fatalf("first request answered %q want a", out)
	}
	second, _ := http.NewRequest(http.MethodGet, b.URL+"/second", nil)
	second.Header.Set(platformChannelHeader, "test")
	second.Header.Set("Cookie", "session=b-secret")
	second.Header.Set("Authorization", "Bearer b-token")
	out := body(second)

	mu.Lock()
	defer mu.Unlock()
	for _, r := range got["a"] {
		if r.path == "/second" || strings.Contains(r.cookie, "b-secret") || strings.Contains(r.auth, "b-token") {
			t.Fatalf("host a received request meant for host b: %+v", r)
		}
	}
	if out != "b" || len(got["b"]) != 1 || got["b"][0].cookie != "session=b-secret" || got["b"][0].auth != "Bearer b-token" {
		t.Fatalf("second request answered %q; host b received %+v", out, got["b"])
	}
}
