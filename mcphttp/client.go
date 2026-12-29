// Package mcphttp contains remote Streamable HTTP and legacy SSE MCP clients.
//
// The core mcp package only speaks stdio; this adapts an HTTP/JSON-RPC MCP server
// to the same tool.CoreTool shape (mcp__server__tool) WITHOUT touching the SDK.
// It implements the MCP "Streamable HTTP" transport: JSON-RPC over HTTP POST, with
// the server free to answer either as application/json or a text/event-stream (SSE)
// carrying the response. Custom headers (e.g. Authorization) come from the MCP
// row's env map, so a bearer token is configured as {"Authorization":"Bearer …"}.
package mcphttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/internal/credbreaker"
	"github.com/Autumn-27/artex/netguard"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

const protocolVersion = "2025-06-18"
const legacySSEProtocolVersion = "2024-11-05"

const (
	// MCP 响应体资源上界：SSE 单行/单事件与 JSON 响应体都不得无限增长。
	maxMCPSSELineBytes      = 4 << 20  // 4 MiB（P2-29：兼容含大段代码/工具 schema 的单行）
	maxMCPSSEEventBytes     = 16 << 20 // 16 MiB（跨行累积）
	maxMCPJSONResponseBytes = 32 << 20 // 32 MiB
)

// readBoundedLine 以固定上界读取一行（含 '\n'），替代无界的 ReadString。
// 到达 EOF 时返回已读到的部分行与 io.EOF，保持原调用方语义。
func readBoundedLine(r *bufio.Reader, max int) (string, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > max {
			return "", fmt.Errorf("mcp sse 单行超过 %d 字节上限", max)
		}
		line = append(line, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return string(line), err
		}
		return string(line), nil
	}
}

// egressPolicy 是 MCP 客户端的出网策略：与 reArtex 自定义工具同一套 netguard
// 策略类型、同一套判据（同样的段规则、同样的私网放行），只是逃生口独立。
//
// 为什么要独立逃生口：netguard 自己的规矩是「逃生口必须逐路独立」——给通知开的
// 口子不能连带放开 agent 出网。MCP 客户端是平台侧的连接器，与 agent 工具同属
// 「平台主动出网」，共用一个开关会让任何一处放开都连带放开全部。
//
// 为什么不另立一套更松的规则：出网只有一套判据才谈得上「已治理」。MCP 客户端
// 过去是裸 http.Client（连拨号守卫都没有），等于在同一条出网链路上留了一个
// 没有护栏的口子。
var egressPolicy = netguard.Policy{
	Name:              "MCP 出网",
	AllowPrivate:      true,
	EscapeEnv:         "ARTEX_MCP_EGRESS_ALLOW_LOCAL",
	LoopbackEscapeEnv: "ARTEX_MCP_EGRESS_ALLOW_LOOPBACK",
}

// handshakeTimeout 是 MCP 连接握手（拨号/GET /sse/端点公告/initialize）的预算。
// 超过即中止连接——装配路径拿到的是错误而非挂死（mcpFailTTL 冷却只在返回错误
// 后生效，卡死不返回就永远轮不到冷却，worker 领取队列会被堵死——外部审查实锤）。
// 包级变量而非 const：测试把预算调短以验证看门狗（真实语义不变）。
var handshakeTimeout = 30 * time.Second

// closeTimeout 是 Close() 发送 DELETE 终止会话的预算。关闭只是 best-effort 清理，
// 不能让黑洞 MCP 服务把装配释放 / run 收尾拖到 120s Client.Timeout。
// 包级变量而非 const：测试把预算调短验证有界性（生产语义不变）。
var closeTimeout = 3 * time.Second

// newHTTPClient 造一个受 netguard 保护的 HTTP 客户端。
//
// timeout=0 表示长连接（SSE 流）。insecure=true 时保留跳过证书校验：MCP 服务端
// 普遍用自签证书，收紧 TLS 是另一件独立的事，不在这里夹带 —— 顺手改了会让大批
// 现役 MCP 直接连不上，那不是本改动该造成的故障。
//
// 0.15.13：clone DefaultTransport 而不是从零建——裸 &http.Transport{} 没有
// TLS 握手超时/空闲连接回收/ExpectContinue 超时（拨号超时由 netguard 的
// guardedDialer 补，10s）。Clone 后 netguard.Transport 会再覆写 DialContext，
// 其余默认值全部保留。
//
// D-P2-7：显式清掉 Clone 带来的 ProxyFromEnvironment。设置 HTTP(S)_PROXY 后
// net/http 只与代理建连，拨号守卫看到的只是代理地址，CheckURLHost 又只认 URL
// 字面量主机名，DNS 重绑定/受限段防护会被整条绕过。与 agent/provider.go 的
// 出口代理口径一致：直连，让 ResolveOnceDialContext 真正校验目标 IP。
func newHTTPClient(timeout time.Duration, insecure bool) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil // 不回退 HTTP_PROXY/HTTPS_PROXY 环境变量，守卫必须看到真实目标
	if insecure {
		base.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 刻意保留：MCP 自签证书是常态
	}
	hc := &http.Client{
		Timeout:   timeout,
		Transport: egressPolicy.Transport(base),
		// 跨主机重定向与 https→明文降级一律拒绝；非 https 的同源跳转由
		// mcpCheckRedirect 再剥一次本客户端注入的凭据头。
		CheckRedirect: mcpCheckRedirect,
	}
	return hc
}

// mcpCheckRedirect 在 netguard 的出网重定向守卫之上再剥一次凭据头：
// roundTrip 把 c.headers（含 Authorization / X-API-Key 或自定义鉴权头）Set 进
// 请求，http.Client 会把它们复制到同源重定向请求；非 https 目标不得外带。
func mcpCheckRedirect(req *http.Request, via []*http.Request) error {
	if err := egressPolicy.CheckRedirect(req, via); err != nil {
		return err
	}
	if len(via) == 0 || req.URL == nil || req.Header == nil ||
		strings.EqualFold(req.URL.Scheme, "https") {
		return nil
	}
	for k := range req.Header {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "auth") || strings.Contains(lk, "token") ||
			strings.Contains(lk, "api-key") || strings.Contains(lk, "secret") || lk == "cookie" {
			req.Header.Del(k)
		}
	}
	return nil
}

// doRequest 发起一次受治理的请求：先做字面主机预检，再交给受拨号守卫保护的客户端。
// A-01C 纵深：守卫拒绝在这里统一补审计（此前拒绝只以拨号错误浮出——工具报错/
// 连接失败，审计链里没有「守卫判了 deny」这条判定动作，「没留痕」和「留了痕」
// 在事后追责时长得一模一样）。
func doRequest(hc *http.Client, req *http.Request) (*http.Response, error) {
	if req.URL != nil {
		if err := egressPolicy.CheckURLHost(req.URL.String()); err != nil {
			noteEgressDenial(req.URL.String(), err)
			return nil, err
		}
	}
	resp, err := hc.Do(req)
	if err != nil && req.URL != nil {
		noteEgressDenial(req.URL.String(), err)
	}
	return resp, err
}

// egressDenialAuditor 是宿主注入的守卫拒绝审计钩子（A-01C 纵深，启动期经
// SetEgressDenialAuditor 注入一次；nil = 不审计——无库部署/单测）。与
// SetCredBreaker 同款包级注入。参数：目标 URL、拒绝详情（错误原文）。
var egressDenialAuditor func(target, detail string)

// SetEgressDenialAuditor 注入守卫拒绝审计钩子（server 启动期调用一次）。
func SetEgressDenialAuditor(fn func(target, detail string)) { egressDenialAuditor = fn }

// egressURLRe 用于脱敏 err 原文里可能内嵌的完整 URL（如 url.Error 的
// `Get "https://user:pass@host/path?api_key=...": ...`）。
var egressURLRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// redactEgressURL 剥掉 URL 里的 userinfo / query / fragment（含空 query 的 '?'），
// 保留 scheme/host/path 供审计定位；解析失败时保守返回占位符，绝不回显原文。
func redactEgressURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[URL 已脱敏]"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// redactEgressURLsInText 对错误文本里出现的每个 URL 就地脱敏。
func redactEgressURLsInText(s string) string {
	return egressURLRe.ReplaceAllStringFunc(s, func(m string) string {
		return redactEgressURL(strings.TrimRight(m, `.,;:!)]}'"`))
	})
}

// noteEgressDenial 只放行本包策略（"["+egressPolicy.Name+"]" 前缀）的拒绝错误——
// 别家的错误不进这里，不冒充守卫判定。
//
// Step3 P2：auditNetguardDenial 会把 target 写进 append-only audit_events.payload、
// 把 reason 写进审计行，因此两处都先脱敏，防止 user:pass@ / ?api_key= 落盘。
// 前缀过滤与拒绝留痕不变。
func noteEgressDenial(target string, err error) {
	if egressDenialAuditor == nil || err == nil {
		return
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "["+egressPolicy.Name+"]") {
		return
	}
	egressDenialAuditor(redactEgressURL(target), redactEgressURLsInText(msg))
}

// --- 凭据熔断（A-13，0.15.83）---

// credBreaker 是进程级凭据熔断器（键 = profile + 目标 host，2×连续 401/403 →
// 断路 30 分钟）。server 启动期经 SetCredBreaker 注入；nil = 未接（单测/降级），
// 行为与未接时完全一致。断路期内的请求在拨号前就被拒绝——不再重试撞锁。
var credBreaker *credbreaker.Breaker

// SetCredBreaker 注入进程级凭据熔断器（启动期调用一次）。
func SetCredBreaker(b *credbreaker.Breaker) { credBreaker = b }

// Option 定制 Client（New/NewSSE 的可选参数，缺省行为不变）。
type Option func(*Client)

// WithCredProfile 声明本客户端凭据所属的配置行 id（mcp_servers.id）——凭据熔断
// 按（profile + host）计；不设则以 0 计（同 host 的无主凭据共享一个熔断桶）。
func WithCredProfile(id int64) Option {
	return func(c *Client) { c.credProfile = id }
}

// credKey 是本客户端的凭据熔断键。legacy SSE 的凭据 POST 送去 messageURL，
// 但端点经 sameOriginEndpoint 强制与 SSE URL 同源——按 c.url 的 host 计即等价。
func (c *Client) credKey() credbreaker.Key {
	host := ""
	if u, err := url.Parse(c.url); err == nil {
		host = strings.ToLower(u.Host)
	}
	return credbreaker.Key{ProfileID: c.credProfile, Host: host}
}

func (c *Client) credAllow() bool {
	return credBreaker == nil || credBreaker.Allow(c.credKey())
}

func (c *Client) credRecord(statusCode int) {
	if credBreaker != nil {
		credBreaker.Record(c.credKey(), statusCode)
	}
}

// credDenied 给出可操作的拒绝信息：何时自动恢复、或换凭据。
func (c *Client) credDenied() error {
	until := "约 30 分钟"
	if credBreaker != nil {
		if t := credBreaker.OpenUntil(c.credKey()); !t.IsZero() {
			until = t.Format("15:04")
		}
	}
	return fmt.Errorf("凭据已熔断（连续 %d 次 401/403），%s 后重试或更换凭据",
		credbreaker.MaxConsecutiveAuthFailures, until)
}

// ToolName mirrors mcp.ToolName so remote tools share the mcp__server__tool scheme.
func ToolName(server, name string) string { return "mcp__" + server + "__" + name }

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message) }

// Client is a connection to one remote MCP server. New uses Streamable HTTP;
// NewSSE uses the legacy GET /sse + POST /message transport.
type Client struct {
	server  string
	url     string
	headers map[string]string
	http    *http.Client

	mu        sync.Mutex
	nextID    int
	sessionID string

	// credProfile 是凭据熔断的 profile 维度（WithCredProfile，A-13）。
	credProfile int64

	// legacySSE is the pre-2025 MCP SSE transport used by servers such as GSL5.
	legacySSE    bool
	messageURL   string
	streamBody   io.ReadCloser
	streamCancel context.CancelFunc
	streamDone   chan struct{}
	legacyMu     sync.Mutex
	pendingMu    sync.Mutex
	pending      map[int]chan *rpcResponse
	streamErr    chan error
	protocol     string
}

func normalizeHeaders(headers map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		clean := strings.TrimSpace(key)
		if clean == "" || strings.ContainsAny(clean, "\r\n") {
			return nil, fmt.Errorf("invalid HTTP header name %q", key)
		}
		out[clean] = value
	}
	return out, nil
}

// New connects to a remote MCP endpoint and performs the initialize handshake.
// headers are sent on every request (Authorization, custom API keys, …).
// When insecure is true, TLS certificate verification is skipped so servers that
// present a self-signed certificate can still be reached (issue #108).
func New(ctx context.Context, server, url string, headers map[string]string, insecure bool, opts ...Option) (*Client, error) {
	cleanHeaders, err := normalizeHeaders(headers)
	if err != nil {
		return nil, err
	}
	hc := newHTTPClient(120*time.Second, insecure)
	c := &Client{
		server:   server,
		url:      url,
		headers:  cleanHeaders,
		http:     hc,
		protocol: protocolVersion,
	}
	for _, opt := range opts {
		opt(c)
	}
	// initialize 在握手预算内（此前只有 120s Client.Timeout 兜底，规整为同一预算）。
	initCtx, initCancel := context.WithTimeout(ctx, handshakeTimeout)
	defer initCancel()
	if err := c.initialize(initCtx); err != nil {
		return nil, err
	}
	return c, nil
}

// NewSSE connects to the legacy MCP SSE transport: a long-lived GET /sse
// announces a per-session POST /message endpoint, while JSON-RPC responses are
// delivered asynchronously as SSE message events.
//
// 0.15.13 握手纪律：流本体刻意独立于调用方 ctx（连接跨 run 复用——装配请求结束
// 连接必须存活），但【握手】双重有界：30s 看门狗 + 调用方 ctx 取消转发（仅握手
// 期生效）。此前裸 context.Background() 意味着卡死的 server（重启中的容器、半开
// TCP）会把 GET /sse / 端点公告 / initialize 全部挂死，装配路径不返回就永远进
// 不了失败冷却。握手成功后解除转发与看门狗——若看门狗恰在完成瞬间触发，用
// streamCtx.Err() 复核并按失败处理（连接丢弃可重试，好过交付一条将死的流）。
func NewSSE(ctx context.Context, server, sseURL string, headers map[string]string, insecure bool, opts ...Option) (*Client, error) {
	cleanHeaders, err := normalizeHeaders(headers)
	if err != nil {
		return nil, err
	}
	hc := newHTTPClient(0, insecure) // the SSE stream is intentionally long-lived.
	// 先把 profile 收出来：握手 GET 的凭据熔断判定发生在 Client 构造之前（A-13）。
	probe := &Client{}
	for _, opt := range opts {
		opt(probe)
	}
	credProfile := probe.credProfile
	streamCtx, cancel := context.WithCancel(context.Background())
	stopRelay := context.AfterFunc(ctx, cancel) // 仅握手期：调用方取消 → 中止握手
	timer := time.AfterFunc(handshakeTimeout, cancel)
	handshakeOK := false
	defer func() {
		stopRelay()
		timer.Stop()
		if !handshakeOK {
			cancel()
		}
	}()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, sseURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range cleanHeaders {
		req.Header.Set(k, v)
	}
	// 握手 GET 同样带凭据（A-13）：断路期直接拒绝，响应状态码计入熔断。
	handshakeKey := credbreaker.Key{ProfileID: credProfile}
	if u, perr := url.Parse(sseURL); perr == nil {
		handshakeKey.Host = strings.ToLower(u.Host)
	}
	if credBreaker != nil && !credBreaker.Allow(handshakeKey) {
		cancel()
		return nil, func() error {
			until := "约 30 分钟"
			if t := credBreaker.OpenUntil(handshakeKey); !t.IsZero() {
				until = t.Format("15:04")
			}
			return fmt.Errorf("凭据已熔断（连续 %d 次 401/403），%s 后重试或更换凭据",
				credbreaker.MaxConsecutiveAuthFailures, until)
		}()
	}
	resp, err := doRequest(hc, req)
	if err != nil {
		return nil, err
	}
	if credBreaker != nil {
		credBreaker.Record(handshakeKey, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, fmt.Errorf("mcp sse http %d: %s", resp.StatusCode, readSnippet(resp.Body))
	}
	reader := bufio.NewReader(resp.Body)
	endpoint, err := readSSEEndpoint(reader, sseURL)
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	if serr := streamCtx.Err(); serr != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("mcp sse 握手超时或被取消: %w", serr)
	}
	c := &Client{
		server:       server,
		url:          sseURL,
		headers:      cleanHeaders,
		http:         hc,
		legacySSE:    true,
		messageURL:   endpoint,
		streamBody:   resp.Body,
		streamCancel: cancel,
		streamDone:   make(chan struct{}),
		pending:      make(map[int]chan *rpcResponse),
		streamErr:    make(chan error, 1),
		protocol:     legacySSEProtocolVersion,
	}
	go c.readLegacySSE(reader)
	// initialize 也在握手预算内（legacy 路径的响应经 SSE 流异步送达，
	// legacyRoundTrip 只认 ctx.Done——没有预算就会无限等）。
	initCtx, initCancel := context.WithTimeout(ctx, handshakeTimeout)
	defer initCancel()
	if err := c.initialize(initCtx); err != nil {
		_ = c.Close()
		return nil, err
	}
	handshakeOK = true
	return c, nil
}

func readSSEEndpoint(r *bufio.Reader, base string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	for {
		line, err := readBoundedLine(r, maxMCPSSELineBytes)
		if err != nil {
			return "", fmt.Errorf("mcp sse endpoint: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		candidate := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if candidate == "" {
			continue
		}
		u, err := url.Parse(candidate)
		if err != nil {
			return "", fmt.Errorf("mcp sse endpoint URL: %w", err)
		}
		// 绝对地址原本直接放行、只有相对地址才做 ResolveReference。统一走一遍才能拿到
		// 最终形态比对；对绝对地址它是恒等变换，所以既有行为不变。
		resolved := b.ResolveReference(u)
		if err := sameOriginEndpoint(b, resolved); err != nil {
			return "", err
		}
		return resolved.String(), nil
	}
}

// sameOriginEndpoint 拒绝 MCP 服务端自报的、指向别处的消息端点。
//
// 必要性：端点由被连接的 MCP 服务端通过 SSE 的 data: 行自行公告，而 legacyRoundTrip
// 随后会把全部请求头 POST 过去——其中含 mcp_servers.env 提供的 Authorization /
// X-API-Key。零校验时，连上任意 SSE 端点就等价于把平台凭据交给它指定的任意主机。
// 端口计入判定：换端口即换 origin，可能落到另一台机器的明文监听端口。
func sameOriginEndpoint(base, u *url.URL) error {
	if u.User != nil {
		return fmt.Errorf("mcp sse endpoint: 拒绝带 userinfo 的端点 %q", u.Redacted())
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) {
		return fmt.Errorf("mcp sse endpoint: 跨源端点被拒绝（scheme %q != %q）", u.Scheme, base.Scheme)
	}
	if !strings.EqualFold(u.Host, base.Host) {
		return fmt.Errorf("mcp sse endpoint: 跨源端点被拒绝（host %q != %q）", u.Redacted(), base.Host)
	}
	return nil
}

func (c *Client) readLegacySSE(r *bufio.Reader) {
	defer close(c.streamDone)
	for {
		line, err := readBoundedLine(r, maxMCPSSELineBytes)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				select {
				case c.streamErr <- err:
				default:
				}
			}
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var response rpcResponse
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &response); err != nil || response.ID == 0 {
			continue
		}
		c.pendingMu.Lock()
		ch := c.pending[response.ID]
		delete(c.pending, response.ID)
		c.pendingMu.Unlock()
		if ch != nil {
			ch <- &response
		}
	}
}

func (c *Client) initialize(ctx context.Context) error {
	version := c.protocol
	if version == "" {
		version = protocolVersion
	}
	if _, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "artex", "version": "0.2"},
	}); err != nil {
		return err
	}
	return c.notify(ctx, "notifications/initialized", map[string]any{})
}

// Tools lists the server's tools and adapts them to CoreTools.
func (c *Client) Tools(ctx context.Context) ([]actool.CoreTool, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res struct {
		Tools []remoteTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	out := make([]actool.CoreTool, 0, len(res.Tools))
	for _, rt := range res.Tools {
		out = append(out, c.wrap(rt))
	}
	return out, nil
}

type remoteTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func (c *Client) wrap(rt remoteTool) actool.CoreTool {
	schema := rt.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	full := ToolName(c.server, rt.Name)
	return actool.Build(actool.Spec{
		Name:        full,
		Description: rt.Description,
		Schema:      schema,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.AskUser("call MCP tool " + full + "?")
		},
		Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var args any
			if len(in) > 0 {
				_ = json.Unmarshal(in, &args)
			}
			raw, err := c.call(ctx, "tools/call", map[string]any{"name": rt.Name, "arguments": args})
			if err != nil {
				return actool.Errorf("Error: " + err.Error()), nil
			}
			var res struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return actool.Errorf("Error: bad MCP response: " + err.Error()), nil
			}
			var text string
			for _, blk := range res.Content {
				text += blk.Text
			}
			// 与内置/自定义工具一致：超长输出走 Capture——按会话 MaxOutputChars（默认
			// 30000）截断，配了 ToolOutputDir 时全量溢写到磁盘只留 head + 指针，避免大
			// MCP 结果整段灌爆上下文。
			return actool.Result{Content: []llm.ContentBlock{llm.TextBlock(actool.Capture(tc, text))}, IsError: res.IsError}, nil
		},
	})
}

// Call invokes one tool and returns the concatenated text of its content blocks
// (ScopeSentry answers with a single JSON text block). Unlike the CoreTool wrapper
// from Tools(), this bypasses the agent permission (AskUser) layer — it is meant
// for backend batch jobs (e.g. asset sync) that call MCP tools programmatically.
func (c *Client) Call(ctx context.Context, tool string, args any) (string, error) {
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return "", err
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("bad MCP response: %w", err)
	}
	var text strings.Builder
	for _, blk := range res.Content {
		text.WriteString(blk.Text)
	}
	if res.IsError {
		return text.String(), fmt.Errorf("mcp tool %q error: %s", tool, text.String())
	}
	return text.String(), nil
}

// Close terminates the MCP session best-effort (DELETE with the session id, per the
// Streamable HTTP spec). Servers that don't track sessions simply ignore it.
func (c *Client) Close() error {
	if c.legacySSE {
		if c.streamCancel != nil {
			c.streamCancel()
		}
		if c.streamBody != nil {
			_ = c.streamBody.Close()
		}
		select {
		case <-c.streamDone:
		case <-time.After(time.Second):
		}
		c.closeIdleConns()
		return nil
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid == "" {
		c.closeIdleConns()
		return nil
	}
	// MCP-CLOSE-BOUND-1：显式有界 ctx，不再依赖 120s Client.Timeout；
	// 到期取消会中止请求与底层连接 goroutine，错误只记日志不阻断关闭。
	closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(closeCtx, http.MethodDelete, c.url, nil)
	if err != nil {
		log.Printf("[mcphttp] 构造关闭会话请求失败（忽略）: server=%s err=%v", c.server, err)
		c.closeIdleConns()
		return nil
	}
	req.Header.Set("Mcp-Session-Id", sid)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if resp, err := doRequest(c.http, req); err == nil {
		// 立即 cancel：即使服务端响应体挂住，Body.Close 也不会拖过预算。
		cancel()
		_ = resp.Body.Close()
	} else {
		log.Printf("[mcphttp] 关闭会话失败（忽略）: server=%s err=%v", c.server, err)
	}
	c.closeIdleConns()
	return nil
}

func (c *Client) closeIdleConns() {
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// --- JSON-RPC over Streamable HTTP ---

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	resp, err := c.roundTrip(ctx, rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}, true)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("mcp: empty response for %s", method)
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	_, err := c.roundTrip(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params}, false)
	return err
}

// roundTrip POSTs one JSON-RPC frame. When expectResp is false (a notification) the
// server replies 202 Accepted with no body. Otherwise the reply is parsed from JSON
// or from an SSE stream, whichever the server chose.
func (c *Client) roundTrip(ctx context.Context, body rpcRequest, expectResp bool) (*rpcResponse, error) {
	if c.legacySSE {
		return c.legacyRoundTrip(ctx, body, expectResp)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	version := c.protocol
	if version == "" {
		version = protocolVersion
	}
	req.Header.Set("MCP-Protocol-Version", version)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	// A-13：凭据断路期在拨号前拒绝——不重试撞锁；响应状态码计入熔断
	// （401/403 累计、2xx 复位、其余码不改）。
	if !c.credAllow() {
		return nil, c.credDenied()
	}
	resp, err := doRequest(c.http, req)
	if err != nil {
		return nil, err
	}
	c.credRecord(resp.StatusCode)
	defer resp.Body.Close()

	// Capture the session id the server assigns on initialize.
	if sid == "" {
		if got := resp.Header.Get("Mcp-Session-Id"); got != "" {
			c.mu.Lock()
			c.sessionID = got
			c.mu.Unlock()
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp http %d: %s", resp.StatusCode, readSnippet(resp.Body))
	}
	if !expectResp {
		return nil, nil // notification — no JSON-RPC body to parse
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return parseSSE(resp.Body, body.ID)
	}
	var out rpcResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMCPJSONResponseBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("mcp: decode json response: %w", err)
	}
	return &out, nil
}

// legacyRoundTrip posts to the endpoint announced by GET /sse. The HTTP POST
// only acknowledges receipt; the JSON-RPC response arrives on the SSE stream.
func (c *Client) legacyRoundTrip(ctx context.Context, body rpcRequest, expectResp bool) (*rpcResponse, error) {
	// Serializing calls keeps the first implementation deterministic while the
	// shared SSE reader still handles asynchronous delivery.
	c.legacyMu.Lock()
	defer c.legacyMu.Unlock()

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var responseCh chan *rpcResponse
	if expectResp {
		responseCh = make(chan *rpcResponse, 1)
		c.pendingMu.Lock()
		c.pending[body.ID] = responseCh
		c.pendingMu.Unlock()
		defer func() {
			c.pendingMu.Lock()
			delete(c.pending, body.ID)
			c.pendingMu.Unlock()
		}()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messageURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	// A-13：凭据断路期在拨号前拒绝（同 Streamable HTTP 路径）。
	if !c.credAllow() {
		return nil, c.credDenied()
	}
	resp, err := doRequest(c.http, req)
	if err != nil {
		return nil, err
	}
	c.credRecord(resp.StatusCode)
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp sse http %d: %s", resp.StatusCode, readSnippet(resp.Body))
	}
	if !expectResp {
		return nil, nil
	}
	select {
	case response := <-responseCh:
		return response, nil
	case err := <-c.streamErr:
		return nil, fmt.Errorf("mcp sse stream: %w", err)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// parseSSE reads an SSE stream and returns the first data frame that is a JSON-RPC
// response matching wantID (server-to-client requests/notifications are skipped).
func parseSSE(r io.Reader, wantID int) (*rpcResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxMCPSSELineBytes)
	var dataBuf strings.Builder
	flush := func() (*rpcResponse, bool) {
		if dataBuf.Len() == 0 {
			return nil, false
		}
		payload := dataBuf.String()
		dataBuf.Reset()
		var out rpcResponse
		if err := json.Unmarshal([]byte(payload), &out); err != nil {
			return nil, false
		}
		if out.ID != wantID {
			return nil, false
		}
		return &out, true
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" { // event boundary
			if resp, ok := flush(); ok {
				return resp, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			part := strings.TrimSpace(line[len("data:"):])
			if dataBuf.Len()+len(part) > maxMCPSSEEventBytes {
				return nil, fmt.Errorf("mcp sse 事件缓冲超过 %d 字节上限", maxMCPSSEEventBytes)
			}
			dataBuf.WriteString(part)
		}
	}
	if resp, ok := flush(); ok {
		return resp, nil
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("mcp: no matching response in event stream")
}

func readSnippet(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 2048))
	return strings.TrimSpace(string(b))
}
