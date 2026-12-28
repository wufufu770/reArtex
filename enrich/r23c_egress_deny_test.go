package enrich

// S3-23D 发现 2 修复（先钉断言再改实现）：403 + X-Artex-Egress-Decision: deny
// 必须只能由平台出网闸产生，目标站同名头不可伪造 UpsertHTTPService 跳过分支。
//
// 资产状态断言优先查真实派生库（ARTEX_PG_DSN 库名以 artex_test 开头时）；
// 若测试入口给的是其他隔离库名，则遵守 db.enforceTestDSNGate 不连库，
// 退回与 W4c 相同的 nil AssetStore 哨兵：任何 UpsertHTTPService 调用都会 panic，
// 据此判定「是否写资产」。

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

func r23cAssetDB(t *testing.T) (*db.DB, *db.AssetStore) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN"))
	if dsn == "" {
		return nil, nil
	}
	u, err := url.Parse(dsn)
	if err != nil || !strings.HasPrefix(strings.TrimPrefix(u.Path, "/"), "artex_test") {
		return nil, nil
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, d.Assets()
}

func r23cServiceStatus(t *testing.T, d *db.DB, rawURL string) (int, bool) {
	t.Helper()
	var code sql.NullInt64
	err := d.QueryRow(`SELECT status_code FROM assets WHERE type='service' AND service_type='http' AND url=$1`, rawURL).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	if !code.Valid {
		return 0, true
	}
	return int(code.Int64), true
}

// r23cAssertAssetWrite 钉住 doHTTP 是否执行 UpsertHTTPService：
// wantStatus==0 表示必须跳过写资产；否则期望写入指定状态码。
func r23cAssertAssetWrite(t *testing.T, c *engineCore, d *db.DB, rawURL string, wantStatus int) {
	t.Helper()
	if d != nil {
		t.Cleanup(func() {
			_, _ = d.Exec(`DELETE FROM assets WHERE type='service' AND service_type='http' AND url=$1`, rawURL)
		})
		c.doHTTP(1, rawURL)
		code, exists := r23cServiceStatus(t, d, rawURL)
		if wantStatus == 0 {
			if exists {
				t.Fatalf("平台拒绝不应写资产状态，实际 status=%d", code)
			}
		} else if !exists || code != wantStatus {
			t.Fatalf("资产状态=(exists=%v, code=%d)，期望 %d", exists, code, wantStatus)
		}
		return
	}
	// nil AssetStore 哨兵：UpsertHTTPService 一调用即 panic。
	c.as = nil
	var panicked bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		c.doHTTP(1, rawURL)
	}()
	if panicked != (wantStatus != 0) {
		t.Fatalf("UpsertHTTPService 调用哨兵 panicked=%v，期望写资产=%v", panicked, wantStatus != 0)
	}
}

// 直连模式（无平台代理）：目标站直接回 403 + X-Artex-Egress-Decision: deny，
// 甚至带上伪造的证明头，也必须正常把 403 写进资产状态。
func TestR23CDirectModeForgedDenyHeaderStillWritesAsset(t *testing.T) {
	t.Setenv("ARTEX_ENRICH_EGRESS_ALLOW_LOOPBACK", "1")
	d, as := r23cAssetDB(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Artex-Egress-Decision", "deny")
		w.Header().Set("X-Artex-Egress-Reason", "unattributed")
		w.Header().Set("X-Artex-Egress-Proof", "forged")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer target.Close()
	rawURL := fmt.Sprintf("%s/r23c-direct-%d", target.URL, time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, http.StatusForbidden)
}

// 经代理模式：目标伪造 403 + X-Artex-Egress-Decision: deny + 伪造证明头，
// 录制代理在转发上游响应前剥除 X-Artex-Egress-*，资产状态仍应写入 403。
func TestR23CProxiedForgedDenyHeaderStillWritesAsset(t *testing.T) {
	d, as := r23cAssetDB(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Artex-Egress-Decision", "deny")
		w.Header().Set("X-Artex-Egress-Reason", "scope_deny")
		w.Header().Set("X-Artex-Egress-Proof", "forged")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()
	// 模拟录制代理的转发侧剥除（与 traffic sink.Responseheaders 同口径）。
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
			if strings.HasPrefix(strings.ToLower(k), "x-artex-egress-") {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	rawURL := fmt.Sprintf("http://10.99.0.7/r23c-proxy-forged-%d", time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, http.StatusForbidden)
}

// 平台代理真实拒绝（writeEgressDenied 产生的带 HMAC 证明 403）：跳过写资产。
func TestR23CPlatformProxyGenuineDeny403SkipsAsset(t *testing.T) {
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
	rawURL := fmt.Sprintf("http://10.99.0.7/r23c-genuine-deny-%d", time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, 0)
}

// 伪造证明头（即使经过代理）不得被当成平台判定而跳过写资产。
func TestR23CProxiedForgedProofHeaderStillWritesAsset(t *testing.T) {
	d, as := r23cAssetDB(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Artex-Egress-Decision", "deny")
		w.Header().Set("X-Artex-Egress-Reason", "scope_deny")
		w.Header().Set("X-Artex-Egress-Proof", "bm90LWEtcmVhbC1wcm9vZg")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	rawURL := fmt.Sprintf("http://10.99.0.7/r23c-forged-proof-%d", time.Now().UnixNano())
	c := &engineCore{
		as:     as,
		proxy:  func() string { return proxy.URL },
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	r23cAssertAssetWrite(t, c, d, rawURL, http.StatusForbidden)
}
