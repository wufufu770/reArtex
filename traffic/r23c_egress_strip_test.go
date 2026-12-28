package traffic

// S3-23D 发现 2 修复（先钉断言再改实现）：录制代理转发上游响应前必须剥除
// X-Artex-Egress-* 系列头，目标站不能借同名头伪装出网闸拒绝。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lqqyt2423/go-mitmproxy/proxy"
)

func TestR23CSinkStripsUpstreamEgressHeaders(t *testing.T) {
	f := &proxy.Flow{
		Request: &proxy.Request{Method: http.MethodGet},
		Response: &proxy.Response{
			StatusCode: http.StatusForbidden,
			Header: http.Header{
				"Content-Type":            {"text/plain; charset=utf-8"},
				"X-Artex-Egress-Decision": {"deny"},
				"x-artex-egress-reason":   {"scope_deny"},
				"X-Artex-Egress-Task":     {"5"},
				"X-Artex-Egress-Proof":    {"forged-proof"},
			},
		},
	}
	s := &sink{}
	s.Responseheaders(f)
	for k := range f.Response.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-artex-egress-") {
			t.Fatalf("上游 X-Artex-Egress-* 头未被剥除: %q=%q", k, f.Response.Header[k])
		}
	}
	if got := f.Response.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("非平台头被误删: Content-Type=%q", got)
	}
}

// 平台拨号守卫签发的 403 经代理转发时证明验真，固定四头保留、额外夹带头剥除。
func TestR23CSinkPreservesSignedDialGuardDenial(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://10.99.0.7/probe", nil)
	d := EgressDecision{Host: "10.99.0.7", ReasonCode: "blocked_address"}
	h := make(http.Header)
	setEgressDenialHeaders(h, req, d)
	h.Set("X-Artex-Egress-Evil", "target-injected")
	f := &proxy.Flow{
		Request:  &proxy.Request{Method: req.Method, URL: req.URL},
		Response: &proxy.Response{StatusCode: http.StatusForbidden, Header: h},
	}
	(&sink{}).Responseheaders(f)
	if !VerifyEgressDenialHeader(f.Response.Header, req.Method, req.URL.String(), d.Host) {
		t.Fatal("平台签名的拨号守卫拒绝头被误剥")
	}
	if got := f.Response.Header.Get("X-Artex-Egress-Evil"); got != "" {
		t.Fatalf("额外 X-Artex-Egress-* 头未被剥除: %q", got)
	}
}
