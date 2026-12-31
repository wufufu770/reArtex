package server

// K-06（0.15.232）LLM 厂商预设注册表的 HTTP 面：预设列表、模型元数据、/check 连通分诊。
//
// 现状核对：连接测试端点**已存在**（POST /api/llm/test，回原始错误串）。本文件的真实
// 增量是【分诊】——把一次真实探测的失败归到 dns|auth|model|quota，分不出的归 error，
// 不谎报 ok。探测本体复用 agent.TestConnection（最小请求：一句 ping），单次尝试、
// 不叠加重试：分诊要看的是第一次失败的原始形态，对限流的上游也不该连打。
//
// 纪律：
//   - /check 只用请求里带来的 key，**不回落**到任何已存 profile 或全局配置的 key
//     （既有的 /api/llm/test 会回落——对向导而言那等于把平台已有的 key 发往请求方
//     任意指定的 base_url）；
//   - detail 不含凭据明文：key 本体与带凭据的代理地址一律打码；
//   - 认证与配额两类复用既有分类器（isAuthError / isQuotaExhaustedError），与故障
//     转移、凭据熔断的判定口径保持一致；
//   - 每次探测落审计（厂商/主机/模型/结论，不含 key）。
//
// 所有路由都在 requireAuth 之内（operator 配置面）。

import (
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmregistry"
	"github.com/Autumn-27/artex/netguard"
)

// llmReasoningSourceRegistry：推理判定来路——既有的思考档位注册表
// （server/thinking_registry.go）收录了该模型。名称规则推不出时才查它。
const llmReasoningSourceRegistry = "thinking_registry"

// registerLLMPresetRoutes 注册预设/元数据/分诊三条路由。
func (s *Server) registerLLMPresetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/llm/presets", s.llmPresetsHandler)
	mux.HandleFunc("GET /api/llm/model-meta", s.llmModelMetaHandler)
	mux.HandleFunc("POST /api/llm/check", s.llmCheckHandler)
}

// llmPresetsHandler 处理 GET /api/llm/presets：整张预设表（向导下拉 + K-09 角色分配
// 的厂商/模型列表都读它）。
func (s *Server) llmPresetsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"presets": llmregistry.VendorPresets,
		"count":   len(llmregistry.VendorPresets),
	})
}

// llmModelMetaHandler 处理 GET /api/llm/model-meta?vendor=&model=：模型元数据。
func (s *Server) llmModelMetaHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	writeJSON(w, http.StatusOK, llmModelMeta(q.Get("vendor"), q.Get("model")))
}

// llmModelMeta 推断模型元数据：先走注册表的规则与数据；推理支持推不出（unknown）
// 时再查既有的思考档位注册表——收录即该模型支持思考。两处都不认识才保持 unknown。
func llmModelMeta(vendor, model string) llmregistry.ModelMeta {
	meta := llmregistry.InferModelMeta(vendor, model)
	if meta.ReasoningUnknown {
		format := llmregistry.FormatOpenAI // 思考注册表按模型名匹配，格式只进注记
		if p, ok := llmregistry.PresetFor(vendor); ok {
			format = p.Format
		}
		if cap := lookupThinkingCapability(format, model); cap.Known {
			meta.SupportsReasoning, meta.ReasoningUnknown = true, false
			meta.ReasoningSource = llmReasoningSourceRegistry
		}
	}
	return meta
}

// 分诊结论（卡面五类 + error）。
const (
	llmCheckOK    = "ok"
	llmCheckDNS   = "dns"
	llmCheckAuth  = "auth"
	llmCheckModel = "model"
	llmCheckQuota = "quota"
	llmCheckError = "error"
)

// llmCheckRequest 是一次 /check 的输入。卡面骨架只有 vendor/model/base_url——但真实
// 探测离不开 key（代理同理），故补这两个字段；format 供自定义网关（不在预设表里
// 的厂商）指定请求形态。
type llmCheckRequest struct {
	Vendor  string `json:"vendor"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url"`
	Format  string `json:"format"`
	APIKey  string `json:"api_key"`
	Proxy   string `json:"proxy"`
}

// llmCheckResult 是一次 /check 的分诊结果。HTTP 恒 200：探测本身完成了，结论在
// status 里（与既有 /api/llm/test 的形状一致）。
type llmCheckResult struct {
	Status    string                 `json:"status"` // ok | dns | auth | model | quota | error
	LatencyMs int                    `json:"latency_ms"`
	Detail    string                 `json:"detail"` // 不含凭据明文
	ModelMeta *llmregistry.ModelMeta `json:"model_meta,omitempty"`
}

// llmCheckTarget 是解析后的探测目标。
type llmCheckTarget struct {
	vendor, format, baseURL, model string
}

// llmResolveTarget 把 (vendor, model, base_url, format) 解析成探测目标。
// 厂商在预设表里：形态取预设，空地址/空模型用预设兜底；不在（自定义网关）：
// 形态、地址、模型都必须由请求给出。
func llmResolveTarget(vendor, model, baseURL, format string) (llmCheckTarget, error) {
	vendor = strings.TrimSpace(vendor)
	model = strings.TrimSpace(model)
	baseURL = strings.TrimSpace(baseURL)
	if p, ok := llmregistry.PresetFor(vendor); ok {
		if baseURL == "" {
			baseURL = p.BaseURL
		}
		if model == "" {
			model = p.DefaultModel
		}
		return llmCheckTarget{vendor: p.Vendor, format: p.Format, baseURL: baseURL, model: model}, nil
	}
	format = strings.ToLower(strings.TrimSpace(format))
	// 灵活#1：改用 llmregistry 的唯一事实源（原先这里又抄了一份三值白名单，
	// 新增协议时漏改即显式拒绝——与 agent 侧静默降级是两种不同的失败模式）。
	if !llmregistry.IsKnownFormat(format) {
		return llmCheckTarget{}, errors.New("厂商不在预设表里：请提供 format（" + strings.Join(llmregistry.KnownFormats, "|") + "）")
	}
	if baseURL == "" {
		return llmCheckTarget{}, errors.New("自定义网关必须提供 base_url")
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return llmCheckTarget{}, errors.New("base_url 不是合法的 http(s) 地址")
	}
	if model == "" {
		return llmCheckTarget{}, errors.New("自定义网关必须提供 model")
	}
	return llmCheckTarget{format: format, baseURL: baseURL, model: model}, nil
}

// llmCheckHandler 处理 POST /api/llm/check：真实连通探测 + 分诊。
func (s *Server) llmCheckHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req llmCheckRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	target, err := llmResolveTarget(req.Vendor, req.Model, req.BaseURL, req.Format)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		writeErr(w, http.StatusBadRequest, "未提供 API Key：/check 只用本次请求带来的 key，不回落到已存配置的 key")
		return
	}
	proxy := strings.TrimSpace(req.Proxy)
	// P2-22：operator 面探测同样过 netguard 字面 + DNS 解析级出网守卫，
	// 禁止借 /api/llm/check 将内网/元数据地址当目标或代理探测。
	if err := netguard.AgentEgress.CheckURLHost(target.baseURL); err != nil {
		writeErr(w, 400, "出网守卫拒绝目标地址")
		return
	}
	if u, perr := url.Parse(target.baseURL); perr == nil {
		if err := netguard.AgentEgress.CheckHost(r.Context(), u.Hostname()); err != nil {
			writeErr(w, 400, "出网守卫拒绝目标解析地址")
			return
		}
	}
	if proxy != "" {
		if err := netguard.AgentEgress.CheckURLHost(proxy); err != nil {
			writeErr(w, 400, "出网守卫拒绝代理地址")
			return
		}
		if pu, perr := url.Parse(proxy); perr == nil {
			if err := netguard.AgentEgress.CheckHost(r.Context(), pu.Hostname()); err != nil {
				writeErr(w, 400, "出网守卫拒绝代理解析地址")
				return
			}
		}
	}
	cfg := agent.ConfigFrom(target.format, target.model, target.baseURL, apiKey, proxy)
	cfg.Retry.ConnectAttempts = -1 // 单次尝试（负 = 关闭）：分诊看第一次失败的原始形态
	lat, reply, err := agent.TestConnection(r.Context(), cfg)
	res := llmCheckResult{LatencyMs: int(lat.Milliseconds())}
	meta := llmModelMeta(target.vendor, target.model)
	res.ModelMeta = &meta
	if err != nil {
		// base_url / proxy 可能带 user:pass@ 或 ?api_key=，先脱敏再分诊；
		// 保留 cause 让 errors.As 仍能识别 DNSError 等分类。
		safeErr := llmSanitizedError{
			msg:   llmRedactConfig(err.Error(), apiKey, target.baseURL, proxy),
			cause: err,
		}
		res.Status, res.Detail = llmTriageError(safeErr, apiKey)
	} else {
		res.Status, res.Detail = llmCheckOK, "模型回复："+llmRedactConfig(truncateReply(reply), apiKey, target.baseURL, proxy)
	}
	s.auditLLMCheck(target, res)
	writeJSON(w, http.StatusOK, res)
}

// llmStatusRe 从 provider 的错误串里取 HTTP 状态码（形态「…: status 401: …」）。
var llmStatusRe = regexp.MustCompile(`status (\d{3})`)

// llmDNSRe：域名解析失败的错误串形态（errors.As 认不出时的兜底）。
var llmDNSRe = regexp.MustCompile(`(?i)no such host|server misbehaving|name resolution|temporary failure in name`)

// llmModelRe：上游明确表达「模型不存在/不可用」的形态（OpenAI model_not_found、
// DeepSeek「Model Not Exist」、Moonshot「Not found the model」、智谱「模型不存在」、
// Gemini「… is not found for API version」、vLLM/Ollama「model 'x' does not exist/not
// found」等）。「does not support」类（能力不符）不算——那是另一种错。
var llmModelRe = regexp.MustCompile(`(?i)(?:unknown[_\s-]*model|invalid[_\s-]*model|no[_\s-]*such[_\s-]*model` +
	`|model[_\s-]*(?:not[_\s-]*found|does[_\s-]*not[_\s-]*exist|not[_\s-]*exist|is[_\s-]*not[_\s-]*available|undefined|not[_\s-]*supported)` +
	`|model[^\n]{0,40}?(?:not[_\s-]*found|does[_\s-]*not[_\s-]*exist|not[_\s-]*exist|is[_\s-]*not[_\s-]*found|is[_\s-]*not[_\s-]*available)` +
	`|(?:not[_\s-]*found|does[_\s-]*not[_\s-]*exist)[^\n]{0,60}?model` +
	`|模型(?:不存在|未找到|无效|未发布|不支持|不可用))`)

// llmUserInfoRe 匹配 URL 里的 userinfo（代理地址带 user:pass@ 时错误串会带出来）。
var llmUserInfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@]+@`)

// llmCredQueryRe 匹配 URL 查询串里常见的凭据参数（base_url/proxy 回显时）。
var llmCredQueryRe = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|access[_-]?token|token|secret|password|passwd|pwd|auth|sig|signature)=)[^&\s"'<>]+`)

// llmRedact 把错误文本里的凭据打码：key 本体、URL 里的 userinfo、凭据查询参数；
// 并截断到 600 字。
func llmRedact(s, apiKey string) string {
	if k := strings.TrimSpace(apiKey); len(k) >= 4 {
		s = strings.ReplaceAll(s, k, "***")
	}
	s = llmUserInfoRe.ReplaceAllString(s, "$1***@")
	s = llmCredQueryRe.ReplaceAllString(s, "$1***")
	if r := []rune(s); len(r) > 600 {
		s = string(r[:600]) + "…"
	}
	return s
}

// llmRedactConfig 在 llmRedact 之上额外抹掉本次配置的 base_url/proxy 原文，
// 防止 provider/net/http 把带凭据的地址回显到前端 detail。
func llmRedactConfig(s, apiKey, baseURL, proxy string) string {
	s = llmRedact(s, apiKey)
	for _, raw := range []string{baseURL, proxy} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if clean := redactExternalURL(raw); clean != raw {
			s = strings.ReplaceAll(s, raw, clean)
		}
	}
	return llmRedact(s, apiKey)
}

// llmSanitizedError 保留原错误链（errors.As 分类不丢），但对外只暴露脱敏文案。
type llmSanitizedError struct {
	msg   string
	cause error
}

func (e llmSanitizedError) Error() string { return e.msg }
func (e llmSanitizedError) Unwrap() error { return e.cause }

// llmTriageError 把一次探测失败归到五类。顺序：dns → auth（401；403 除非上游说的
// 是模型问题）→ model → auth 文案 → quota → error。分类不出的归 error，不谎报 ok。
func llmTriageError(err error, apiKey string) (status, detail string) {
	if err == nil {
		return llmCheckOK, ""
	}
	raw := llmRedact(err.Error(), apiKey)
	msg := strings.ToLower(raw)

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) || llmDNSRe.MatchString(msg) {
		return llmCheckDNS, "域名解析失败（检查 base_url 的主机名或本机 DNS）：" + raw
	}
	code := 0
	if m := llmStatusRe.FindStringSubmatch(msg); m != nil {
		code, _ = strconv.Atoi(m[1])
	}
	switch code {
	case 401:
		return llmCheckAuth, "认证失败（HTTP 401：API Key 无效或已失效）：" + raw
	case 403:
		if llmModelRe.MatchString(msg) {
			return llmCheckModel, "模型不存在或不可用（HTTP 403）：" + raw
		}
		return llmCheckAuth, "认证失败（HTTP 403：API Key 无权限）：" + raw
	}
	if llmModelRe.MatchString(msg) {
		return llmCheckModel, "模型不存在或不可用（检查模型名）：" + raw
	}
	if isAuthError(err) {
		return llmCheckAuth, "认证失败：" + raw
	}
	switch {
	case code == 402:
		return llmCheckQuota, "配额/余额不足（HTTP 402）：" + raw
	case isQuotaExhaustedError(err):
		return llmCheckQuota, "配额/余额不足：" + raw
	case code == 429:
		return llmCheckQuota, "上游限流（HTTP 429，稍后重试）：" + raw
	}
	return llmCheckError, "探测失败（未归入 DNS/认证/模型/配额四类）：" + raw
}

// llmCipherAvailable：主密钥已配置且可用——只有这时凭据才会以密文落库
// （db.SaveProfile：有主密钥 → 密文进 api_key_cipher、明文列置空）。
func llmCipherAvailable() bool {
	key, err := config.MasterKey()
	return err == nil && len(key) > 0
}

// auditLLMCheck 落 /check 的审计（厂商/主机/模型/结论/耗时，不含 key）。
func (s *Server) auditLLMCheck(t llmCheckTarget, res llmCheckResult) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	host := redactExternalURL(t.baseURL)
	if u, err := url.Parse(t.baseURL); err == nil && u.Host != "" {
		host = u.Host // 只留主机：userinfo/查询串/完整路径可能带凭据或租户标识
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "operator", ToolName: "llm-check", Action: "check_" + res.Status,
		Reason: "LLM 配置向导 /check 连通分诊（operator 配置面）", Source: "llm-check",
		Payload: mustJSONValue(map[string]any{
			"vendor": t.vendor, "host": host, "model": t.model, "status": res.Status, "latency_ms": res.LatencyMs,
		}),
	}); err != nil {
		log.Printf("[llm-check] 审计落链失败 status=%s: %v", res.Status, err)
	}
}
