package server

// W4E-P2-4：代理分支出网守卫半修（替换后审查报告 §3.4 P2-4 残余）。
// 先钉红断言再改实现：有代理分支必须有 CheckURLHost 预检 + CheckRedirect，
// 且 InsecureSkipVerify 仅允许在明确加载录制代理 CA 时保留；原生直连路径的
// netguard 拨号守卫不得放宽。

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

// w4eProxyHandler 起一个计数代理：按 redirectTo 决定回 200 还是跨主机 302。
func w4eProxyHandler(t *testing.T, redirectTo string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if redirectTo != "" {
			w.Header().Set("Location", redirectTo)
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// w4eRecordingCA 在 traffic 目录写入合法 PEM 自签 CA 并开启捕获态，
// 使 m.ProxyCACert() 非空（仅录制代理具备 CA），m.ProxyAddr() 指向 addr。
func w4eRecordingCA(t *testing.T, addr string) *Manager {
	t.Helper()
	dir := t.TempDir()
	tr, err := traffic.Open(dir, addr)
	if err != nil {
		t.Fatalf("traffic.Open: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "w4e-recording-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "_ca", "mitmproxy-ca-cert.pem"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return &Manager{traffic: tr, trafficOn: true}
}

func w4eCallHTTPTool(s *Server, spec httpExec) (string, bool) {
	raw, _ := json.Marshal(spec)
	res, err := s.runHTTPTool(context.Background(), raw, map[string]any{}, nil)
	if err != nil {
		return err.Error(), true
	}
	return res.Flatten(), res.IsError
}

// TestW4ECustomToolProxyEgressGuard 自定义 http 工具代理路径：受限段/跨主机跳转
// 必须被拒，合法录制代理路径仍然通。
func TestW4ECustomToolProxyEgressGuard(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	proxy, hits := w4eProxyHandler(t, "")
	s := &Server{m: &Manager{globalProxy: proxy.URL}}

	// 1. 受限段（云元数据）在代理路径必须前置拒绝，且不得抵达代理。
	out, errFlag := w4eCallHTTPTool(s, httpExec{URL: "http://169.254.169.254/latest/meta-data/", Proxy: proxy.URL})
	if !errFlag || !strings.Contains(out, "拒绝访问受限地址") {
		t.Fatalf("代理路径云元数据必须被拒: isError=%v out=%s", errFlag, out)
	}
	if hits.Load() != 0 {
		t.Fatalf("受限目标不得抵达代理，实际 %d 次", hits.Load())
	}

	// 2. 合法录制代理路径（use_recording_proxy）保留：CA 加载后请求正常返回。
	recProxy, recHits := w4eProxyHandler(t, "")
	recMgr := w4eRecordingCA(t, strings.TrimPrefix(recProxy.URL, "http://"))
	recSrv := &Server{m: recMgr}
	out, errFlag = w4eCallHTTPTool(recSrv, httpExec{URL: "http://public.example/page", UseRecordingProxy: true})
	if errFlag || !strings.Contains(out, `"status":200`) {
		t.Fatalf("合法录制代理路径应保留: isError=%v out=%s", errFlag, out)
	}
	if recHits.Load() != 1 {
		t.Fatalf("合法录制代理请求应抵达代理 1 次，实际 %d", recHits.Load())
	}

	// 3. 代理回跨主机 302：必须被 CheckRedirect 拒绝，不得跟随第二跳。
	redir, redirHits := w4eProxyHandler(t, "http://other.example/landing")
	redirS := &Server{m: &Manager{globalProxy: redir.URL}}
	out, errFlag = w4eCallHTTPTool(redirS, httpExec{URL: "http://public.example/page", Proxy: redir.URL})
	if !errFlag || !strings.Contains(out, "跨主机重定向") {
		t.Fatalf("代理跨主机重定向必须被拒: isError=%v out=%s", errFlag, out)
	}
	if redirHits.Load() != 1 {
		t.Fatalf("跨主机重定向不得发起第二跳: 代理命中 %d 次", redirHits.Load())
	}
}

// TestW4EReconProxyEgressGuard 测绘源代理路径：受限段、跨主机跳转均拒，凭据
// 脱敏语义不变，合法代理查询路径保留。
func TestW4EReconProxyEgressGuard(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	const email = "operator@example.com"
	const secret = "sk-live-w4e-SECRET-98765"

	proxy, hits := w4eProxyHandler(t, "")
	s := &Server{m: &Manager{globalProxy: proxy.URL}}
	client, err := s.buildReconClient("fofa", "http://169.254.169.254", email+":"+secret)
	if err != nil {
		t.Fatal(err)
	}
	verr := client.Verify(context.Background())
	if verr == nil || !strings.Contains(verr.Error(), "拒绝访问受限地址") {
		t.Fatalf("测绘代理路径云元数据必须被拒: %v", verr)
	}
	if strings.Contains(verr.Error(), secret) || strings.Contains(verr.Error(), email) {
		t.Fatalf("守卫拒绝不得泄露凭据: %s", verr.Error())
	}
	if hits.Load() != 0 {
		t.Fatalf("受限目标不得抵达代理，实际 %d 次", hits.Load())
	}

	// 跨主机重定向：代理回 302 指向另一个主机，禁止跟随且错误脱敏。
	redir, redirHits := w4eProxyHandler(t, "http://other.example/landing")
	redirS := &Server{m: &Manager{globalProxy: redir.URL}}
	c2, err := redirS.buildReconClient("fofa", "http://public.example", email+":"+secret)
	if err != nil {
		t.Fatal(err)
	}
	verr2 := c2.Verify(context.Background())
	if verr2 == nil || !strings.Contains(verr2.Error(), "跨主机重定向") {
		t.Fatalf("测绘代理跨主机重定向必须被拒: %v", verr2)
	}
	if strings.Contains(verr2.Error(), secret) || strings.Contains(verr2.Error(), email) {
		t.Fatalf("重定向拒绝不得泄露凭据: %s", verr2.Error())
	}
	if redirHits.Load() != 1 {
		t.Fatalf("跨主机重定向不得发起第二跳: 代理命中 %d 次", redirHits.Load())
	}

	// 合法代理查询通道保留。
	good, goodHits := w4eProxyHandler(t, "")
	goodS := &Server{m: &Manager{globalProxy: good.URL}}
	c3, err := goodS.buildReconClient("fofa", "http://public.example", email+":"+secret)
	if err != nil {
		t.Fatal(err)
	}
	if verr3 := c3.Verify(context.Background()); verr3 != nil {
		t.Fatalf("合法测绘代理路径应通过: %v", verr3)
	}
	if goodHits.Load() != 1 {
		t.Fatalf("合法测绘请求应抵达代理 1 次，实际 %d", goodHits.Load())
	}
}

// TestW4ERetestBaselineProxyGuardAndTLS 复测 baseline 客户端：代理路径受限段预检、
// 不跟随重定向；InsecureSkipVerify 只在明确使用录制代理 CA 时开启，否则默认校验；
// 直连路径拨号守卫不放松。
func TestW4ERetestBaselineProxyGuardAndTLS(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	proxy, hits := w4eProxyHandler(t, "http://other.example/landing")
	s := &Server{m: &Manager{globalProxy: proxy.URL}}
	c := s.retestBaselineClient(1)
	if c.CheckRedirect == nil {
		t.Fatal("baseline 客户端必须挂 CheckRedirect / ErrUseLastResponse")
	}
	// 默认 TLS 校验：仅配全局代理且没有录制代理 CA，绝不能 InsecureSkipVerify。
	if tr := w4eBaseTransport(c.Transport); tr == nil || (tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify) {
		t.Fatalf("非录制代理 CA 场景不得跳过 TLS 校验: %+v", tr)
	}

	req, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	_, err := c.Do(req)
	if err == nil || !strings.Contains(err.Error(), "拒绝访问受限地址") {
		t.Fatalf("baseline 代理受限段必须被拒: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("baseline 受限目标不得抵达代理，实际 %d 次", hits.Load())
	}

	req2, _ := http.NewRequest(http.MethodGet, "http://public.example/page", nil)
	resp, err := c.Do(req2)
	if err != nil {
		t.Fatalf("baseline ErrUseLastResponse 应返回第一跳响应: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "http://other.example/landing" {
		t.Fatalf("baseline 不得跟随跨主机重定向: status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if hits.Load() != 1 {
		t.Fatalf("baseline 不得发起第二跳: 代理命中 %d 次", hits.Load())
	}

	// 明确使用录制代理 CA：保留 InsecureSkipVerify（注释约束）。
	recMgr := w4eRecordingCA(t, "127.0.0.1:0")
	recC := (&Server{m: recMgr}).retestBaselineClient(1)
	if tr := w4eBaseTransport(recC.Transport); tr == nil || tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("明确使用录制代理 CA 时应保留跳过校验: %+v", tr)
	}

	// 直连路径：拨号守卫仍在且默认 TLS 校验。
	directC := (&Server{m: &Manager{}}).retestBaselineClient(1)
	tr := w4eBaseTransport(directC.Transport)
	if tr == nil || tr.DialContext == nil {
		t.Fatal("直连路径必须保留 netguard 拨号守卫")
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("直连路径不得跳过 TLS 校验")
	}
	req3, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if _, derr := directC.Do(req3); derr == nil || !strings.Contains(derr.Error(), "agent 出网") {
		t.Fatalf("直连路径受限段必须被拨号守卫拒绝: %v", derr)
	}
}

func w4eBaseTransport(rt http.RoundTripper) *http.Transport {
	switch x := rt.(type) {
	case *http.Transport:
		return x
	case proxyURLGuardTransport:
		tr, _ := x.base.(*http.Transport)
		return tr
	default:
		return nil
	}
}
