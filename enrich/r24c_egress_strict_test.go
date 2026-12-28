package enrich

// S3-24C 发现 2/3 修复（先钉断言再改实现）：
//  1. 无 HMAC 证明头的裸 X-Artex-Egress-Decision: deny 不得跳过资产状态回写；
//  2. 大写主机 URL.Hostname() 下平台真拒绝证明须验真通过，资产状态不污染。

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

// 目标伪造 403 + 裸 deny 头（无证明头），即使经代理转发也必须写回资产状态。
func TestR24CBareDenyHeaderWithoutProofStillWritesAsset(t *testing.T) {
	d, as := r23cAssetDB(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Artex-Egress-Decision", "deny")
		w.Header().Set("X-Artex-Egress-Reason", "scope_deny")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()
	upstreamHost := strings.TrimPrefix(upstream.URL, "http://")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := r.Clone(r.Context())
		out.RequestURI = ""
		out.URL.Scheme = "http"
		out.URL.Host = upstreamHost
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	rawURL := fmt.Sprintf("http://10.99.0.7/r24c-bare-deny-%d", time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, http.StatusForbidden)
}

// 平台真拒绝（带 HMAC 证明头）跳过资产回写；此处按小写主机签发，与 egressDecide 同口径。
func TestR24CPlatformGenuineSignedDenialSkipsAsset(t *testing.T) {
	d, as := r23cAssetDB(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traffic.WriteEgressDenial(w, r, traffic.EgressDecision{
			Host:       "10.99.0.7",
			Allowed:    false,
			Reason:     "目标不在本任务授权范围",
			ReasonCode: "scope_deny",
		})
	}))
	defer proxy.Close()
	rawURL := fmt.Sprintf("http://10.99.0.7/r24c-signed-deny-%d", time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, 0)
}

// 大写主机被范围闸拒绝：签侧小写 host，验侧 URL.Hostname() 大写；
// 证明必须验真通过，不得把 403 写成资产状态。
func TestR24CUppercaseHostPlatformDenialSkipsAsset(t *testing.T) {
	d, as := r23cAssetDB(t)
	var seenURL string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenURL = r.URL.String()
		traffic.WriteEgressDenial(w, r, traffic.EgressDecision{
			Host:       "example.com", // egressDestinationHost 小写口径
			Allowed:    false,
			Reason:     "目标不在本任务授权范围",
			ReasonCode: "scope_deny",
		})
	}))
	defer proxy.Close()
	rawURL := fmt.Sprintf("http://EXAMPLE.COM/r24c-case-%d", time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, 0)
	if seenURL != rawURL {
		t.Fatalf("探测请求 URL 被改写: %q，期望 %q", seenURL, rawURL)
	}
}
