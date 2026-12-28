package server

// S3-23D / P2：proxyURLGuardTransport 吞掉 CloseIdleConnections 导致连接与协程泄漏。
// 本文件用真实 net.Conn 计数 + httptrace 复用证据钉住「反复代理请求后必须能关闭
// 空闲连接」，不做源码文本 grep。
import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r23dConnCountingListener struct {
	net.Listener
	accepted atomic.Int64
	closed   atomic.Int64
}

func (l *r23dConnCountingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	return &r23dCountedConn{Conn: c, owner: l}, nil
}

type r23dCountedConn struct {
	net.Conn
	owner *r23dConnCountingListener
	once  sync.Once
}

func (c *r23dCountedConn) Close() error {
	c.once.Do(func() { c.owner.closed.Add(1) })
	return c.Conn.Close()
}

// r23dStartProxyServer 起一个 HTTP 正向代理（绝对路径请求同样返回 200），
// 用 net.Listener 包装计数真实接入/关闭的 TCP 连接；服务端不设 IdleTimeout，
// 因此空闲连接是否关闭只取决于客户端是否真的调用了底层 Transport。
func r23dStartProxyServer(t *testing.T) (*r23dConnCountingListener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	tracked := &r23dConnCountingListener{Listener: ln}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "r23d-proxy-ok")
	})}
	go func() { _ = srv.Serve(tracked) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return tracked, "http://" + ln.Addr().String()
}

// r23dProxyRepeatedRequests 经代理反复请求同一目标，并用 httptrace 证明连接被
// keep-alive 复用（即确实存在需要释放的空闲连接）。
func r23dProxyRepeatedRequests(t *testing.T, client *http.Client, n int) {
	t.Helper()
	const target = "http://r23d-proxy-target.example.com/probe"
	reused := 0
	conns := make(map[net.Conn]int)
	for i := 0; i < n; i++ {
		trace := &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				if info.Reused {
					reused++
				}
				conns[info.Conn]++
			},
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			http.MethodGet, target, nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxy request %d failed: %v", i+1, err)
		}
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			t.Fatalf("read proxy response %d: %v", i+1, rerr)
		}
		if resp.StatusCode != http.StatusOK || string(body) != "r23d-proxy-ok" {
			t.Fatalf("proxy response %d: status=%d body=%q", i+1, resp.StatusCode, string(body))
		}
	}
	if reused < n-1 || len(conns) != 1 {
		t.Fatalf("前置条件不成立：代理连接未被 keep-alive 复用（reused=%d/%d, distinct conns=%d）",
			reused, n, len(conns))
	}
}

func r23dWaitClosed(t *testing.T, tracked *r23dConnCountingListener, before int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for tracked.closed.Load() <= before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := tracked.closed.Load(); got <= before {
		t.Fatalf("CloseIdleConnections 未关闭任何真实空闲连接：accepted=%d closed=%d（调用前 %d）",
			tracked.accepted.Load(), got, before)
	}
}

// TestR23DProxyURLGuardTransportClosesIdleConnections 钉住 customtool 代理路径：
// 包装器必须转发 CloseIdleConnections，且底层 Transport 必须有 IdleConnTimeout。
func TestR23DProxyURLGuardTransportClosesIdleConnections(t *testing.T) {
	tracked, proxyURL := r23dStartProxyServer(t)
	tr := (&Server{}).httpProxyTransport(httpExec{Proxy: proxyURL})
	if tr == nil {
		t.Fatalf("代理 transport 不应为 nil: %s", proxyURL)
	}
	if tr.IdleConnTimeout <= 0 {
		t.Fatalf("customtool 代理 transport 必须设置 IdleConnTimeout，实际 %v", tr.IdleConnTimeout)
	}
	client := &http.Client{Transport: proxyURLGuardTransport{base: tr}}
	r23dProxyRepeatedRequests(t, client, 5)
	before := tracked.closed.Load()
	if tracked.accepted.Load() <= 0 || tracked.closed.Load() != before {
		t.Fatalf("前置条件不成立：代理侧无存活空闲连接（accepted=%d closed=%d）",
			tracked.accepted.Load(), tracked.closed.Load())
	}
	client.CloseIdleConnections()
	r23dWaitClosed(t, tracked, before)
}

// TestR23DReconProxyClientClosesIdleConnections 钉住 recon_intel 代理路径：
// reconHTTPClient 的包装器同样必须转发 CloseIdleConnections 并设 IdleConnTimeout。
func TestR23DReconProxyClientClosesIdleConnections(t *testing.T) {
	tracked, proxyURL := r23dStartProxyServer(t)
	client := (&Server{m: &Manager{globalProxy: proxyURL}}).reconHTTPClient()
	tr := w4eBaseTransport(client.Transport)
	if tr == nil {
		t.Fatalf("recon 代理路径必须返回可检验的 *http.Transport，实际 %T", client.Transport)
	}
	if tr.IdleConnTimeout <= 0 {
		t.Fatalf("recon 代理 transport 必须设置 IdleConnTimeout，实际 %v", tr.IdleConnTimeout)
	}
	r23dProxyRepeatedRequests(t, client, 5)
	before := tracked.closed.Load()
	client.CloseIdleConnections()
	r23dWaitClosed(t, tracked, before)
}

// TestR23DReconDoReleasesIdleProxyConnections 钉住 reconDo 的 defer
// c.CloseIdleConnections()：每次测绘请求结束后真实代理连接必须被释放，
// 而不是留在 Transport 空闲池里等永不触发的超时（IdleConnTimeout=0）。
func TestR23DReconDoReleasesIdleProxyConnections(t *testing.T) {
	tracked, proxyURL := r23dStartProxyServer(t)
	client := (&Server{m: &Manager{globalProxy: proxyURL}}).reconHTTPClient()
	const endpoint = "http://r23d-proxy-target.example.com/probe"
	for i := 0; i < 4; i++ {
		if _, err := reconGet(context.Background(), client, endpoint, nil); err != nil {
			t.Fatalf("reconGet %d failed: %v", i+1, err)
		}
	}
	if tracked.accepted.Load() == 0 {
		t.Fatal("前置条件不成立：代理侧未收到任何连接")
	}
	deadline := time.Now().Add(2 * time.Second)
	for tracked.closed.Load() < tracked.accepted.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := tracked.closed.Load(); got < tracked.accepted.Load() {
		t.Fatalf("reconDo 结束后仍有未释放的代理连接：accepted=%d closed=%d",
			tracked.accepted.Load(), got)
	}
}
