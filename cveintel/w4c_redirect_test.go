package cveintel

// W4c（替换后审查报告 §3.1 发现 3 + V3 复核）：先钉断言再改实现。
// 只读客户端不得自动跟随重定向（尤其跨主机/协议降级），且零凭据头语义不变。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Autumn-27/artex/netguard"
)

func TestW4cCveIntelNoRedirect(t *testing.T) {
	var hitTarget bool
	var gotAuth, gotKey string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitTarget = true
		gotAuth, gotKey = r.Header.Get("Authorization"), r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"content":[{"type":"text","text":"{\"sources\":{},\"total_records\":0}"}]}}`))
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer origin.Close()

	for name, cl := range map[string]*Client{
		"New":         mustW4cClient(t, origin.URL),
		"WithTimeout": mustW4cClient(t, origin.URL).WithTimeout(time.Second),
	} {
		hitTarget = false
		gotAuth, gotKey = "", ""
		if cl.hc.CheckRedirect == nil {
			t.Fatalf("%s: http.Client 必须显式设置 CheckRedirect（或 ErrUseLastResponse）", name)
		}
		// 跨主机跳转必须被 CheckRedirect 拒绝。
		to, _ := http.NewRequest(http.MethodPost, target.URL+"/mcp", nil)
		via, _ := http.NewRequest(http.MethodPost, origin.URL+"/mcp", nil)
		if err := cl.hc.CheckRedirect(to, []*http.Request{via}); err == nil {
			t.Fatalf("%s: 跨主机重定向必须拒绝", name)
		}
		_, err := cl.SyncStatus(context.Background())
		if err == nil {
			t.Fatalf("%s: 302 重定向不得被跟随并解析为目标响应", name)
		}
		if hitTarget {
			t.Fatalf("%s: 重定向目标被访问（SSRF）", name)
		}
		if gotAuth != "" || gotKey != "" {
			t.Fatalf("%s: 零凭据头语义被破坏 auth=%q key=%q", name, gotAuth, gotKey)
		}
	}

	// netguard.CheckRedirect 语义锚点：同主机放行、跨主机拒绝。
	a, _ := http.NewRequest(http.MethodGet, "http://good.example/x", nil)
	b, _ := http.NewRequest(http.MethodGet, "http://evil.example/x", nil)
	if err := netguard.AgentEgress.CheckRedirect(b, []*http.Request{a}); err == nil {
		t.Fatal("netguard.AgentEgress.CheckRedirect 跨主机应拒绝")
	}
	if err := netguard.AgentEgress.CheckRedirect(a, []*http.Request{a}); err != nil {
		t.Fatalf("netguard.AgentEgress.CheckRedirect 同主机应放行: %v", err)
	}
}

func mustW4cClient(t *testing.T, base string) *Client {
	t.Helper()
	cl, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}
