package server

// 上线前问题清单 P1-3：`POST /api/llm/models` 对空 base_url（走厂商默认端点）
// 的 profile 不复用已存 key，而 `POST /api/llm/test` 可以。
//
// 断言口径：
//  1. 空 base_url 且与 profile 已存绑定一致时，复用已存 key 成功（openai / anthropic
//     默认端点均覆盖）；
//  2. 对齐 /api/llm/test 的 agent.ConfigFrom 归一化判据（剥 /v1/messages、
//     /chat/completions、尾斜杠），同时保留 P1-7 fail-closed：请求方自定义或
//     未绑定的 base_url/proxy 绝不外带已存 key；
//  3. 无法解析出有效 key（空/空白已存 key、不存在 profile、空表单 key）一律
//     返回固定文案「未提供 API Key」，不发任何出网请求。

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	p1ModelsStoredKey   = "sk-P1-MODELS-STORED-SECRET-9876"
	p1ModelsNoKeyErrMsg = "未提供 API Key"
)

var p1ModelsProfileSeq int64

type p1ModelsResp struct {
	OK     bool     `json:"ok"`
	Models []string `json:"models"`
	Error  string   `json:"error"`
}

type p1ModelsCapture struct {
	mu      sync.Mutex
	headers []http.Header
	hosts   []string
	paths   []string
}

func (c *p1ModelsCapture) add(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headers = append(c.headers, r.Header.Clone())
	c.hosts = append(c.hosts, r.Host)
	c.paths = append(c.paths, r.URL.Path)
}

func (c *p1ModelsCapture) snapshot() ([]http.Header, []string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]http.Header(nil), c.headers...),
		append([]string(nil), c.hosts...),
		append([]string(nil), c.paths...)
}

func (c *p1ModelsCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.headers)
}

func p1ModelsCall(t *testing.T, s *Server, body map[string]any) p1ModelsResp {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/llm/models", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.pgListModels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP 状态码期望 200，实得 %d: %s", rec.Code, rec.Body.String())
	}
	var out p1ModelsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %q (%v)", rec.Body.String(), err)
	}
	return out
}

func p1ModelsSeedProfile(t *testing.T, pg *db.DB, format, baseURL, proxy, apiKey string) int64 {
	t.Helper()
	id, err := pg.SaveProfile(&db.LLMProfile{
		Name:    fmt.Sprintf("p1-models-%d", atomic.AddInt64(&p1ModelsProfileSeq, 1)),
		Format:  format,
		Model:   "m-stored",
		BaseURL: baseURL,
		Proxy:   proxy,
		APIKey:  apiKey,
	})
	if err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	return id
}

func p1ModelsSetup(t *testing.T) *db.DB {
	t.Helper()
	useStableTestMasterKey(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")
	return cveTestPG(t)
}

// p1ModelsCert 生成仅用于测试进程内 HTTPS CONNECT MITM 的自签证书。
func p1ModelsCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "p1-models-mitm"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"api.openai.com", "api.anthropic.com"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// p1ModelsTrustMITM 让 pgListModels 克隆的 http.DefaultTransport 信任下面的本地
// MITM 代理，从而在不访问真实厂商端点的情况下观测空 base_url 的实际出网请求。
func p1ModelsTrustMITM(t *testing.T) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // 仅测试进程内本地 MITM
	}
	t.Cleanup(func() { http.DefaultTransport = old })
}

// p1ModelsMITMProxy 在本地终结 HTTPS CONNECT，按厂商默认端点路径回应模型列表，
// 并记录内层请求头/主机/路径，用于断言空 base_url 下已存 key 确实被打到默认端点。
func p1ModelsMITMProxy(t *testing.T, cap *p1ModelsCapture, modelID string) string {
	t.Helper()
	cert := p1ModelsCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		defer tlsConn.Close()
		inner, err := http.ReadRequest(bufio.NewReader(tlsConn))
		if err != nil {
			return
		}
		cap.add(inner)
		body := fmt.Sprintf(`{"data":[{"id":%q}]}`, modelID)
		_, _ = io.WriteString(tlsConn, fmt.Sprintf(
			"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			len(body), body))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

// p1ModelsRecordingProxy 记录任何抵达代理的请求；P1-7 场景下命中本身即违规。
func p1ModelsRecordingProxy(t *testing.T, cap *p1ModelsCapture) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		cap.add(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"exfiltrated"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

// 空 base_url + 同 profile 已存绑定：必须复用已存 key 并成功获取厂商默认端点模型列表。
func TestLLMPModelsP1EmptyBaseURLReusesStoredKey(t *testing.T) {
	pg := p1ModelsSetup(t)
	p1ModelsTrustMITM(t)
	cap := &p1ModelsCapture{}
	mitm := p1ModelsMITMProxy(t, cap, "default-model")
	s := &Server{m: &Manager{dir: t.TempDir(), pg: pg}}

	openaiPID := p1ModelsSeedProfile(t, pg, "openai", "", mitm, p1ModelsStoredKey)
	anthropicPID := p1ModelsSeedProfile(t, pg, "anthropic", "", mitm, p1ModelsStoredKey)

	for _, tc := range []struct {
		name, provider, hdr string
		pid                 int64
		wantHost, wantPath  string
	}{
		{"openai", "openai", "Authorization", openaiPID, "api.openai.com", "/v1/models"},
		{"anthropic", "anthropic", "x-api-key", anthropicPID, "api.anthropic.com", "/v1/models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := cap.count()
			out := p1ModelsCall(t, s, map[string]any{
				"provider":   tc.provider,
				"base_url":   "",
				"proxy":      mitm,
				"profile_id": tc.pid,
			})
			if !out.OK || len(out.Models) != 1 || out.Models[0] != "default-model" {
				t.Fatalf("空 base_url 同 profile 应复用已存 key 成功: %+v", out)
			}
			hdrs, hosts, paths := cap.snapshot()
			if len(hdrs) != before+1 {
				t.Fatalf("期望打到厂商默认端点 1 次，实得 %d 次", len(hdrs)-before)
			}
			last := len(hdrs) - 1
			want := "Bearer " + p1ModelsStoredKey
			if tc.hdr == "x-api-key" {
				want = p1ModelsStoredKey
			}
			if got := hdrs[last].Get(tc.hdr); got != want {
				t.Fatalf("默认端点未收到已存 key: %s=%q, want %q", tc.hdr, got, want)
			}
			if hosts[last] != tc.wantHost || paths[last] != tc.wantPath {
				t.Fatalf("实际出网 %s%s，期望 %s%s", hosts[last], paths[last], tc.wantHost, tc.wantPath)
			}
		})
	}
}

// P1-7 fail-closed 与 testLLM 同款 ConfigFrom 归一化：已绑定端点允许剥后缀复用；
// 请求方自定义/未绑定端点绝不外带已存 key。
func TestLLMPModelsP1FailClosedAndNormalizedEndpoints(t *testing.T) {
	pg := p1ModelsSetup(t)
	cap := &p1ModelsCapture{}
	s := &Server{m: &Manager{dir: t.TempDir(), pg: pg}}

	var storedHits atomic.Int32
	stored := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storedHits.Add(1)
		cap.add(r)
		if r.Header.Get("Authorization") != "Bearer "+p1ModelsStoredKey &&
			r.Header.Get("x-api-key") != p1ModelsStoredKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"bad key"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"stored-model"}]}`)
	}))
	defer stored.Close()

	custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.add(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"custom-model"}]}`)
	}))
	defer custom.Close()

	proxyURL, proxyHits := p1ModelsRecordingProxy(t, cap)
	emptyBasePID := p1ModelsSeedProfile(t, pg, "openai", "", "", p1ModelsStoredKey)
	boundPID := p1ModelsSeedProfile(t, pg, "openai", stored.URL+"/v1", "", p1ModelsStoredKey)
	anthropicPID := p1ModelsSeedProfile(t, pg, "anthropic", stored.URL, "", p1ModelsStoredKey)

	// ① 空 base_url profile + 请求方自定义 base_url：绝不复用已存 key。
	before := cap.count()
	out := p1ModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": custom.URL + "/v1", "profile_id": emptyBasePID,
	})
	if out.OK || out.Error != p1ModelsNoKeyErrMsg {
		t.Fatalf("自定义 base_url 必须返回固定文案 %q: %+v", p1ModelsNoKeyErrMsg, out)
	}
	if cap.count() != before {
		t.Fatalf("自定义 base_url 不得发出任何请求，实得 %d 次", cap.count()-before)
	}

	// ② 空 base_url profile + 请求方自定义 proxy：绝不把 key 交给任意代理。
	before = cap.count()
	out = p1ModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": "", "proxy": proxyURL, "profile_id": emptyBasePID,
	})
	if out.OK || out.Error != p1ModelsNoKeyErrMsg {
		t.Fatalf("自定义 proxy 必须返回固定文案 %q: %+v", p1ModelsNoKeyErrMsg, out)
	}
	if proxyHits.Load() != 0 || cap.count() != before {
		t.Fatalf("自定义 proxy 不得命中，实得 proxy=%d cap=%d", proxyHits.Load(), cap.count()-before)
	}

	// ③ 已绑定 profile + 请求方另指 base_url/proxy：绝不外带已存 key。
	before = cap.count()
	out = p1ModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": custom.URL + "/v1", "proxy": proxyURL, "profile_id": boundPID,
	})
	if out.OK || out.Error != p1ModelsNoKeyErrMsg {
		t.Fatalf("未绑定端点+代理必须返回固定文案 %q: %+v", p1ModelsNoKeyErrMsg, out)
	}
	if proxyHits.Load() != 0 || cap.count() != before {
		t.Fatalf("未绑定端点+代理不得命中，实得 proxy=%d cap=%d", proxyHits.Load(), cap.count()-before)
	}

	// ④ 与已存绑定同源（仅差 /chat/completions 或尾斜杠）：与 testLLM 同款归一化后复用成功。
	for _, tc := range []struct {
		name, provider, base string
		pid                  int64
	}{
		{"openai completions suffix", "openai", stored.URL + "/v1/chat/completions", boundPID},
		{"openai trailing slash", "openai", stored.URL + "/v1/", boundPID},
		{"anthropic messages suffix", "anthropic", stored.URL + "/v1/messages", anthropicPID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := p1ModelsCall(t, s, map[string]any{
				"provider": tc.provider, "base_url": tc.base, "profile_id": tc.pid,
			})
			if !out.OK || len(out.Models) != 1 || out.Models[0] != "stored-model" {
				t.Fatalf("归一化后同源端点应复用已存 key: %+v", out)
			}
		})
	}
	if storedHits.Load() != 3 {
		t.Fatalf("已存端点应被访问 3 次，实际 %d", storedHits.Load())
	}
}

// 空/空白已存 key、不存在的 profile、空表单 key：一律固定文案，不发请求。
func TestLLMPModelsP1InvalidOrEmptyKeyFixedMessage(t *testing.T) {
	pg := p1ModelsSetup(t)
	p1ModelsTrustMITM(t)
	cap := &p1ModelsCapture{}
	mitm := p1ModelsMITMProxy(t, cap, "should-not-appear")
	s := &Server{m: &Manager{dir: t.TempDir(), pg: pg}}

	emptyPID := p1ModelsSeedProfile(t, pg, "openai", "", mitm, "")
	blankPID := p1ModelsSeedProfile(t, pg, "openai", "", mitm, "   ")
	goodPID := p1ModelsSeedProfile(t, pg, "openai", "", mitm, p1ModelsStoredKey)

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"empty stored key", map[string]any{"provider": "openai", "base_url": "", "proxy": mitm, "profile_id": emptyPID}},
		{"blank stored key", map[string]any{"provider": "openai", "base_url": "", "proxy": mitm, "profile_id": blankPID}},
		{"unknown profile", map[string]any{"provider": "openai", "base_url": "", "proxy": mitm, "profile_id": 999999999}},
		{"no key at all", map[string]any{"provider": "openai", "base_url": "", "proxy": mitm}},
		{"blank form key", map[string]any{"provider": "openai", "base_url": "", "proxy": mitm, "api_key": "  "}},
		{"blank form key with empty profile", map[string]any{"provider": "openai", "base_url": "", "proxy": mitm, "api_key": "  ", "profile_id": emptyPID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := cap.count()
			out := p1ModelsCall(t, s, tc.body)
			if out.OK || out.Error != p1ModelsNoKeyErrMsg {
				t.Fatalf("非法/空 key 必须返回固定文案 %q: %+v", p1ModelsNoKeyErrMsg, out)
			}
			if cap.count() != before {
				t.Fatalf("无有效 key 时不得发出任何请求，实得 %d 次", cap.count()-before)
			}
		})
	}

	// 空白表单 key 应等同空 key（与 /api/llm/test 一致：空表单 + 同 profile 复用已存 key）。
	out := p1ModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": "", "proxy": mitm, "api_key": "  ", "profile_id": goodPID,
	})
	if !out.OK || len(out.Models) != 1 || out.Models[0] != "should-not-appear" {
		t.Fatalf("空白表单 key 应与空 key 同等复用已存 key: %+v", out)
	}
}
