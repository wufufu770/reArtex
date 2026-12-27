package server

// W1B-MODELS：/api/llm/models 的凭据外带、SSRF 与错误回显回归。
//
// 断言来源：替换后审查报告 §2 P1-7 —— 空 api_key+profile_id 不得把已存 key
// 带到自定义 base_url/proxy；出网必须过 netguard/重定向守卫；响应与错误正文
// 不得回显 api_key 查询串、userinfo 或上游原文。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/db"
)

type w1bModelsResp struct {
	OK     bool     `json:"ok"`
	Models []string `json:"models"`
	Error  string   `json:"error"`
}

func w1bModelsCall(t *testing.T, s *Server, body map[string]any) w1bModelsResp {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/llm/models", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.pgListModels(rec, req)
	var out w1bModelsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %q (%v)", rec.Body.String(), err)
	}
	return out
}

// w1bProxyServer 是一个最简 HTTP 代理：按 absolute-form 请求行转发（或按 handler
// 直接回应），用于钉住「代理路径目标预检」且避免测试进程真的出网。
func w1bProxyServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if handler != nil {
			handler(w, r)
			return
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, r.RequestURI, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		outReq.Header = r.Header.Clone()
		outReq.Header.Del("Proxy-Authorization")
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, err.Error())
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const w1bStoredKey = "sk-STORED-SECRET-KEY-9876"

func w1bSeedProfile(t *testing.T, pg *db.DB, baseURL, proxy string) *int64 {
	t.Helper()
	id, err := pg.SaveProfile(&db.LLMProfile{
		Name:    fmt.Sprintf("w1b-models-%d", atomic.AddInt64(&w1bProfileSeq, 1)),
		Format:  "openai",
		Model:   "m-stored",
		BaseURL: baseURL,
		Proxy:   proxy,
		APIKey:  w1bStoredKey,
	})
	if err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	return &id
}

var w1bProfileSeq int64

// TestMain 写入的临时主密钥是 32 个 hex 字符（base64 解出 24 字节）；
// 这里给需要加密落库 key 的用例配一把标准 32 字节（64 hex）主密钥。
func w1bSetMasterKey(t *testing.T) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(p, []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}

// 空 api_key + 自定义 base_url / proxy：绝不外带 profile 已存 key。
func TestW1BModelsNoStoredKeyExfiltration(t *testing.T) {
	w1bSetMasterKey(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	var customAuth atomic.Value
	custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"custom-model"}]}`)
	}))
	defer custom.Close()

	var storedHits atomic.Int32
	stored := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storedHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+w1bStoredKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"stored-model"}]}`)
	}))
	defer stored.Close()

	pg := cveTestPG(t)
	pid := w1bSeedProfile(t, pg, stored.URL+"/v1", "")
	s := &Server{m: &Manager{dir: t.TempDir(), pg: pg}}

	// 自定义 base_url + profile_id + 空 key ⇒ 拒绝且不到自定义端点。
	out := w1bModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": custom.URL + "/v1", "profile_id": *pid,
	})
	if out.OK || !strings.Contains(out.Error, "API Key") {
		t.Fatalf("自定义 base_url 空 key 必须拒绝: %+v", out)
	}
	if got := customAuth.Load(); got != nil {
		t.Fatalf("不得向自定义端点发出任何请求，实际收到 Authorization=%v", got)
	}

	// 自定义 proxy + 空 key ⇒ 同样不得外带已存 key。
	proxySrv, proxyHits := w1bProxyServer(t, nil)
	out = w1bModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": custom.URL + "/v1", "proxy": proxySrv.URL, "profile_id": *pid,
	})
	if out.OK || !strings.Contains(out.Error, "API Key") {
		t.Fatalf("自定义 proxy 空 key 必须拒绝: %+v", out)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("自定义 proxy 空 key 不得发出请求，实际 %d 次", proxyHits.Load())
	}

	// 合法 UI 路径：base_url/proxy 与已存 profile 一致 ⇒ 允许用已存 key。
	out = w1bModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": stored.URL + "/v1", "profile_id": *pid,
	})
	if !out.OK || len(out.Models) != 1 || out.Models[0] != "stored-model" {
		t.Fatalf("与已存配置一致的合法请求不应回归: %+v", out)
	}
	if storedHits.Load() != 1 {
		t.Fatalf("已存端点应被访问 1 次，实际 %d", storedHits.Load())
	}
}

// ?api_key= / userinfo / 上游正文片段都不得进入响应或错误。
func TestW1BModelsRedactsCredentialsInErrors(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	const (
		bearerSecret = "sk-BEARER-SECRET-4321"
		querySecret  = "QUERY_API_KEY_SECRET"
		bodySecret   = "BODY_ECHO_SECRET"
		userPass     = "PROXYUSERPASS"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, fmt.Sprintf(
			`{"error":"bad key http://u:BODYPASS@127.0.0.1:1/v1/models?api_key=%s"}`, bodySecret))
	}))
	defer upstream.Close()

	proxySrv, _ := w1bProxyServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, fmt.Sprintf(
			"upstream %s failed, echo http://pu:%s@proxy.local:8080/?api_key=%s",
			r.RequestURI, userPass, querySecret))
	})

	s := &Server{m: &Manager{dir: t.TempDir(), pg: cveTestPG(t)}}
	base := strings.Replace(upstream.URL, "http://", "http://requser:REQUSERPASS@", 1) + "/v1?api_key=" + querySecret

	for _, tc := range []struct {
		name, proxy, base string
	}{
		{name: "direct", base: base},
		{name: "proxy", base: base, proxy: "http://pu:" + userPass + "@" + strings.TrimPrefix(proxySrv.URL, "http://")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := w1bModelsCall(t, s, map[string]any{
				"provider": "openai", "base_url": tc.base, "api_key": bearerSecret, "proxy": tc.proxy,
			})
			if out.OK || out.Error == "" {
				t.Fatalf("上游 401/502 应返回 ok=false 与脱敏 error: %+v", out)
			}
			for _, secret := range []string{bearerSecret, querySecret, bodySecret, userPass, "REQUSERPASS", "BODYPASS", "api_key="} {
				if strings.Contains(out.Error, secret) || strings.Contains(string(w1bMustJSON(out)), secret) {
					t.Fatalf("错误回显泄露凭据 %q: %s", secret, out.Error)
				}
			}
		})
	}
}

func w1bMustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// 受限段目标在直连/代理两路径均被拒；跨主机重定向被拒。
func TestW1BModelsRestrictedEgressAndRedirect(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	s := &Server{m: &Manager{dir: t.TempDir(), pg: cveTestPG(t)}}
	proxySrv, proxyHits := w1bProxyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"should-not-appear"}]}`)
	})

	// 恒拒链路本地（云元数据）：直连与代理都必须拒绝，代理零命中。
	for _, proxy := range []string{"", proxySrv.URL} {
		out := w1bModelsCall(t, s, map[string]any{
			"provider": "openai", "base_url": "http://169.254.169.254/v1",
			"api_key": "sk-egress-probe", "proxy": proxy,
		})
		if out.OK || !strings.Contains(out.Error, "受限") {
			t.Fatalf("proxy=%q 链路本地目标必须被拒: %+v", proxy, out)
		}
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("受限目标不得抵达代理，实际 %d 次", proxyHits.Load())
	}

	// 环回逃生口关闭时，localhost 也必须被拒（直连与代理两路径）。
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	for _, proxy := range []string{"", proxySrv.URL} {
		out := w1bModelsCall(t, s, map[string]any{
			"provider": "openai", "base_url": "http://localhost:1/v1",
			"api_key": "sk-egress-probe", "proxy": proxy,
		})
		if out.OK || (!strings.Contains(out.Error, "拒绝") && !strings.Contains(out.Error, "被拒")) {
			t.Fatalf("proxy=%q localhost 必须被拒: %+v", proxy, out)
		}
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("受限目标不得抵达代理，实际 %d 次", proxyHits.Load())
	}

	// 跨主机重定向：直连路径。
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	var redirectTargetHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		_, _ = io.WriteString(w, `{"data":[{"id":"redirected"}]}`)
	}))
	defer redirectTarget.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/v1/models", http.StatusFound)
	}))
	defer src.Close()
	out := w1bModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": src.URL + "/v1", "api_key": "sk-redirect-probe",
	})
	if out.OK || !strings.Contains(out.Error, "跨主机重定向") {
		t.Fatalf("直连跨主机重定向必须被拒: %+v", out)
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("跨主机重定向目标不得被访问，实际 %d 次", redirectTargetHits.Load())
	}

	// 跨主机重定向：代理路径（代理回 302 指向另一个主机）。
	redirProxy, _ := w1bProxyServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", redirectTarget.URL+"/v1/models")
		w.WriteHeader(http.StatusFound)
	})
	out = w1bModelsCall(t, s, map[string]any{
		"provider": "openai", "base_url": "http://public.example/v1",
		"api_key": "sk-redirect-probe", "proxy": redirProxy.URL,
	})
	if out.OK || !strings.Contains(out.Error, "跨主机重定向") {
		t.Fatalf("代理跨主机重定向必须被拒: %+v", out)
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("跨主机重定向目标不得被访问，实际 %d 次", redirectTargetHits.Load())
	}
}
