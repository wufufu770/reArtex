package traffic

// S3-23D 发现 2：writeEgressDenied 产生的拒绝标记携带进程内 HMAC 证明，
// 可被同进程消费方（enrich）验真；篡改判定头或换主机都验不过。

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestR23CWriteEgressDeniedSignedProof(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://10.99.0.7/probe", nil)
	d := EgressDecision{
		Host:       "10.99.0.7",
		Allowed:    false,
		Reason:     "目标不在本任务授权范围",
		ReasonCode: "scope_deny",
	}
	rec := httptest.NewRecorder()
	writeEgressDenied(rec, req, d)
	h := rec.Header()
	if got := h.Get("X-Artex-Egress-Decision"); got != "deny" {
		t.Fatalf("X-Artex-Egress-Decision=%q，期望 deny", got)
	}
	if got := h.Get(EgressDenialProofHeader); got == "" {
		t.Fatal("writeEgressDenied 未签发 HMAC 证明头")
	}
	if !VerifyEgressDenialHeader(h, req.Method, req.URL.String(), d.Host) {
		t.Fatal("writeEgressDenied 自身响应验真失败")
	}
	if VerifyEgressDenialHeader(h, http.MethodGet, "http://10.99.0.8/probe", d.Host) {
		t.Fatal("换请求后 HMAC 证明仍验过（未绑定请求）")
	}
	if VerifyEgressDenialHeader(h, req.Method, req.URL.String(), "10.99.0.8") {
		t.Fatal("换主机后 HMAC 证明仍验过（未绑定主机）")
	}
	h.Set("X-Artex-Egress-Reason", "unattributed")
	if VerifyEgressDenialHeader(h, req.Method, req.URL.String(), d.Host) {
		t.Fatal("篡改拒绝原因后 HMAC 证明仍验过")
	}
}
