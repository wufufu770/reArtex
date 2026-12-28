package server

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// N-2：peakAuditGate 审计写失败必须返回错误（由闸门 fail-closed 拒绝），不再静默放行。
func TestPeakAuditGateFailsClosedWithoutDB(t *testing.T) {
	s := &Server{m: &Manager{}}
	if err := s.peakAuditGate("gate_allowed", "ARTEX", peakFourConditions{}, "nonce"); err == nil {
		t.Fatal("审计链不可用时 peakAuditGate 必须返回错误")
	}
}

// N-3：traffic 未装配时 GC 保护返回 false（避免永久全保护空转），
// 句柄存在但查询失败仍 fail-closed 返回 true。
func TestTrafficBlobRefsProtectedNoSQLiteAndQueryError(t *testing.T) {
	if protected, err := trafficBlobRefsProtected(nil, "abc"); err != nil || protected {
		t.Fatalf("traffic 未装配应返回 false: protected=%v err=%v", protected, err)
	}
	closed, err := sql.Open("pgx", "postgres://127.0.0.1:1/closed")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if protected, err := trafficBlobRefsProtected(closed, "abc"); err != nil || !protected {
		t.Fatalf("SQLite 查询失败必须 fail-closed 返回 true: protected=%v err=%v", protected, err)
	}
}

// N-4：ARTEX_TRUSTED_PROXY 严格布尔 + 可信 CIDR 白名单；非法值/非白名单对端不采信 XFF。
func TestTrustedProxyStrictBoolAndCIDR(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", false}, {"1", true}, {"true", true}, {"yes", true},
		{"0", false}, {"false", false}, {"off", false}, {"flase", false},
	} {
		t.Setenv("ARTEX_TRUSTED_PROXY", tc.val)
		t.Setenv("ARTEX_TRUSTED_PROXY_CIDR", "")
		if got := trustedProxyEnabled(); got != tc.want {
			t.Fatalf("ARTEX_TRUSTED_PROXY=%q: got=%v want=%v", tc.val, got, tc.want)
		}
	}
	t.Setenv("ARTEX_TRUSTED_PROXY", "1")
	t.Setenv("ARTEX_TRUSTED_PROXY_CIDR", "10.0.0.0/8")
	if !remoteAddrTrustedProxy("10.1.2.3:54321") || remoteAddrTrustedProxy("203.0.113.9:1234") {
		t.Fatal("可信代理 CIDR 判定错误")
	}
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if key := loginRateKeyFromRequest(r, "ARTEX"); !strings.HasPrefix(key, "203.0.113.9\x00") {
		t.Fatalf("非白名单对端不得采信 XFF: key=%q", key)
	}
	r.RemoteAddr = "10.1.2.3:54321"
	if key := loginRateKeyFromRequest(r, "ARTEX"); !strings.HasPrefix(key, "198.51.100.7\x00") {
		t.Fatalf("白名单反代应采信 XFF 最右一跳: key=%q", key)
	}
	t.Setenv("ARTEX_TRUSTED_PROXY_CIDR", "not-a-cidr")
	if key := loginRateKeyFromRequest(r, "ARTEX"); !strings.HasPrefix(key, "10.1.2.3\x00") {
		t.Fatalf("非法 CIDR 配置必须 fail-closed 回落 RemoteAddr: key=%q", key)
	}
}
