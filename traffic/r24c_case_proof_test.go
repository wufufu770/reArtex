package traffic

// S3-24C 发现 2 修复（先钉断言再改实现）：出网拒绝 HMAC 证明的 host 大小写归一化。
// 签侧 egressDestinationHost 小写 host，验侧 URL.Hostname() 保留大小写；
// egressDenialProof / VerifyEgressDenialHeader 必须统一 ToLower(TrimSpace(host))，
// 否则大写主机拒绝证明验不过，代理剥头还会把平台签名误当目标伪造剥掉。

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lqqyt2423/go-mitmproxy/proxy"
)

func TestR24CUppercaseHostProofNormalized(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://EXAMPLE.COM/Case/Path?a=1", nil)
	d := EgressDecision{
		Host:       "example.com", // egressDecide 签侧小写口径
		Allowed:    false,
		ReasonCode: "scope_deny",
		TaskID:     5,
	}
	h := make(http.Header)
	setEgressDenialHeaders(h, req, d)
	if !VerifyEgressDenialHeader(h, req.Method, req.URL.String(), req.URL.Hostname()) {
		t.Fatal("大写主机 URL.Hostname() 验真失败：证明 host 未归一化")
	}
	if !VerifyEgressDenialHeader(h, req.Method, req.URL.String(), "  EXAMPLE.COM  ") {
		t.Fatal("证明验真未对 host 做 TrimSpace+ToLower")
	}
	// 签侧直接传大写 host 的测试桩也须归一化。
	dUpper := d
	dUpper.Host = "EXAMPLE.COM"
	hUpper := make(http.Header)
	setEgressDenialHeaders(hUpper, req, dUpper)
	if !VerifyEgressDenialHeader(hUpper, req.Method, req.URL.String(), "example.com") {
		t.Fatal("签侧大写 host 未归一化")
	}
	// 不放宽：换主机/换方法/篡改原因仍须验不过。
	if VerifyEgressDenialHeader(h, req.Method, req.URL.String(), "OTHER.COM") {
		t.Fatal("换主机仍验过")
	}
	if VerifyEgressDenialHeader(h, http.MethodPost, req.URL.String(), req.URL.Hostname()) {
		t.Fatal("换方法仍验过")
	}
	hTampered := h.Clone()
	hTampered.Set("X-Artex-Egress-Reason", "unattributed")
	if VerifyEgressDenialHeader(hTampered, req.Method, req.URL.String(), req.URL.Hostname()) {
		t.Fatal("篡改原因仍验过")
	}
}

func TestR24CUppercaseHostSinkPreservesSignedDenial(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://EXAMPLE.COM/r24c-case", nil)
	d := EgressDecision{Host: "example.com", ReasonCode: "scope_deny", TaskID: 5}
	h := make(http.Header)
	setEgressDenialHeaders(h, req, d)
	h.Set("X-Artex-Egress-Evil", "target-injected")
	f := &proxy.Flow{
		Request:  &proxy.Request{Method: req.Method, URL: req.URL},
		Response: &proxy.Response{StatusCode: http.StatusForbidden, Header: h},
	}
	(&sink{}).Responseheaders(f)
	if !VerifyEgressDenialHeader(f.Response.Header, req.Method, req.URL.String(), req.URL.Hostname()) {
		t.Fatal("大写主机平台签名拒绝头被误剥")
	}
	if got := f.Response.Header.Get("X-Artex-Egress-Evil"); got != "" {
		t.Fatalf("额外 X-Artex-Egress-* 头未被剥除: %q", got)
	}
}

func TestR24CUppercaseHostScopeGateDenialProof(t *testing.T) {
	tr := r23cOpenTraffic(t)
	scope := &egressScopeStub{hosts: map[int64][]string{5: {"allowed.example"}}}
	tr.SetEgressScope(scope)
	req := egressRequest(t, 5, "http://EXAMPLE.COM/r24c-scope-deny")
	rec := httptest.NewRecorder()
	allowed, err := tr.egressGate(rec, req)
	if allowed || err == nil {
		t.Fatalf("范围闸应拒绝大写主机：allowed=%v err=%v", allowed, err)
	}
	if len(scope.decisions) != 1 || scope.decisions[0].ReasonCode != "scope_deny" {
		t.Fatalf("判定未按范围拒绝: %+v", scope.decisions)
	}
	if !VerifyEgressDenialHeader(rec.Header(), req.Method, req.URL.String(), req.URL.Hostname()) {
		t.Fatal("范围闸拒绝响应的证明头按 URL.Hostname() 验真失败")
	}
}
