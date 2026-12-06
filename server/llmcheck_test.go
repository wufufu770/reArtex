package server

// K-06（0.15.232）/api/llm/check 分诊与预设路由的测试。
//
// 全部走真路由表（taskHallTestServer → s.Handler()），上游用 httptest 假端点：
// ok 案例回真实的 OpenAI 流式补全（agent.TestConnection 走的就是这条流式路径，
// ConfigFrom 默认 Stream=true），失败案例回各家真实网关的错误形态。探测目标一律
// 把 base_url 指到假端点——预设里的默认 base_url 是真实外网地址，测试绝不外呼。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/llmregistry"
)

// llmCheckSSE 一次最小但真实的 OpenAI 流式补全：一个正文块 + finish_reason=stop + [DONE]。
const llmCheckSSE = "data: {\"id\":\"k06\",\"object\":\"chat.completion.chunk\",\"model\":\"fake\"," +
	"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"}}]}\n\n" +
	"data: {\"id\":\"k06\",\"object\":\"chat.completion.chunk\",\"model\":\"fake\"," +
	"\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]," +
	"\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
	"data: [DONE]\n\n"

// llmUpstream 是假上游：SSE 为空 = 不回流（走 statusBody 路径）；记录收到的
// Authorization 头与请求体里的 model，供「不回落」断言。
type llmUpstream struct {
	srv      *httptest.Server
	code     int
	body     string
	sse      string
	dropConn bool // 直接断开连接（模拟上游崩了）
	sawAuth  atomic.Value
	sawModel atomic.Value
	sawReqs  atomic.Int32
}

func newLLMUpstream(t *testing.T, code int, body, sse string, drop bool) *llmUpstream {
	t.Helper()
	u := &llmUpstream{code: code, body: body, sse: sse, dropConn: drop}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.sawReqs.Add(1)
		u.sawAuth.Store(r.Header.Get("Authorization"))
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err == nil {
			if s, _ := m["model"].(string); s != "" {
				u.sawModel.Store(s)
			}
		}
		if u.dropConn {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijack 不可用")
				return
			}
			c, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = c.Close()
			return
		}
		if u.sse != "" {
			w.Header().Set("content-type", "text/event-stream")
			_, _ = w.Write([]byte(u.sse))
			return
		}
		w.WriteHeader(u.code)
		_, _ = w.Write([]byte(u.body))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func llmCheckToken(t *testing.T, s *Server) string {
	t.Helper()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	return tok
}

// llmCheckPost 经真路由表发一次 /check（带令牌），回 HTTP 码与分诊结果。
func llmCheckPost(t *testing.T, h http.Handler, tok string, body string) (int, llmCheckResult) {
	t.Helper()
	rec := mcpRealDo(h, tok, "POST", "/api/llm/check", body)
	var res llmCheckResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	return rec.Code, res
}

func llmCheckBody(vendor, model, baseURL, format, key string) string {
	b := map[string]string{"vendor": vendor, "model": model, "base_url": baseURL, "format": format, "api_key": key}
	if b["vendor"] == "" && b["format"] == "" {
		delete(b, "vendor")
		delete(b, "format")
	}
	if b["model"] == "" {
		delete(b, "model")
	}
	if b["base_url"] == "" {
		delete(b, "base_url")
	}
	raw, _ := json.Marshal(b)
	return string(raw)
}

// 分诊主表：真路由 + 假上游，逐类断言结论。
func TestLLMCheckTriage(t *testing.T) {
	s, _ := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	t.Run("ok", func(t *testing.T) {
		u := newLLMUpstream(t, 0, "", llmCheckSSE, false)
		code, res := llmCheckPost(t, h, tok, llmCheckBody("custom-gw", "fake-model", u.srv.URL, "openai", "k06-ok-key-1234"))
		if code != 200 || res.Status != llmCheckOK {
			t.Fatalf("code=%d status=%q detail=%q", code, res.Status, res.Detail)
		}
		if !strings.Contains(res.Detail, "OK") {
			t.Fatalf("ok 的 detail 应含模型回复: %q", res.Detail)
		}
		if res.LatencyMs < 0 {
			t.Fatalf("latency=%d", res.LatencyMs)
		}
		if res.ModelMeta == nil || res.ModelMeta.Model != "fake-model" {
			t.Fatalf("结果应带模型元数据: %+v", res.ModelMeta)
		}
		if got := u.sawModel.Load(); got != "fake-model" {
			t.Fatalf("上游应收到请求的模型名: %v", got)
		}
	})

	cases := []struct {
		name      string
		code      int
		body      string
		want      string
		detailHas string // detail 应包含的片段（无则不查）
	}{
		{"401 → auth", 401, `{"error":{"message":"Invalid API key provided: k06-key-ABC123","code":"invalid_api_key"}}`, llmCheckAuth, "401"},
		{"404 model_not_found → model", 404, `{"error":{"code":"model_not_found","message":"The model 'fake-model' does not exist"}}`, llmCheckModel, "模型不存在"},
		{"400 Model Not Exist（DeepSeek 形态）→ model", 400, `{"error":{"message":"Model Not Exist"}}`, llmCheckModel, ""},
		{"403 + 模型文案 → model", 403, `{"error":{"message":"模型不存在或无权限访问"}}`, llmCheckModel, "403"},
		{"403 纯权限 → auth", 403, `{"error":{"message":"permission denied for this resource"}}`, llmCheckAuth, ""},
		{"402 → quota", 402, `{"error":{"message":"Insufficient Balance"}}`, llmCheckQuota, "402"},
		{"欠费文案 → quota", 400, `{"error":{"message":"此 API Key 已欠费，请充值后重试"}}`, llmCheckQuota, ""},
		{"上游断连 → error", 0, "", llmCheckError, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := newLLMUpstream(t, tc.code, tc.body, "", tc.code == 0)
			code, res := llmCheckPost(t, h, tok, llmCheckBody("custom-gw", "fake-model", u.srv.URL, "openai", "k06-key-ABC123"))
			if code != 200 || res.Status != tc.want {
				t.Fatalf("code=%d status=%q (want %s) detail=%q", code, res.Status, tc.want, res.Detail)
			}
			if tc.detailHas != "" && !strings.Contains(res.Detail, tc.detailHas) {
				t.Fatalf("detail 应含 %q: %q", tc.detailHas, res.Detail)
			}
			// detail 一律不得含 key 明文（脱敏在分诊之前做）。
			if strings.Contains(res.Detail, "k06-key-ABC123") {
				t.Fatalf("detail 泄漏了 key 明文: %q", res.Detail)
			}
			// 预设外厂商也查思考注册表兜底：这里 fake-model 两处都不认识 → unknown。
			if res.ModelMeta == nil || !res.ModelMeta.ReasoningUnknown {
				t.Fatalf("认不出的模型应保持 reasoning_unknown: %+v", res.ModelMeta)
			}
		})
	}
}

// /check 只用请求带来的 key：不回落已存 profile 的 key，也绝不外呼预设默认地址。
func TestLLMCheckNoKeyFallback(t *testing.T) {
	s, _ := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	// 先存一份带 key 的 profile（既有口径：不带 require_cipher，无主密钥时可明文落库）。
	saveBody := `{"name":"k06-fallback","provider":"openai","format":"openai","base_url":"http://127.0.0.1:9","model":"m","api_key":"k06-stored-secret-4567"}`
	if rec := mcpRealDo(h, tok, "POST", "/api/llm/profiles", saveBody); rec.Code >= 400 {
		t.Fatalf("预置 profile 失败: %d %s", rec.Code, rec.Body.String())
	}

	// 不带 key 的 /check 必须被 400 拒绝（而不是悄悄用已存的 key 去打任意 base_url）。
	u := newLLMUpstream(t, 0, "", llmCheckSSE, false)
	rec := mcpRealDo(h, tok, "POST", "/api/llm/check", llmCheckBody("custom-gw", "fake-model", u.srv.URL, "openai", ""))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "不回落") {
		t.Fatalf("缺 key 应 400 且点明不回落: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := u.sawReqs.Load(); n != 0 {
		t.Fatalf("缺 key 的 /check 不应触达上游: %d 次", n)
	}

	// 带**另一把** key 的 /check：上游收到的必须是请求里的那把。
	code, _ := llmCheckPost(t, h, tok, llmCheckBody("custom-gw", "fake-model", u.srv.URL, "openai", "k06-dummy-1234"))
	if code != 200 {
		t.Fatalf("code=%d", code)
	}
	if got, _ := u.sawAuth.Load().(string); got != "Bearer k06-dummy-1234" {
		t.Fatalf("上游应收到请求带的 key: %q", got)
	}
	if u.sawReqs.Load() != 1 {
		t.Fatalf("只应探测一次: %d", u.sawReqs.Load())
	}

	// 预设厂商同理：base_url 覆盖到假端点，key 只用请求带的。
	code, res := llmCheckPost(t, h, tok, llmCheckBody("deepseek", "", u.srv.URL, "", "k06-dummy-1234"))
	if code != 200 || res.Status != llmCheckOK {
		t.Fatalf("预设厂商 + 覆盖 base_url 应 ok: code=%d status=%s detail=%s", code, res.Status, res.Detail)
	}
	p, _ := llmregistry.PresetFor("deepseek")
	if got, _ := u.sawModel.Load().(string); got != p.DefaultModel {
		t.Fatalf("空模型应兜底到预设默认模型: %v", got)
	}
}

// 分诊与脱敏的纯函数表（快、确定性，不依赖网络）。
func TestLLMTriageErrorUnit(t *testing.T) {
	const key = "k06-unit-key-9999"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil → ok", nil, llmCheckOK},
		{"DNSError → dns", &net.DNSError{Err: "no such host", Name: "k06.invalid", IsNotFound: true}, llmCheckDNS},
		{"解析失败文案 → dns", errors.New("dial tcp: lookup k06.invalid: no such host"), llmCheckDNS},
		{"401 → auth", errors.New("post \"/chat/completions\": status 401: {\"error\":\"invalid api key\"}"), llmCheckAuth},
		{"403 模型文案 → model", errors.New(`post "/chat/completions": status 403: {"error":{"message":"The model 'x' does not exist"}}`), llmCheckModel},
		{"403 纯权限 → auth", errors.New(`post "/chat/completions": status 403: forbidden`), llmCheckAuth},
		{"404 模型不存在 → model", errors.New(`status 404: {"error":{"message":"Model Not Exist"}}`), llmCheckModel},
		{"402 → quota", errors.New(`status 402: insufficient balance`), llmCheckQuota},
		{"429 → quota", errors.New(`status 429: rate limit exceeded`), llmCheckQuota},
		{"欠费文案 → quota", errors.New("此 API Key 已欠费"), llmCheckQuota},
		{"500 → error", errors.New(`status 500: internal server error`), llmCheckError},
		{"连接拒绝 → error", errors.New(`dial tcp 127.0.0.1:1: connect: connection refused`), llmCheckError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, detail := llmTriageError(tc.err, key)
			if status != tc.want {
				t.Fatalf("status=%q want %q detail=%q", status, tc.want, detail)
			}
			if tc.err != nil && strings.Contains(detail, key) {
				t.Fatalf("detail 泄漏 key: %q", detail)
			}
		})
	}
	// 每条失败 detail 都带「探测失败/分类说明 + 原始错误」，且不空。
	if _, detail := llmTriageError(errors.New("boom"), key); detail == "" {
		t.Fatal("失败结论的 detail 不应为空")
	}
}

func TestLLMRedact(t *testing.T) {
	const key = "k06-redact-secret-7777"
	got := llmRedact("invalid key "+key+" at https://alice:pw123@proxy.example.com:8080", key)
	if strings.Contains(got, key) || strings.Contains(got, "alice:pw123") {
		t.Fatalf("打码失败: %q", got)
	}
	if !strings.Contains(got, "***@") || !strings.Contains(got, "***") {
		t.Fatalf("应有 *** 与 ***@: %q", got)
	}
	// 短 key（<4 字符）不替换，避免误伤；长文截到 600 字。
	if got := llmRedact("abc", "ab"); got != "abc" {
		t.Fatalf("短 key 不应替换: %q", got)
	}
	long := strings.Repeat("字", 700)
	if got := llmRedact(long, ""); len([]rune(got)) != 601 || !strings.HasSuffix(got, "…") {
		t.Fatalf("应截断到 600 字+省略号: %d", len([]rune(got)))
	}
}

// 解析矩阵：预设兜底 / 覆盖 / 自定义网关三态。
func TestLLMResolveTarget(t *testing.T) {
	// 预设厂商：空 base/model 用预设兜底，format 取预设。
	got, err := llmResolveTarget(" DeepSeek ", "  ", " ", "")
	if err != nil {
		t.Fatalf("预设厂商应解析成功: %v", err)
	}
	p, _ := llmregistry.PresetFor("deepseek")
	if got.vendor != p.Vendor || got.format != p.Format || got.baseURL != p.BaseURL || got.model != p.DefaultModel {
		t.Fatalf("预设兜底不符: %+v", got)
	}
	// 预设厂商 + 显式覆盖：保留请求值。
	got, err = llmResolveTarget("deepseek", "my-model", "http://127.0.0.1:1234/v1", "")
	if err != nil || got.baseURL != "http://127.0.0.1:1234/v1" || got.model != "my-model" || got.format != llmregistry.FormatOpenAI {
		t.Fatalf("覆盖不符: %+v err=%v", got, err)
	}
	// 未知厂商：format/base/model 都必须给。
	if _, err := llmResolveTarget("no-such", "m", "http://127.0.0.1:1", ""); err == nil || !strings.Contains(err.Error(), "format") {
		t.Fatalf("未知厂商缺 format 应被拒: %v", err)
	}
	if _, err := llmResolveTarget("no-such", "m", "", "openai"); err == nil {
		t.Fatal("未知厂商缺 base_url 应被拒")
	}
	if _, err := llmResolveTarget("no-such", "", "http://127.0.0.1:1", "openai"); err == nil {
		t.Fatal("未知厂商缺 model 应被拒")
	}
	if _, err := llmResolveTarget("no-such", "m", "notaurl", "openai"); err == nil {
		t.Fatal("非法 base_url 应被拒")
	}
	got, err = llmResolveTarget("no-such", "m", "http://127.0.0.1:1", " anthropic ")
	if err != nil || got.format != llmregistry.FormatAnthropic || got.vendor != "" {
		t.Fatalf("自定义网关应解析成功且 vendor 为空: %+v err=%v", got, err)
	}
}

// 预设/元数据两条只读端点 + 鉴权。
func TestLLMPresetRoutes(t *testing.T) {
	s, _ := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	rec := mcpRealDo(h, tok, "GET", "/api/llm/presets", "")
	if rec.Code != 200 {
		t.Fatalf("GET presets: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Count   int                        `json:"count"`
		Presets []llmregistry.VendorPreset `json:"presets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("解码: %v", err)
	}
	if list.Count != 32 || len(list.Presets) != 32 {
		t.Fatalf("应回 32 家: count=%d len=%d", list.Count, len(list.Presets))
	}

	// model-meta：厂商统一口径 / 逐模型文档口径 / 名称规则 / 思考注册表兜底 / 全 unknown。
	meta := func(q string) llmregistry.ModelMeta {
		t.Helper()
		rec := mcpRealDo(h, tok, "GET", "/api/llm/model-meta"+q, "")
		if rec.Code != 200 {
			t.Fatalf("GET model-meta%s: %d", q, rec.Code)
		}
		var m llmregistry.ModelMeta
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("解码: %v", err)
		}
		return m
	}
	if m := meta("?vendor=deepseek&model=deepseek-flash"); m.ContextWindow != 1_000_000 || m.ContextWindowSource != llmregistry.WindowSourceVendor {
		t.Fatalf("厂商统一口径: %+v", m)
	}
	if m := meta("?vendor=zhipu&model=glm-5.3"); m.ContextWindow != 1_000_000 || m.ContextWindowSource != llmregistry.WindowSourceModelDoc {
		t.Fatalf("逐模型文档口径: %+v", m)
	}
	if m := meta("?vendor=&model=deepseek-reasoner"); !m.SupportsReasoning || m.ReasoningSource != llmregistry.ReasoningSourceModelName {
		t.Fatalf("名称规则: %+v", m)
	}
	if m := meta("?vendor=&model=gpt-5.1-mini"); !m.SupportsReasoning || m.ReasoningSource != llmReasoningSourceRegistry {
		t.Fatalf("思考注册表兜底: %+v", m)
	}
	if m := meta("?vendor=&model=k06-no-such-model"); m.ContextWindow != 0 || !m.ReasoningUnknown || m.SupportsReasoning {
		t.Fatalf("推不出就全 unknown（窗口 0=未知）: %+v", m)
	}

	// 未带令牌：401。
	for _, path := range []string{"/api/llm/presets", "/api/llm/model-meta?vendor=deepseek&model=deepseek-flash"} {
		if rec := mcpRealDo(h, "", "GET", path, ""); rec.Code != 401 {
			t.Fatalf("%s 未带令牌应 401: %d", path, rec.Code)
		}
	}
	if rec := mcpRealDo(h, "", "POST", "/api/llm/check", "{}"); rec.Code != 401 {
		t.Fatalf("/check 未带令牌应 401: %d", rec.Code)
	}
}

// /check 的审计：每次探测落一行（厂商/主机/模型/结论，不含 key）。
func TestLLMCheckAudit(t *testing.T) {
	s, pg := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	u := newLLMUpstream(t, 0, "", llmCheckSSE, false)
	okBefore := mcpCountAudit(t, pg, "llm-check", "check_ok", `"vendor":"deepseek"`)
	authBefore := mcpCountAudit(t, pg, "llm-check", "check_auth", "")
	if code, res := llmCheckPost(t, h, tok, llmCheckBody("deepseek", "", u.srv.URL, "", "k06-audit-key")); code != 200 || res.Status != llmCheckOK {
		t.Fatalf("预置 ok 探测失败: %d %s", code, res.Status)
	}
	au := newLLMUpstream(t, 401, `{"error":{"message":"bad key"}}`, "", false)
	if code, res := llmCheckPost(t, h, tok, llmCheckBody("custom-gw", "fake-model", au.srv.URL, "openai", "k06-audit-key")); code != 200 || res.Status != llmCheckAuth {
		t.Fatalf("预置 auth 探测失败: %d %s", code, res.Status)
	}

	if n := mcpCountAudit(t, pg, "llm-check", "check_ok", `"vendor":"deepseek"`) - okBefore; n != 1 {
		t.Fatalf("应新增一条 check_ok（vendor=deepseek）: %d", n)
	}
	if n := mcpCountAudit(t, pg, "llm-check", "check_auth", "") - authBefore; n != 1 {
		t.Fatalf("应新增一条 check_auth: %d", n)
	}
	var payload string
	if err := pg.QueryRow(`SELECT payload FROM audit_events WHERE tool_name='llm-check' AND action='check_ok' ORDER BY seq DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatalf("读审计: %v", err)
	}
	if strings.Contains(payload, "k06-audit-key") {
		t.Fatalf("审计不得含 key 明文: %s", payload)
	}
	if !strings.Contains(payload, `"model":"deepseek-flash"`) {
		t.Fatalf("审计应记模型名（兜底到预设默认）: %s", payload)
	}
}

// 请求体上限（32KB）与参数校验。
func TestLLMCheckBadRequest(t *testing.T) {
	s, _ := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	big := fmt.Sprintf(`{"vendor":"x","pad":"%s"}`, strings.Repeat("a", 40<<10))
	if rec := mcpRealDo(h, tok, "POST", "/api/llm/check", big); rec.Code != 400 {
		t.Fatalf("超限请求体应 400: %d", rec.Code)
	}
	if rec := mcpRealDo(h, tok, "POST", "/api/llm/check", "{not-json"); rec.Code != 400 {
		t.Fatalf("坏 JSON 应 400: %d", rec.Code)
	}
	if rec := mcpRealDo(h, tok, "POST", "/api/llm/check", `{"vendor":"deepseek"}`); rec.Code != 400 {
		t.Fatalf("缺 key 应 400: %d", rec.Code)
	}
}

// 向导的保存闸：require_cipher=true 时无主密钥必须 409（既有客户端不带该字段不受影响）。
func TestLLMSaveProfileRequireCipher(t *testing.T) {
	t.Setenv("ARTEX_MASTER_KEY_FILE", "") // 显式无主密钥
	s, _ := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	save := func(name, extra string) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"provider":"openai","format":"openai","base_url":"http://127.0.0.1:9","model":"m","api_key":"k06-plain-key"%s}`, name, extra)
		return mcpRealDo(h, tok, "POST", "/api/llm/profiles", body)
	}
	if rec := save("k06-cipher-a", `,"require_cipher":true}`); rec.Code != 409 {
		t.Fatalf("require_cipher 且无主密钥应 409: %d %s", rec.Code, rec.Body.String())
	}
	if rec := save("k06-cipher-b", `,"require_cipher":false}`); rec.Code >= 400 {
		t.Fatalf("显式不要求密文应照旧保存: %d %s", rec.Code, rec.Body.String())
	}
	if rec := save("k06-cipher-c", `}`); rec.Code >= 400 {
		t.Fatalf("不带该字段的既有客户端应照旧: %d %s", rec.Code, rec.Body.String())
	}
}
