package peaksearch

// W4c（替换后审查报告 §3.1 发现 2 + V3 复核）：先钉断言再改实现。
// DomainRetriever 在跟随重定向后必须对最终 URL 复验 inScope，
// 不得把范围外主机的响应当授权来源回显。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/netguard"
)

func TestW4cDomainRetrieverRechecksFinalURLScope(t *testing.T) {
	var hitEvil bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			// 跳到 loopback 另一个主机名（localhost），不在 AllowedHosts 精确表中。
			host := r.Host
			_, port, _ := strings.Cut(host, ":")
			http.Redirect(w, r, "http://localhost:"+port+"/evil", http.StatusFound)
		case "/evil":
			hitEvil = true
			_, _ = w.Write([]byte("out-of-scope-secret"))
		case "/ok":
			_, _ = w.Write([]byte("in-scope-ok"))
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	host := u.Hostname()
	cl := &http.Client{} // 允许跟随重定向，专门验证 DomainRetriever 的最终 URL 复验
	d := &DomainRetriever{Client: cl, AllowedHosts: []string{host}}
	docs, err := d.Fetch(context.Background(), srv.URL+"/start")
	if err == nil || !strings.Contains(err.Error(), "不在授权目标域范围") {
		t.Fatalf("跨范围重定向必须被拒（最终 URL 复验），got docs=%+v err=%v", docs, err)
	}
	if len(docs) != 0 {
		t.Fatalf("范围外重定向终点不得作为授权来源返回: %+v", docs)
	}

	// 生产口径 CheckRedirect 在跳转前即阻断跨主机，不触达范围外终点。
	hitEvil = false
	d.Client = &http.Client{CheckRedirect: netguard.AgentEgress.CheckRedirect}
	if _, err := d.Fetch(context.Background(), srv.URL+"/start"); err == nil || hitEvil {
		t.Fatalf("netguard.CheckRedirect 应阻断跨主机跳转: err=%v hitEvil=%v", err, hitEvil)
	}

	// 同主机重定向仍正常。
	docs, err = d.Fetch(context.Background(), srv.URL+"/ok")
	if err != nil || len(docs) != 1 || docs[0].RawText != "in-scope-ok" {
		t.Fatalf("同主机范围内容不得回归: docs=%+v err=%v", docs, err)
	}
}
