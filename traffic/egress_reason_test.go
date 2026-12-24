package traffic

// WEBFETCH-HEALTH-1：出网拒绝的机器可读原因（reason_code / 403 头 / 修复提示），
// 以及「加字段不改变任何 allow/deny 判定」的逐条回归。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// openReasonTestTraffic 打开一个带 SQLite 流量索引的 Traffic：egressGate 的
// 拒绝路径会写流量记录，不能用零值。代理地址用 127.0.0.1:0（不启动监听）。
func openReasonTestTraffic(t *testing.T) *Traffic {
	t.Helper()
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatalf("打开 Traffic 失败: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

// TestEgressGateDeniesWithReasonHeaders pins the 403 denial contract:
// decision/reason/task headers are set, the body keeps the human reason and
// gains a repair hint, and the audit decision carries the reason code.
func TestEgressGateDeniesWithReasonHeaders(t *testing.T) {
	tr := openReasonTestTraffic(t)
	scope := &egressScopeStub{hosts: map[int64][]string{5: {"a.example.com"}}}
	tr.SetEgressScope(scope)

	rec := httptest.NewRecorder()
	ok, err := tr.egressGate(rec, egressRequest(t, 5, "http://b.example.com/x"))
	if ok || err == nil {
		t.Fatal("范围外目的地必须被闸门拦下")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("被拦下的请求应回 403，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("X-Artex-Egress-Decision"); got != "deny" {
		t.Fatalf("X-Artex-Egress-Decision=%q，期望 deny", got)
	}
	if got := rec.Header().Get("X-Artex-Egress-Reason"); got != "scope_deny" {
		t.Fatalf("X-Artex-Egress-Reason=%q，期望 scope_deny", got)
	}
	if got := rec.Header().Get("X-Artex-Egress-Task"); got != "5" {
		t.Fatalf("X-Artex-Egress-Task=%q，期望 5", got)
	}
	body := rec.Body.String()
	for _, want := range []string{"不在本任务范围内", "修复：", "scope 行"} {
		if !strings.Contains(body, want) {
			t.Fatalf("403 正文缺少 %q：%s", want, body)
		}
	}
	if len(scope.decisions) != 1 || scope.decisions[0].ReasonCode != "scope_deny" {
		t.Fatalf("审计判定应带 reason_code=scope_deny，实际 %+v", scope.decisions)
	}
}

// TestEgressGateUnattributedReason pins the unattributed denial code and that
// the task header stays ASCII.
func TestEgressGateUnattributedReason(t *testing.T) {
	tr := openReasonTestTraffic(t)
	rec := httptest.NewRecorder()
	ok, err := tr.egressGate(rec, egressRequest(t, 0, "http://a.example.com/x"))
	if ok || err == nil {
		t.Fatal("未归属请求必须被拦下")
	}
	if got := rec.Header().Get("X-Artex-Egress-Reason"); got != "unattributed" {
		t.Fatalf("X-Artex-Egress-Reason=%q，期望 unattributed", got)
	}
	if got := rec.Header().Get("X-Artex-Egress-Task"); got != "unattributed" {
		t.Fatalf("X-Artex-Egress-Task=%q，期望 unattributed", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "未携带任务身份") || !strings.Contains(body, "修复：") {
		t.Fatalf("403 正文必须保留原因并给修复提示：%s", body)
	}
}

// TestEgressGatePortDeniedReason pins the CONNECT port rejection code.
func TestEgressGatePortDeniedReason(t *testing.T) {
	tr := openReasonTestTraffic(t)
	scope := &egressScopeStub{hosts: map[int64][]string{5: {"a.example.com"}}}
	tr.SetEgressScope(scope)

	req, err := http.NewRequest(http.MethodConnect, "http://a.example.com:8443", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(egressTaskTokenHeader, SignEgressTaskToken(5))
	rec := httptest.NewRecorder()
	ok, gerr := tr.egressGate(rec, req)
	if ok || gerr == nil {
		t.Fatal("非白名单端口的 CONNECT 必须被拦下")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应回 403，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("X-Artex-Egress-Reason"); got != "port_not_allowed" {
		t.Fatalf("X-Artex-Egress-Reason=%q，期望 port_not_allowed", got)
	}
	if got := rec.Header().Get("X-Artex-Egress-Task"); got != "5" {
		t.Fatalf("X-Artex-Egress-Task=%q，期望 5", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "不在白名单") || !strings.Contains(body, "egress_allowed_ports") {
		t.Fatalf("端口拒绝的修复提示必须点名 egress_allowed_ports：%s", body)
	}
	if len(scope.decisions) != 1 || scope.decisions[0].ReasonCode != "port_not_allowed" {
		t.Fatalf("审计判定应带 reason_code=port_not_allowed，实际 %+v", scope.decisions)
	}
}

// TestEgressDecisionJSONHasReasonCode pins that both the decision JSON and the
// audit payload expose reason_code next to the human reason.
func TestEgressDecisionJSONHasReasonCode(t *testing.T) {
	d := EgressDecision{TaskID: 5, Attributed: true, Host: "a.example.com",
		URL: "http://a.example.com/x", Method: "GET", Allowed: false,
		Reason: "越界", ReasonCode: "scope_deny"}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"reason_code":"scope_deny"`) {
		t.Fatalf("判定 JSON 缺 reason_code：%s", b)
	}
	var audit map[string]any
	if err := json.Unmarshal(d.auditPayload(), &audit); err != nil {
		t.Fatalf("审计 payload 不是合法 JSON: %v", err)
	}
	if audit["reason_code"] != "scope_deny" {
		t.Fatalf("审计 payload 的 reason_code=%v，期望 scope_deny", audit["reason_code"])
	}
}

// TestEgressDecideVerdictsUnchangedWithReasonCodes pins each decision path's
// allow/deny outcome (identical to the pre-change behaviour) together with the
// newly added reason code. The verdicts are the contract; reason_code is
// additive.
func TestEgressDecideVerdictsUnchangedWithReasonCodes(t *testing.T) {
	cases := []struct {
		name        string
		wire        func(t *testing.T, tr *Traffic) *http.Request
		taskID      int64
		attributed  bool
		wantAllowed bool
		wantCode    string
	}{
		{
			name: "in-scope allow",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"a.example.com"}}})
				return egressRequest(t, 5, "http://a.example.com/x")
			},
			taskID: 5, attributed: true, wantAllowed: true,
		},
		{
			name: "out-of-scope deny",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"a.example.com"}}})
				return egressRequest(t, 5, "http://b.example.com/x")
			},
			taskID: 5, attributed: true, wantAllowed: false, wantCode: "scope_deny",
		},
		{
			name: "scope query error deny",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetEgressScope(&egressScopeStub{err: errors.New("范围查询失败")})
				return egressRequest(t, 5, "http://a.example.com/x")
			},
			taskID: 5, attributed: true, wantAllowed: false, wantCode: "scope_unavailable",
		},
		{
			name: "scope not wired deny",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				return egressRequest(t, 5, "http://a.example.com/x")
			},
			taskID: 5, attributed: true, wantAllowed: false, wantCode: "scope_not_wired",
		},
		{
			name: "unattributed deny",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"a.example.com"}}})
				return egressRequest(t, 0, "http://a.example.com/x")
			},
			taskID: 0, attributed: false, wantAllowed: false, wantCode: "unattributed",
		},
		{
			name: "platform channel allow",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetPlatformChannels(mustParseChannels(t, `[{"name":"enrich","hosts":[".assets.example.com"]}]`))
				req := egressRequest(t, 0, "http://mirror.assets.example.com/x")
				req.Header.Set(platformChannelHeader, "enrich")
				return req
			},
			taskID: 0, attributed: false, wantAllowed: true,
		},
		{
			name: "loopback literal deny",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"127.0.0.1"}}})
				return egressRequest(t, 5, "http://127.0.0.1/x")
			},
			taskID: 5, attributed: true, wantAllowed: false, wantCode: "localhost",
		},
		{
			name: "blocked address deny",
			wire: func(t *testing.T, tr *Traffic) *http.Request {
				tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"169.254.169.254"}}})
				return egressRequest(t, 5, "http://169.254.169.254/latest")
			},
			taskID: 5, attributed: true, wantAllowed: false, wantCode: "blocked_address",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &Traffic{}
			req := tc.wire(t, tr)
			d := tr.egressDecide(context.Background(), req, tc.taskID, tc.attributed)
			if d.Allowed != tc.wantAllowed {
				t.Fatalf("allowed=%v，期望 %v（reason=%s）", d.Allowed, tc.wantAllowed, d.Reason)
			}
			if d.ReasonCode != tc.wantCode {
				t.Fatalf("reason_code=%q，期望 %q（reason=%s）", d.ReasonCode, tc.wantCode, d.Reason)
			}
		})
	}
}
