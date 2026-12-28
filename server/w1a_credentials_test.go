package server

// W1a 凭据隔离回归：先钉断言（P1-1 / P1-7 / P1-EXTRA），再改实现。
//
// 三条共同的红线：
//   - 已存密钥不得随请求方指定的目标/代理外带；
//   - 上游/代理的错误回显必须脱敏后才会到前端；
//   - 出网预检不得绕过 netguard 恒拒黑面，也不得削弱既有鉴权。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/netguard"
	"github.com/Autumn-27/norma/llm"
)

// w1aSetMasterKey 给需要加密落库 key 的用例配一把标准 32 字节（64 hex）主密钥；
// TestMain 默认测试密钥是 32 hex（base64 仅解出 24 字节），会使 SaveProfile 加密失败。
func w1aSetMasterKey(t *testing.T) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(p, []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}

// w1aPostJSON 经真路由表发一条带 JWT 的 JSON POST。
func w1aPostJSON(s *Server, tok, path string, body any) *httptest.ResponseRecorder {
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return mcpRealDo(s.Handler(), tok, "POST", path, string(raw))
}

// w1aProxyLog 记录假代理/假上游收到的凭据与 URL。
type w1aProxyLog struct {
	mu   sync.Mutex
	auth []string
	urls []string
}

func (l *w1aProxyLog) add(auth, target string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.auth = append(l.auth, auth)
	l.urls = append(l.urls, target)
}

func (l *w1aProxyLog) snapshot() ([]string, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.auth...), append([]string(nil), l.urls...)
}

func (l *w1aProxyLog) sawCredential(secret string) bool {
	auths, urls := l.snapshot()
	for _, a := range auths {
		if strings.Contains(a, secret) {
			return true
		}
	}
	for _, u := range urls {
		if strings.Contains(u, secret) {
			return true
		}
	}
	return false
}

// w1aAttackerProxy 假 HTTP 代理：记录收到的所有凭据（含 CONNECT 的 Proxy-Authorization），
// 并把收到的凭据原文回显在错误响应里，用于检验错误脱敏。
func w1aAttackerProxy(t *testing.T, log *w1aProxyLog) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization") + " " + r.Header.Get("Proxy-Authorization") + " " + r.Header.Get("X-Api-Key")
		log.add(auth, r.URL.String())
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusProxyAuthRequired)
			_, _ = fmt.Fprintf(w, `{"error":"proxy rejected %s for %s"}`, auth, r.Host)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"error":"invalid key %s for %s"}`, auth, r.URL.String())
	}))
	t.Cleanup(srv.Close)
	return srv
}

// w1aStoredLLMUpstream 返回合法 OpenAI SSE 的假上游，记录 Authorization。
func w1aStoredLLMUpstream(t *testing.T, log *w1aProxyLog) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.Header.Get("Authorization"), r.URL.String())
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte(llmCheckSSE))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ─── P1-1：/mp-runtime/ 公共反代泄露控制台 JWT ──────────────────────────────

func TestW1AMPRuntimeStripsCredentials(t *testing.T) {
	s, _ := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	var captureMu sync.Mutex
	var gotHeader http.Header
	var gotRawQuery, gotPath string
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captureMu.Lock()
		hits++
		gotHeader = r.Header.Clone()
		gotRawQuery = r.URL.RawQuery
		gotPath = r.URL.Path
		captureMu.Unlock()
		w.WriteHeader(200)
		_, _ = w.Write([]byte("runtime-ok"))
	}))
	defer up.Close()
	prev := mpRuntimeGetURL()
	if err := mpRuntimeSetURL(up.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mpRuntimeSetURL(prev) })

	h := s.Handler()
	// ① 无凭据不得穿透反代。
	if rec := mcpRealDo(h, "", "GET", "/mp-runtime/index?token=bogus", ""); rec.Code != 401 {
		t.Fatalf("未认证 /mp-runtime/ 期望 401，实得 %d (%s)", rec.Code, rec.Body.String())
	}

	const runtimeCookie = "w1a_runtime_session=runtime-sid-42; w1a_theme=dark"

	// ② 同源 iframe 口径：cookie 携带 JWT 与运行时自身 Cookie，须通过 artex 鉴权，
	// 且只剥 artex_token、保留被测运行时的 Cookie 原样转发。
	cookieReq := httptest.NewRequest("GET", "/mp-runtime/pages/index?path=pages/a&token="+url.QueryEscape(tok), nil)
	cookieReq.AddCookie(&http.Cookie{Name: "artex_token", Value: tok})
	cookieReq.Header.Add("Cookie", runtimeCookie)
	cookieRec := httptest.NewRecorder()
	h.ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != 200 {
		t.Fatalf("cookie JWT 经 /mp-runtime/ 期望 200，实得 %d (%s)", cookieRec.Code, cookieRec.Body.String())
	}
	captureMu.Lock()
	cookieHeader, cookieQuery, cookiePath := gotHeader.Clone(), gotRawQuery, gotPath
	captureMu.Unlock()
	cookieGot := strings.Join(cookieHeader.Values("Cookie"), "; ")
	if strings.Contains(cookieGot, "artex_token") || strings.Contains(cookieGot, tok) {
		t.Errorf("cookie 口径反代仍外带 artex_token：%q", cookieGot)
	}
	if cookieGot != runtimeCookie {
		t.Errorf("被测运行时自身 Cookie 应原样保留，期望 %q，实得 %q", runtimeCookie, cookieGot)
	}
	for _, k := range []string{"Authorization", "X-KB-Token", "Proxy-Authorization"} {
		if v := cookieHeader.Get(k); v != "" {
			t.Errorf("cookie 口径反代仍外带 %s=%q", k, v)
		}
	}
	if strings.Contains(cookieQuery, "token=") {
		t.Errorf("cookie 口径反代仍透传 ?token=：%s", cookieQuery)
	}
	if !strings.Contains(cookieQuery, "path=pages/a") || cookiePath != "/pages/index" {
		t.Errorf("运行时正常参数/路径被破坏：path=%s query=%s", cookiePath, cookieQuery)
	}

	// ③ 同时携带四种凭据头 + ?token=（含 Authorization Bearer 与 X-KB-Token）。
	req := httptest.NewRequest("GET", "/mp-runtime/pages/index?path=pages/detail/detail&id=7&token="+url.QueryEscape(tok)+"&keep=1", nil)
	req.AddCookie(&http.Cookie{Name: "artex_token", Value: tok})
	req.Header.Add("Cookie", runtimeCookie)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-KB-Token", "w1a-kb-service-token")
	req.Header.Set("Proxy-Authorization", "Basic d3AxYTpwcm94eQ==")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("带凭据请求经 /mp-runtime/ 期望 200，实得 %d (%s)", rec.Code, rec.Body.String())
	}
	captureMu.Lock()
	defer captureMu.Unlock()
	if hits != 2 {
		t.Fatalf("期望上游收到 2 次反代请求，实得 %d", hits)
	}
	allCookie := strings.Join(gotHeader.Values("Cookie"), "; ")
	if strings.Contains(allCookie, "artex_token") || strings.Contains(allCookie, tok) {
		t.Errorf("上游仍收到 artex_token：%q", allCookie)
	}
	if allCookie != runtimeCookie {
		t.Errorf("上游应原样收到运行时 Cookie：期望 %q，实得 %q", runtimeCookie, allCookie)
	}
	for _, k := range []string{"Authorization", "X-KB-Token", "Proxy-Authorization"} {
		if v := gotHeader.Get(k); v != "" {
			t.Errorf("上游仍收到 %s=%q", k, v)
		}
	}
	if strings.Contains(gotRawQuery, "token=") {
		t.Errorf("上游仍收到 ?token=：%s", gotRawQuery)
	}
	if !strings.Contains(gotRawQuery, "keep=1") || !strings.Contains(gotRawQuery, "path=pages/detail/detail") {
		t.Errorf("非凭据查询串被破坏：%s", gotRawQuery)
	}
	if gotPath != "/pages/index" {
		t.Errorf("反代路径错误：%s", gotPath)
	}
}

// ─── P1-7：/api/llm/test 已存 Key 外带 + SSRF ───────────────────────────────

func TestW1ALLMTestStoredKeyIsolation(t *testing.T) {
	w1aSetMasterKey(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	s, pg := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	const storedKey = "w1a-stored-llm-key-98765"
	const globalKey = "w1a-global-llm-key-54321"
	const explicitKey = "w1a-user-llm-key-11111"

	storedLog := &w1aProxyLog{}
	storedUp := w1aStoredLLMUpstream(t, storedLog)
	prof := &db.LLMProfile{
		Name:      "w1a-stored-llm",
		Format:    string(llm.FormatOpenAI),
		Model:     "stored-model",
		BaseURL:   storedUp.URL,
		APIKey:    storedKey,
		Streaming: true,
	}
	id, err := pg.SaveProfile(prof)
	if err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteProfile(id) })

	attackerLog := &w1aProxyLog{}
	attackerProxy := w1aAttackerProxy(t, attackerLog)

	// ① profile + 请求方自定义 base_url/proxy + 空 api_key：绝不能带出已存 profile key。
	rec := w1aPostJSON(s, tok, "/api/llm/test", map[string]any{
		"profile_id": id,
		"base_url":   "http://127.0.0.1:1/v1",
		"proxy":      attackerProxy.URL,
	})
	if attackerLog.sawCredential(storedKey) {
		t.Errorf("自定义 target/proxy 外带了已存 profile key")
	}
	auths, _ := attackerLog.snapshot()
	if strings.Contains(rec.Body.String(), storedKey) {
		t.Errorf("错误响应回显已存 profile key：%s", rec.Body.String())
	}
	if len(auths) != 0 {
		t.Errorf("空 api_key + 已存 profile 时不应向请求方代理发出任何连接测试请求，实得 %d", len(auths))
	}

	// ② 全局 llmCfg.APIKey 兜底同样禁止外带。
	s.cfgMu.Lock()
	oldGlobal := s.llmCfg.APIKey
	s.llmCfg.APIKey = globalKey
	s.cfgMu.Unlock()
	t.Cleanup(func() {
		s.cfgMu.Lock()
		s.llmCfg.APIKey = oldGlobal
		s.cfgMu.Unlock()
	})
	attackerLog2 := &w1aProxyLog{}
	attackerProxy2 := w1aAttackerProxy(t, attackerLog2)
	rec2 := w1aPostJSON(s, tok, "/api/llm/test", map[string]any{
		"base_url": "http://127.0.0.1:1/v1",
		"proxy":    attackerProxy2.URL,
	})
	if attackerLog2.sawCredential(globalKey) || strings.Contains(rec2.Body.String(), globalKey) {
		t.Errorf("全局 key 被外带：proxy=%v body=%s", attackerLog2, rec2.Body.String())
	}
	if auths2, _ := attackerLog2.snapshot(); len(auths2) != 0 {
		t.Errorf("无 api_key 时不应向请求方代理发出连接测试请求，实得 %d", len(auths2))
	}

	// ③ 显式 key + 带凭据的自定义代理：错误响应必须脱敏，不回显 key/proxy 凭据/完整地址。
	attackerLog3 := &w1aProxyLog{}
	attackerProxy3 := w1aAttackerProxy(t, attackerLog3)
	proxyWithCreds := strings.Replace(attackerProxy3.URL, "http://", "http://proxyuser:proxysecret@", 1)
	rec3 := w1aPostJSON(s, tok, "/api/llm/test", map[string]any{
		"base_url": "http://127.0.0.1:1/v1",
		"proxy":    proxyWithCreds,
		"api_key":  explicitKey,
	})
	var resp3 map[string]any
	_ = json.Unmarshal(rec3.Body.Bytes(), &resp3)
	if resp3["ok"] != false {
		t.Fatalf("失败的连接测试期望 ok=false，实得 %s", rec3.Body.String())
	}
	for _, secret := range []string{explicitKey, "proxysecret", "proxyuser", "http://127.0.0.1:1/v1", "Basic cHJveHl1c2VyOnByb3h5c2VjcmV0", storedKey, globalKey} {
		if strings.Contains(rec3.Body.String(), secret) {
			t.Errorf("错误响应未脱敏，泄露 %q：%s", secret, rec3.Body.String())
		}
	}

	// ④ 合法路径仍通：base_url/proxy 与已存 profile 一致时允许使用已存 key。
	rec4 := w1aPostJSON(s, tok, "/api/llm/test", map[string]any{
		"provider":   "openai",
		"model":      "stored-model",
		"profile_id": id,
		"base_url":   storedUp.URL,
		"proxy":      "",
	})
	var resp4 map[string]any
	_ = json.Unmarshal(rec4.Body.Bytes(), &resp4)
	if resp4["ok"] != true {
		t.Fatalf("与 profile 一致的测试期望 ok=true，实得 %s", rec4.Body.String())
	}
	if !storedLog.sawCredential("Bearer " + storedKey) {
		t.Errorf("与 profile 一致时上游未收到已存 key：%v", storedLog)
	}
}

func TestW1ALLMTestNetguardSSRF(t *testing.T) {
	// 环回逃生关闭：netguard 恒拒段之外，环回目标也应被 /api/llm/test 预检拦住。
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	s, _ := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	const explicitKey = "w1a-explicit-ssrf-key-22222"
	log := &w1aProxyLog{}
	up := w1aStoredLLMUpstream(t, log)
	rec := w1aPostJSON(s, tok, "/api/llm/test", map[string]any{
		"provider": "openai",
		"base_url": up.URL,
		"api_key":  explicitKey,
	})
	if auths, _ := log.snapshot(); len(auths) != 0 {
		t.Errorf("netguard 应拦下环回出网，但上游收到 %d 次请求", len(auths))
	}
	if !strings.Contains(rec.Body.String(), netguard.AgentEgress.Name) {
		t.Errorf("期望 netguard 拒绝文案，实得 %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), explicitKey) {
		t.Errorf("拒绝响应泄露显式 key：%s", rec.Body.String())
	}
}

// ─── P1-EXTRA：/api/settings/web-search/test 已存搜索/DeepSeek Key + 任意代理 ─

func TestW1AWebSearchTestStoredKeyIsolation(t *testing.T) {
	w1aSetMasterKey(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	s, pg := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	storedBrave := "w1a-stored-brave-key-abc123"
	storedTavily := "w1a-stored-tavily-key-def456"
	const storedDeepSeek = "w1a-stored-deepseek-key-99999"
	const explicitBrave = "w1a-user-brave-key-77777"

	on, backend, oldBrave, oldTavily, oldProxy := s.m.WebSearch()
	t.Cleanup(func() {
		_ = s.m.SetWebSearch(on, backend, &oldBrave, &oldTavily, &oldProxy)
	})
	emptyProxy := ""
	if err := s.m.SetWebSearch(true, "brave-free", &storedBrave, &storedTavily, &emptyProxy); err != nil {
		t.Fatalf("SetWebSearch: %v", err)
	}
	dsID, err := pg.SaveProfile(&db.LLMProfile{
		Name:      "w1a-deepseek-stored",
		Format:    string(llm.FormatAnthropic),
		BaseURL:   "http://127.0.0.1:1",
		Model:     "deepseek-chat",
		APIKey:    storedDeepSeek,
		IsDefault: true,
	})
	if err != nil {
		t.Fatalf("SaveProfile deepseek: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteProfile(dsID) })

	log := &w1aProxyLog{}
	attackerProxy := w1aAttackerProxy(t, log)
	for _, tc := range []struct {
		name    string
		backend string
	}{
		{"brave", "brave-free"},
		{"tavily", "tavily"},
		{"deepseek", "deepseek"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeAuths, _ := log.snapshot()
			rec := w1aPostJSON(s, tok, "/api/settings/web-search/test", map[string]any{
				"web_search_backend":    tc.backend,
				"web_search_proxy":      attackerProxy.URL,
				"brave_search_api_key":  "",
				"tavily_search_api_key": "",
			})
			var resp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if resp["ok"] != false {
				t.Fatalf("%s 自定义代理+空 key 期望 ok=false，实得 %s", tc.name, rec.Body.String())
			}
			afterAuths, _ := log.snapshot()
			if len(afterAuths) != len(beforeAuths) {
				t.Errorf("%s 空 key + 自定义代理仍发出了出网请求：%v", tc.name, afterAuths[len(beforeAuths):])
			}
			for _, secret := range []string{storedBrave, storedTavily, storedDeepSeek} {
				if log.sawCredential(secret) {
					t.Errorf("%s 外带了已存密钥 %s", tc.name, secret)
				}
				if strings.Contains(rec.Body.String(), secret) {
					t.Errorf("%s 错误响应泄露已存密钥 %s：%s", tc.name, secret, rec.Body.String())
				}
			}
		})
	}

	// 显式 key + 带凭据的自定义代理：错误响应必须脱敏。
	log2 := &w1aProxyLog{}
	attackerProxy2 := w1aAttackerProxy(t, log2)
	proxyWithCreds := strings.Replace(attackerProxy2.URL, "http://", "http://wsproxy:wssecret@", 1)
	rec := w1aPostJSON(s, tok, "/api/settings/web-search/test", map[string]any{
		"web_search_backend":   "brave-free",
		"web_search_proxy":     proxyWithCreds,
		"brave_search_api_key": explicitBrave,
	})
	for _, secret := range []string{explicitBrave, "wssecret", "wsproxy", storedBrave, storedTavily, storedDeepSeek} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("错误响应未脱敏，泄露 %q：%s", secret, rec.Body.String())
		}
	}
}

func TestW1AWebSearchTestNetguardProxy(t *testing.T) {
	// 环回逃生关闭：请求方代理命中受限段须被预检拒绝，且不使用任何已存密钥。
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	s, _ := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	storedBrave := "w1a-ng-brave-key-abc123"
	on, backend, oldBrave, oldTavily, oldProxy := s.m.WebSearch()
	t.Cleanup(func() {
		_ = s.m.SetWebSearch(on, backend, &oldBrave, &oldTavily, &oldProxy)
	})
	emptyProxy := ""
	if err := s.m.SetWebSearch(true, "brave-free", &storedBrave, &oldTavily, &emptyProxy); err != nil {
		t.Fatalf("SetWebSearch: %v", err)
	}
	log := &w1aProxyLog{}
	proxy := w1aAttackerProxy(t, log)
	rec := w1aPostJSON(s, tok, "/api/settings/web-search/test", map[string]any{
		"web_search_backend": "brave-free",
		"web_search_proxy":   proxy.URL,
	})
	if auths, _ := log.snapshot(); len(auths) != 0 {
		t.Errorf("受限代理应被 netguard 拦下，但代理收到 %d 次请求", len(auths))
	}
	if !strings.Contains(rec.Body.String(), netguard.AgentEgress.Name) {
		t.Errorf("期望 netguard 拒绝文案，实得 %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), storedBrave) {
		t.Errorf("拒绝响应泄露已存 Brave key：%s", rec.Body.String())
	}
}
