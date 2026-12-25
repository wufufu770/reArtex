package mcphttp

// MCP-CLOSE-BOUND-1：Close() 不得依赖 120s Client.Timeout 才能从黑洞 MCP
// 服务脱身。用显式有界 ctx 发送 DELETE，到期取消请求与底层连接 goroutine，
// 失败只记日志、不影响关闭返回值与装配释放。

import (
	"net/http"
	"testing"
	"time"
)

func TestClientCloseBoundedOnBlackHoleServer(t *testing.T) {
	t.Setenv("ARTEX_MCP_EGRESS_ALLOW_LOOPBACK", "1")
	old := closeTimeout
	closeTimeout = 250 * time.Millisecond
	t.Cleanup(func() { closeTimeout = old })

	arrived := make(chan string, 1)
	canceled := make(chan struct{}, 1)
	// 接受 DELETE 后永不回包——旧实现会卡到 120s Client.Timeout。
	srv := mcpTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		arrived <- r.Header.Get("Mcp-Session-Id")
		select {
		case <-r.Context().Done():
			canceled <- struct{}{}
		case <-time.After(10 * time.Second):
		}
	})

	c := &Client{
		server:    "blackhole",
		url:       srv.URL,
		http:      newHTTPClient(120*time.Second, false),
		sessionID: "sess-blackhole",
		protocol:  protocolVersion,
	}
	// 起一个真实连接并置于空闲池，确认 Close 会回收该连接 goroutine。
	resp, err := c.http.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}

	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close 不应因服务端黑洞报错: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Close 未被有界 ctx 约束，耗时 %v（预算 %v）", elapsed, closeTimeout)
	}
	select {
	case sid := <-arrived:
		if sid != "sess-blackhole" {
			t.Fatalf("DELETE 未带会话头: %q", sid)
		}
	case <-time.After(time.Second):
		t.Fatal("黑洞服务端未收到 DELETE")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("超时后服务端请求上下文未被取消（连接 goroutine 未释放）")
	}
}

func TestClientCloseBoundedOnStalledResponseBody(t *testing.T) {
	t.Setenv("ARTEX_MCP_EGRESS_ALLOW_LOOPBACK", "1")
	old := closeTimeout
	closeTimeout = 250 * time.Millisecond
	t.Cleanup(func() { closeTimeout = old })

	// 回完 200 头但响应体永不结束：Close 必须在预算内放弃 Body 读取。
	srv := mcpTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	c := &Client{
		server:    "stalled-body",
		url:       srv.URL,
		http:      newHTTPClient(120*time.Second, false),
		sessionID: "sess-stalled",
		protocol:  protocolVersion,
	}
	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close 不应因响应体挂住报错: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Body 挂住时 Close 耗时无界: %v", elapsed)
	}
}

func TestClientCloseSuccessAndNoSession(t *testing.T) {
	t.Setenv("ARTEX_MCP_EGRESS_ALLOW_LOOPBACK", "1")
	gotSid := make(chan string, 1)
	srv := mcpTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			gotSid <- r.Header.Get("Mcp-Session-Id")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	c := &Client{
		server:    "ok",
		url:       srv.URL,
		http:      newHTTPClient(120*time.Second, false),
		sessionID: "sess-ok",
		protocol:  protocolVersion,
	}
	if err := c.Close(); err != nil {
		t.Fatalf("正常 Close 报错: %v", err)
	}
	select {
	case sid := <-gotSid:
		if sid != "sess-ok" {
			t.Fatalf("会话头=%q, 期望 sess-ok", sid)
		}
	case <-time.After(time.Second):
		t.Fatal("未发出 DELETE")
	}
	// 无会话时空转关闭也不得报错。
	empty := &Client{server: "empty", url: srv.URL, http: newHTTPClient(0, false)}
	if err := empty.Close(); err != nil {
		t.Fatalf("无会话 Close 报错: %v", err)
	}
}
