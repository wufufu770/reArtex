package enrich

// W4c（替换后审查报告 §3.1 发现 1 + V3 复核）：先钉断言再改实现。
//  1. 资产探测客户端须以平台通道身份（X-Artex-Channel: enrich）过录制代理，
//     明文请求与 HTTPS CONNECT 均须带该声明头；
//  2. 出网闸 403（X-Artex-Egress-Decision: deny）不得当目标站响应写回资产。

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

func TestW4cEnrichPlatformChannelHeader(t *testing.T) {
	var innerChannel, connectChannel string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connectChannel = r.Header.Get("X-Artex-Channel")
			w.Header().Set("X-Artex-Egress-Decision", "deny")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		innerChannel = r.Header.Get("X-Artex-Channel")
		w.Header().Set("X-Artex-Egress-Decision", "deny")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()

	cl := buildClient(proxy.URL, 3*time.Second)
	if cl == nil {
		t.Fatal("合法代理下 buildClient 不得返回 nil")
	}
	req, err := http.NewRequest(http.MethodGet, "http://10.99.0.7/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cl.Do(req)
	if innerChannel != "enrich" {
		t.Fatalf("明文代理请求缺 X-Artex-Channel: enrich，实际 %q（A-01 平台通道声明）", innerChannel)
	}
	req2, err := http.NewRequest(http.MethodGet, "https://10.99.0.7/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cl.Do(req2)
	if connectChannel != "enrich" {
		t.Fatalf("HTTPS CONNECT 缺 X-Artex-Channel: enrich，实际 %q", connectChannel)
	}
}

func TestW4cEnrichSkipsEgressDeny403(t *testing.T) {
	var seenChannel string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenChannel = r.Header.Get("X-Artex-Channel")
		// 平台出网闸真拒绝：按导出接口补签 HMAC 证明头（裸 deny 头一律不认）。
		traffic.WriteEgressDenial(w, r, traffic.EgressDecision{
			Host:       "10.99.0.7",
			Allowed:    false,
			Reason:     "未携带任务身份，拒绝出网",
			ReasonCode: "unattributed",
		})
	}))
	defer proxy.Close()

	// as 为 nil：任何一次 UpsertHTTPService 调用都会解引用 nil 并 panic，
	// 据此钉死「出网闸 403 不污染资产状态」。
	c := &engineCore{
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("doHTTP 把出网闸 403 当目标响应写回资产: %v", r)
			}
		}()
		c.doHTTP(1, "http://10.99.0.7/probe")
	}()
	if seenChannel != "enrich" {
		t.Fatalf("doHTTP 探测请求未声明平台通道，实际 %q", seenChannel)
	}
}
