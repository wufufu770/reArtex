package tool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/norma/permission"
	"golang.org/x/net/html"
)

// WebFetchConfig tunes the network behavior of a WebFetch tool.
type WebFetchConfig struct {
	// Proxy, when set, routes requests through this http(s) proxy URL. Empty = direct.
	Proxy string
	// CACert, when set, is a path to a PEM CA certificate added to the system
	// trust pool. This lets WebFetch *verify* HTTPS fetched through a MITM/recording
	// proxy that re-signs certificates with its own CA — the proper alternative to
	// InsecureTLS, keeping verification on for every other connection. Preferred
	// over InsecureTLS; ignored when InsecureTLS is set.
	CACert string
	// InsecureTLS skips TLS certificate verification entirely (equivalent to
	// curl -k). A blunt fallback when no CA cert is available; prefer CACert.
	InsecureTLS bool
}

// NewWebFetch builds the WebFetch tool: fetches a URL over HTTP(S) and returns
// its content as Markdown (HTML is parsed and rendered; non-HTML is returned
// as-is). With extract=true it also appends a RECON section that preserves the
// signal HTML→Markdown normally discards — comments, <script> sources, inline
// endpoints, forms/inputs (including hidden) and meta tags — useful for security
// reconnaissance. cfg optionally routes requests through a proxy and/or skips
// TLS verification (see WebFetchConfig). It is network-facing, so it is not part
// of DefaultTools and requires permission to run.
func NewWebFetch(cfg WebFetchConfig) CoreTool {
	return Build(Spec{
		Name:        "WebFetch",
		Description: "Fetches an HTTP(S) HTML page, documentation page, or API response and returns it as Markdown. Do not use this tool for static assets, including JavaScript, CSS, source maps, images, fonts, audio, or video—even if their URLs are found in a fetched page or explicitly requested. Fetch the owning page instead. Set `extract=true` to list comments, scripts, stylesheets, endpoints, forms, links, and meta tags. Listed asset URLs are for inspection only and must not be fetched. Large responses may be truncated. This makes an external network request.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":     map[string]any{"type": "string", "description": "The absolute http(s) URL to fetch. JS/CSS/static-asset suffix URLs are not allowed."},
				"extract": map[string]any{"type": "boolean", "description": "When true, append a RECON section preserving HTML comments, <script src>, inline-script endpoints, forms/inputs (including hidden), links and meta tags. Default false."},
			},
			"required": []any{"url"},
		},
		// Network access is open-world: require approval rather than auto-allow.
		Permissions: func(_ context.Context, input json.RawMessage, _ permission.Context) permission.Decision {
			var in struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(input, &in)
			return permission.AskUser("fetch external URL: " + redactFetchURL(in.URL))
		},
		Run: webFetchRunner(cfg),
	})
}

const maxFetchBytes = 2 << 20 // 2 MiB

// reFetchURL 匹配错误正文里可能出现的完整 URL（用于就地脱敏）。
var reFetchURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// redactFetchURL 去掉 URL 的 userinfo / query / fragment（含空 query 的 '?'），
// 只保留 scheme/host/path。代理 URL 的 userinfo 带 SignEgressTaskToken，目标
// URL 可带 ?api_key=，二者都不得回显到错误结果或权限提示里。解析失败时返回
// 占位符，绝不回显原文。
func redactFetchURL(raw string) string {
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

// redactFetchText 对文本里出现的每个 URL 就地脱敏（覆盖 Go http/url.Error
// 内嵌的完整目标/代理 URL）。
func redactFetchText(s string) string {
	return reFetchURL.ReplaceAllStringFunc(s, func(m string) string {
		return redactFetchURL(strings.TrimRight(m, `.,;:!)]}'"`))
	})
}

// newFetchClient returns an HTTP client honoring the proxy / TLS config.
//
// Configuration failures are not fatal here: WebSearch shares this constructor
// and keeps its historical best-effort behavior. WebFetch uses newFetchSetup,
// which remembers the failure and refuses the call instead of silently going
// direct.
func newFetchClient(cfg WebFetchConfig) *http.Client {
	return newFetchSetup(cfg).client
}

// fetchSetup is the network configuration of one WebFetch/WebSearch instance.
//
// proxyErr / caErr record configuration failures instead of swallowing them:
// a proxy URL that cannot be parsed must never degrade into a direct
// connection (that would silently bypass the recording/scope proxy), and an
// unusable CA file must fail HTTPS loudly instead of falling back to system
// roots and surfacing as a confusing TLS error.
type fetchSetup struct {
	client         *http.Client
	proxyErr       error
	caErr          error
	proxyHostGuard bool // 代理路径：拨号守卫看不见真实目标，按 URL 字面预检
}

func newFetchSetup(cfg WebFetchConfig) fetchSetup {
	s := fetchSetup{client: &http.Client{CheckRedirect: wfCheckRedirect}}
	tr := &http.Transport{}
	proxyOK := false
	if cfg.Proxy != "" {
		pu, err := url.Parse(cfg.Proxy)
		if err != nil || pu.Scheme == "" || pu.Host == "" {
			if err == nil {
				err = errors.New("缺少 scheme 或主机")
			}
			s.proxyErr = fmt.Errorf("代理地址 %q 无效: %v", redactFetchURL(cfg.Proxy), redactFetchText(err.Error()))
		} else {
			tr.Proxy = http.ProxyURL(pu)
			proxyOK = true
			s.proxyHostGuard = true
		}
	}
	switch {
	case cfg.InsecureTLS:
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	case cfg.CACert != "":
		// Trust the proxy's CA in addition to the system roots, so certs it
		// re-signs verify while every other connection stays fully checked.
		pem, err := os.ReadFile(cfg.CACert)
		if err != nil {
			s.caErr = fmt.Errorf("CA 证书 %q 读取失败: %v", cfg.CACert, err)
		} else {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				s.caErr = fmt.Errorf("CA 证书 %q 不含可用的 PEM 证书", cfg.CACert)
			} else {
				tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		}
	}
	if proxyOK {
		// 代理路径：不能清 Proxy（清了就退化成直连，违背录制代理契约）。
		// 目标主机由 wfCheckURLHost 逐请求预检，重定向由 wfCheckRedirect 约束。
		s.client.Transport = tr
	} else {
		// 直连（或代理配置失败 fail-closed）：清 Proxy 避免环境代理绕过
		// 拨号守卫，挂 ResolveOnce + Control 段守卫。
		s.client.Transport = wfGuardedTransport(tr)
	}
	return s
}

// ── 出网守卫（与 artex/netguard 的 AgentEgress 同口径）──────────────────
//
// norma 是独立 Go 模块，不能 import github.com/Autumn-27/artex/netguard；
// 这里落地同一判据（黑面单一口径 + ResolveOnce 拨号守卫 + 字面预检 +
// CheckRedirect），保证 WebFetch/WebSearch 直连与代理两路径都不把请求
// 送到链路本地/云元数据/环回等受限段，也不跟随跨主机跳转。

const (
	wfEgressEscapeEnv         = "ARTEX_AGENT_EGRESS_ALLOW_LOCAL"
	wfEgressLoopbackEscapeEnv = "ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK"
)

func wfEnvTruthy(name string) bool {
	v := strings.TrimSpace(os.Getenv(name))
	return v == "1" || strings.EqualFold(v, "true")
}

func wfEgressEscaped() bool   { return wfEnvTruthy(wfEgressEscapeEnv) }
func wfLoopbackEscaped() bool { return wfEnvTruthy(wfEgressLoopbackEscapeEnv) }

func wfNormalizeIP(ip net.IP) net.IP {
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

// wfForbiddenIP 对应 netguard.ForbiddenIP：任何逃生开关都不放开的恒拒黑面。
func wfForbiddenIP(ip net.IP) (string, bool) {
	if ip == nil {
		return "目标地址无法解析", true
	}
	ip = wfNormalizeIP(ip)
	if ip.IsLinkLocalUnicast() {
		return "链路本地地址（含云元数据端点 169.254.169.254，可读实例凭据）", true
	}
	if ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return "链路/接口本地组播地址", true
	}
	if ip.IsUnspecified() {
		return "未指定地址", true
	}
	if ip.IsMulticast() {
		return "组播地址", true
	}
	return "", false
}

func wfCheckForbiddenIP(ip net.IP) error {
	if reason, forbidden := wfForbiddenIP(ip); forbidden {
		return fmt.Errorf("拒绝访问受限地址 %s（%s；任何开关都不放开）", ip, reason)
	}
	return nil
}

// wfBlockedIP 对应 AgentEgress（AllowPrivate=true）：RFC1918 放行供内网测评，
// 环回由专用开关放开，恒拒黑面无条件拒绝。
func wfBlockedIP(ip net.IP) bool {
	if _, forbidden := wfForbiddenIP(ip); forbidden {
		return true
	}
	ip = wfNormalizeIP(ip)
	if ip.IsLoopback() {
		return !wfLoopbackEscaped()
	}
	return false
}

func wfDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("[WebFetch 出网] 无法解析目标地址 %q", host)
	}
	if err := wfCheckForbiddenIP(ip); err != nil {
		return fmt.Errorf("[WebFetch 出网] %w", err)
	}
	if wfEgressEscaped() {
		return nil
	}
	if wfBlockedIP(ip) {
		return fmt.Errorf("[WebFetch 出网] 拒绝连接 %s", ip)
	}
	return nil
}

// wfResolveOnceDialContext 对应 netguard.Policy.ResolveOnceDialContext：
// 解析一次，任一结果命中恒拒段即整体拒绝；挑第一个放行 IP 直连，
// Control 钩子复核最终建连地址（挡 DNS 重绑定）。
func wfResolveOnceDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	dial := func(target string) (net.Conn, error) {
		d := &net.Dialer{Timeout: 10 * time.Second, Control: wfDialControl}
		return d.DialContext(ctx, network, target)
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := wfCheckForbiddenIP(ip); err != nil {
			return nil, fmt.Errorf("[WebFetch 出网] %w", err)
		}
		return dial(addr)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("[WebFetch 出网] 解析 %q 失败: %w", host, err)
	}
	for _, r := range ips {
		if err := wfCheckForbiddenIP(r.IP); err != nil {
			return nil, fmt.Errorf("[WebFetch 出网] %q 解析结果命中恒拒段: %w", host, err)
		}
	}
	if wfEgressEscaped() {
		return dial(addr)
	}
	for _, r := range ips {
		if wfBlockedIP(r.IP) {
			continue
		}
		return dial(net.JoinHostPort(r.IP.String(), port))
	}
	return nil, fmt.Errorf("[WebFetch 出网] %q 解析出的 %d 个地址全部被拒", host, len(ips))
}

// wfGuardedTransport 对应 netguard.Policy.Transport：清 Proxy 防环境代理
// 绕过拨号守卫，并换上 ResolveOnce DialContext。
func wfGuardedTransport(base *http.Transport) *http.Transport {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport)
	}
	clone := base.Clone()
	clone.Proxy = nil
	clone.DialContext = wfResolveOnceDialContext
	return clone
}

// wfCheckURLHost 对应 netguard.Policy.CheckURLHost：仅字面主机判定，
// 用于目标由代理端解析、本进程拨号守卫看不见真实目的地的路径。
func wfCheckURLHost(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("[WebFetch 出网] URL 解析失败: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("[WebFetch 出网] URL 缺少主机名")
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := wfCheckForbiddenIP(ip); err != nil {
			return fmt.Errorf("[WebFetch 出网] %w", err)
		}
		if !wfEgressEscaped() && wfBlockedIP(ip) {
			return fmt.Errorf("[WebFetch 出网] 拒绝访问受限地址 %s", ip)
		}
		return nil
	}
	if !wfEgressEscaped() && (strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost")) {
		return fmt.Errorf("[WebFetch 出网] 拒绝访问 %q（如确需访问本机服务，设置 %s=1）", host, wfEgressLoopbackEscapeEnv)
	}
	return nil
}

// wfCheckRedirect 对应 netguard.Policy.CheckRedirect：拒绝跨主机跳转、
// https→明文降级，并在非 https 目标上剥离凭据头。
func wfCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("重定向次数过多")
	}
	if len(via) > 0 {
		first := via[0].URL
		if req.URL.Host != first.Host {
			return fmt.Errorf("[WebFetch 出网] 拒绝跨主机重定向（%s → %s）", first.Host, req.URL.Host)
		}
		if strings.EqualFold(first.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("[WebFetch 出网] 拒绝协议降级重定向（%s → %s）", first.Scheme, req.URL.Scheme)
		}
		if !strings.EqualFold(req.URL.Scheme, "https") && req.Header != nil {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("X-API-Key")
		}
	}
	return nil
}

// configErrFor reports whether rawURL must be refused because the network
// configuration is unusable. A proxy failure affects every scheme; a CA
// failure only matters for HTTPS (plain HTTP never does a TLS handshake).
func (s fetchSetup) configErrFor(rawURL string) (class string, err error) {
	if s.proxyErr != nil {
		return wfProxy, s.proxyErr
	}
	if s.caErr != nil && strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		return wfTLS, s.caErr
	}
	return "", nil
}

// WF_<CLASS> is the stable, machine-readable error taxonomy of WebFetch. The
// human-readable prefix ("Error fetching URL") stays; the class is appended in
// brackets so callers can aggregate failures without parsing prose.
const (
	wfURLScheme   = "WF_URL_SCHEME"
	wfStaticAsset = "WF_STATIC_ASSET"
	wfBadRequest  = "WF_BAD_REQUEST"
	wfDNS         = "WF_DNS"
	wfConnect     = "WF_CONNECT"
	wfTLS         = "WF_TLS"
	wfProxy       = "WF_PROXY"
	wfProxyDenied = "WF_PROXY_DENIED"
	wfEgressDeny  = "WF_EGRESS_DENY"
	wfTimeout     = "WF_TIMEOUT"
	wfCanceled    = "WF_CANCELED"
	wfRedirect    = "WF_REDIRECT"
	wfHTTPStatus  = "WF_HTTP_STATUS"
	wfRead        = "WF_READ"
	wfInternal    = "WF_INTERNAL"
	wfOK          = "ok"
)

// wfMeta is the machine-readable trailer every WebFetch result carries. One
// JSON object per call ⇒ callers can aggregate error classes without parsing
// prose.
type wfMeta struct {
	Class     string `json:"class"`
	Status    int    `json:"status"`
	Attempts  int    `json:"attempts"`
	MS        int64  `json:"ms"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated"`
}

func (m wfMeta) line() string {
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return "\n[WF_META] " + string(b)
}

const (
	defaultWebFetchTimeout = 30 * time.Second
	webFetchTimeoutEnv     = "NORMA_WEBFETCH_TIMEOUT_SEC"
	minWebFetchTimeoutSec  = 5
	maxWebFetchTimeoutSec  = 120
	// webFetchMaxAttempts bounds same-proxy retries: 2 total attempts, never a
	// direct attempt.
	webFetchMaxAttempts = 2
	// webFetchRetryDelay is the base backoff between same-proxy attempts
	// (jitter is added on top).
	webFetchRetryDelay = 200 * time.Millisecond
)

// webFetchTimeout reads NORMA_WEBFETCH_TIMEOUT_SEC (5..120 seconds, default
// 30). Out-of-range or unparsable values fall back to the default rather than
// being clamped: a typo should not silently become a 2-minute hang.
func webFetchTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(webFetchTimeoutEnv))
	if raw == "" {
		return defaultWebFetchTimeout
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < minWebFetchTimeoutSec || n > maxWebFetchTimeoutSec {
		return defaultWebFetchTimeout
	}
	return time.Duration(n) * time.Second
}

// wfFetchError builds a classified "Error fetching URL" result with its meta
// trailer. Cause text goes before the URL (see fetchErrCause).
func wfFetchError(class string, status, attempts, bytesRead int, truncated bool, started time.Time, format string, args ...any) Result {
	// Step3 P2：兜底脱敏 err/正文里可能内嵌的完整 URL；调用点另对 in.URL 显式脱敏。
	msg := "Error fetching URL [" + class + "]: " + redactFetchText(fmt.Sprintf(format, args...))
	msg += wfMeta{Class: class, Status: status, Attempts: attempts,
		MS: time.Since(started).Milliseconds(), Bytes: bytesRead, Truncated: truncated}.line()
	return Errorf(msg)
}

// wfInputError is wfFetchError for failures before any request is attempted;
// the historical "Error: " prefix of input validation stays.
func wfInputError(class string, started time.Time, format string, args ...any) Result {
	msg := "Error: " + fmt.Sprintf(format, args...)
	msg += wfMeta{Class: class, MS: time.Since(started).Milliseconds()}.line()
	return Errorf(msg)
}

// proxyLikelyErr reports whether a fetch error is the kind a recording/MITM proxy
// introduces — a closed tunnel (EOF / connection reset), a failed CONNECT, or a
// TLS/HTTP2 mismatch — so a direct (no-proxy) retry may succeed. Name-resolution
// failures and caller cancellation/timeout are target- or caller-side problems a
// direct retry won't fix, so those return false (no retry).
func proxyLikelyErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, n := range []string{"no such host", "context canceled", "context deadline", "timeout"} {
		if strings.Contains(s, n) {
			return false
		}
	}
	for _, p := range []string{
		"eof", "connection reset", "connection refused", "proxyconnect",
		"broken pipe", "forcibly closed", "malformed", "http2", "http/2",
		"tls:", "protocol error",
	} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// staticAssetExts are file extensions WebFetch refuses: linked resources (scripts,
// styles, source maps, images, fonts, media, wasm) that are not page content.
var staticAssetExts = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".css": true, ".map": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".webp": true, ".avif": true, ".ico": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".wasm": true, ".mp4": true, ".webm": true, ".mp3": true, ".wav": true, ".ogg": true,
}

// staticAssetExt returns the offending extension (with dot) if rawURL points at a
// static asset, or "" otherwise. The query string and fragment are ignored, so
// "/app.js?v=3" is still caught.
func staticAssetExt(rawURL string) string {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		path = u.Path
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:] // last segment only
	}
	dot := strings.LastIndexByte(path, '.')
	if dot < 0 {
		return ""
	}
	if ext := strings.ToLower(path[dot:]); staticAssetExts[ext] {
		return ext
	}
	return ""
}

func webFetchRunner(cfg WebFetchConfig) func(context.Context, json.RawMessage, *ToolContext) (Result, error) {
	setup := newFetchSetup(cfg)
	// direct is the no-proxy fallback used when a proxied fetch fails for a
	// proxy-caused reason (closed tunnel / failed CONNECT / TLS or HTTP2 mismatch):
	// it bypasses the configured proxy so a recording/MITM hiccup doesn't fail an
	// otherwise-reachable URL. nil when no proxy is configured (nothing to bypass).
	//
	// WHY IT IS OPT-IN (default off, fail-closed): the direct retry leaves the
	// machine with no task-identity token and no recording proxy on the path ⇒ the
	// request is neither scope-checked nor captured. A proxy hiccup would then
	// silently become an ungoverned egress path — exactly the failure mode the
	// egress-scope contract forbids ("a proxy that is down must deny, not bypass").
	// Scope rejection itself never reaches this branch: the proxy answers with an
	// HTTP status, while proxyLikelyErr only matches transport-level errors.
	// Set NORMA_WEBFETCH_DIRECT_FALLBACK=1 to opt in explicitly.
	var direct *http.Client
	if cfg.Proxy != "" && webFetchDirectFallbackEnabled() {
		direct = newFetchClient(WebFetchConfig{InsecureTLS: cfg.InsecureTLS})
	}
	return func(ctx context.Context, input json.RawMessage, _ *ToolContext) (Result, error) {
		started := time.Now()
		var in struct {
			URL     string `json:"url"`
			Extract bool   `json:"extract"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return wfInputError(wfBadRequest, started, "%v", err), nil
		}
		if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
			return wfInputError(wfURLScheme, started, "url must start with http:// or https://"), nil
		}
		if ext := staticAssetExt(in.URL); ext != "" {
			return wfInputError(wfStaticAsset, started, "WebFetch does not fetch static assets (%s file). It reads HTML pages, documentation, and API responses — not linked resources like scripts, styles, images, or fonts. Fetch the page that references this asset instead.", ext), nil
		}
		// A broken proxy/CA configuration is reported on every call and never
		// degrades into a direct connection.
		if class, cerr := setup.configErrFor(in.URL); cerr != nil {
			return wfFetchError(class, 0, 0, 0, false, started,
				"配置错误，拒绝直连: %v (url: %s)", cerr, redactFetchURL(in.URL)), nil
		}
		// 代理路径：目标由代理端解析，拨号守卫只能看见代理地址；
		// 按字面主机预检，受限段在发出代理请求前即 fail-closed 拒绝。
		if setup.proxyHostGuard {
			if err := wfCheckURLHost(in.URL); err != nil {
				return wfFetchError(wfEgressDeny, 0, 0, 0, false, started,
					"出网守卫拒绝: %v (url: %s)", err, redactFetchURL(in.URL)), nil
			}
		}
		cctx, cancel := context.WithTimeout(ctx, webFetchTimeout())
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, in.URL, nil)
		if err != nil {
			return wfFetchError(wfBadRequest, 0, 0, 0, false, started, "%v (url: %s)", err, redactFetchURL(in.URL)), nil
		}
		req.Header.Set("user-agent", "norma/0.4")
		resp, attempts, err := doFetchWithRetry(cctx, setup.client, req)
		// One direct retry when the proxied attempt failed for a proxy-caused
		// reason. A non-proxy error (bad host, caller timeout/cancel) is returned
		// as-is — a direct retry wouldn't fix it. The direct response is NOT
		// captured by the proxy.
		if err != nil && direct != nil && directFallbackEligible(err) {
			if r2, e2 := http.NewRequestWithContext(cctx, http.MethodGet, in.URL, nil); e2 == nil {
				r2.Header.Set("user-agent", "norma/0.4")
				attempts++
				if resp2, err2 := direct.Do(r2); err2 == nil {
					resp, err = resp2, nil
				} else {
					err = err2 // surface the direct failure (more representative of the target)
				}
			}
		}
		if err != nil {
			return wfFetchError(classifyFetchErr(err), 0, attempts, 0, false, started,
				"%s (url: %s)", fetchErrCause(err), redactFetchURL(in.URL)), nil
		}
		defer resp.Body.Close()

		// 4xx/5xx are failures, not content. Read a bounded body so the status
		// page (and any egress-denial marker) stays visible in the result.
		if resp.StatusCode >= 400 {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4096))
			class := wfHTTPStatus
			reason := strings.TrimSpace(resp.Header.Get("X-Artex-Egress-Reason"))
			switch {
			case resp.StatusCode == http.StatusProxyAuthRequired:
				class = wfProxyDenied
			case reason != "" || strings.Contains(string(body), "出网被任务范围拦截"):
				class = wfEgressDeny
			}
			detail := oneLine(string(body), 600)
			if detail == "" {
				detail = http.StatusText(resp.StatusCode)
			}
			if reason != "" {
				detail = "reason=" + reason + "; " + detail
			}
			if rerr != nil {
				detail += fmt.Sprintf("（读取正文失败: %v）", rerr)
			}
			return wfFetchError(class, resp.StatusCode, attempts, len(body), false, started,
				"HTTP %d %s: %s (url: %s)", resp.StatusCode, http.StatusText(resp.StatusCode), detail, redactFetchURL(in.URL)), nil
		}

		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes+1))
		byteTruncated := false
		if len(body) > maxFetchBytes {
			body = body[:maxFetchBytes]
			byteTruncated = true
		}
		if rerr != nil {
			return wfFetchError(wfRead, resp.StatusCode, attempts, len(body), byteTruncated, started,
				"读取正文失败（已读 %d 字节）: %v (url: %s)", len(body), rerr, redactFetchURL(in.URL)), nil
		}

		header := fmt.Sprintf("[%d %s] %s\n", resp.StatusCode, http.StatusText(resp.StatusCode), redactFetchURL(in.URL))
		// Cheap fingerprint signal that HTML→Markdown would otherwise hide.
		if sv := resp.Header.Get("Server"); sv != "" {
			header += "Server: " + sv + "\n"
		}
		if xp := resp.Header.Get("X-Powered-By"); xp != "" {
			header += "X-Powered-By: " + xp + "\n"
		}

		var out string
		if strings.Contains(strings.ToLower(resp.Header.Get("content-type")), "html") {
			doc, perr := html.Parse(strings.NewReader(string(body)))
			if perr != nil { // html.Parse is lenient; this is effectively unreachable
				out = string(body)
			} else {
				out = htmlToMarkdown(doc)
				if in.Extract {
					if recon := extractRecon(doc); recon != "" {
						out += "\n\n" + recon
					}
				}
			}
		} else {
			out = string(body)
		}
		raw := header + strings.TrimSpace(out)
		rendered := truncate(raw, 50000)
		meta := wfMeta{
			Class:     wfOK,
			Status:    resp.StatusCode,
			Attempts:  attempts,
			MS:        time.Since(started).Milliseconds(),
			Bytes:     len(body),
			Truncated: byteTruncated || len(rendered) < len(raw),
		}
		return Text(strings.TrimRight(rendered, "\n") + meta.line()), nil
	}
}

// doFetchWithRetry runs at most webFetchMaxAttempts GET attempts through the
// SAME client (same proxy): a proxy hiccup must not silently become a direct
// connection. Only transient transport failures (EOF/reset) and 502/503/504
// gateway statuses are retried; a scope denial (403), a timeout or a caller
// cancellation is final.
func doFetchWithRetry(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, int, error) {
	attempts := 0
	for {
		attempts++
		resp, err := client.Do(req)
		if attempts >= webFetchMaxAttempts || !webFetchRetryable(ctx, req, resp, err) {
			return resp, attempts, err
		}
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
		delay := webFetchRetryDelay + time.Duration(rand.Int63n(int64(100*time.Millisecond)))
		select {
		case <-ctx.Done():
			return nil, attempts, ctx.Err()
		case <-time.After(delay):
		}
		// Fresh request per attempt: a sent request carries per-attempt state.
		next, rerr := http.NewRequestWithContext(ctx, req.Method, req.URL.String(), nil)
		if rerr != nil {
			return nil, attempts, rerr
		}
		next.Header = req.Header.Clone()
		req = next
	}
}

// webFetchRetryable is the retry predicate: GET only, caller context still
// live, and either a transient transport error or a 502/503/504 response.
func webFetchRetryable(ctx context.Context, req *http.Request, resp *http.Response, err error) bool {
	if ctx.Err() != nil || req.Method != http.MethodGet {
		return false
	}
	if err != nil {
		return transientTransportErr(err)
	}
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// transientTransportErr matches the transport failures a proxy restart
// produces: EOF / connection reset. Timeouts, DNS and cancellation are
// excluded (a retry cannot fix them).
func transientTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "connection reset") || strings.HasSuffix(s, " eof")
}

// classifyFetchErr maps a transport-level fetch error onto the stable WF_*
// taxonomy. It prefers errors.Is/As over string matching; the string cases are
// the finite set Go's HTTP stack leaves untyped.
func classifyFetchErr(err error) string {
	if err == nil {
		return wfInternal
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return wfTimeout
	}
	if errors.Is(err, context.Canceled) {
		return wfCanceled
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return wfDNS
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return wfTimeout
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return wfTLS
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return wfTLS
	}
	var unknownAuth x509.UnknownAuthorityError
	if errors.As(err, &unknownAuth) {
		return wfTLS
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return wfTLS
	}
	var invalidCert x509.CertificateInvalidError
	if errors.As(err, &invalidCert) {
		return wfTLS
	}
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "proxy authentication"), strings.Contains(s, "407 proxy"),
		strings.Contains(s, " 407 "):
		return wfProxyDenied
	case strings.Contains(s, "proxyconnect"):
		return wfProxy
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return wfConnect
	}
	switch {
	case strings.Contains(s, "stopped after") && strings.Contains(s, "redirect"):
		return wfRedirect
	case strings.Contains(s, "no such host"):
		return wfDNS
	case strings.Contains(s, "tls:"), strings.Contains(s, "x509:"):
		return wfTLS
	case strings.Contains(s, "connection refused"):
		return wfConnect
	case strings.Contains(s, "connection reset"), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return wfConnect
	case strings.Contains(s, "malformed http"), strings.Contains(s, "protocol error"):
		return wfProxy
	case strings.Contains(s, "拒绝访问受限地址"), strings.Contains(s, "恒拒段"),
		strings.Contains(s, "拒绝连接"), strings.Contains(s, "地址全部被拒"),
		strings.Contains(s, "拒绝跨主机重定向"), strings.Contains(s, "拒绝协议降级重定向"):
		return wfEgressDeny
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Op == "parse" {
		return wfBadRequest
	}
	return wfInternal
}

// fetchErrCause strips Go's `Get "<url>": ` wrapper so the cause comes before
// the URL in the result line (the URL is appended once, at the end).
func fetchErrCause(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err.Error()
	}
	return err.Error()
}

// directFallbackEligible reports whether the opt-in no-proxy retry may run.
// Authentication failures (401/403/407/Forbidden/Proxy Authentication) are
// never retried directly: the proxy is answering, and bypassing it would turn
// a scope or credential denial into ungoverned egress.
func directFallbackEligible(err error) bool {
	if !proxyLikelyErr(err) {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, n := range []string{"401", "403", "407", "forbidden", "proxy authentication"} {
		if strings.Contains(s, n) {
			return false
		}
	}
	return true
}

var (
	reWS         = regexp.MustCompile(`[ \t]+`)
	reLineTrim   = regexp.MustCompile(` *\n *`) // strip spaces hugging a newline
	reBlankLines = regexp.MustCompile(`\n{2,}`) // collapse blank lines → one newline
	// reEndpoint matches quoted absolute URLs and root-relative paths in inline JS.
	reEndpoint = regexp.MustCompile("[\"'`](https?://[^\"'`\\s]+|/[A-Za-z0-9._~$&'()*+,;=:@%/?#\\[\\]-]{2,})[\"'`]")
)

// skipMarkdown are elements whose subtree carries no readable prose.
var skipMarkdown = map[string]bool{"script": true, "style": true, "noscript": true, "svg": true, "template": true}

// htmlToMarkdown renders the visible content of a parsed document as Markdown.
// Text nodes are already entity-decoded by the parser, so no unescaping is needed.
func htmlToMarkdown(doc *html.Node) string {
	var b strings.Builder
	renderNode(&b, doc)
	s := reWS.ReplaceAllString(b.String(), " ")
	s = reLineTrim.ReplaceAllString(s, "\n")   // drop indentation / trailing spaces per line
	s = reBlankLines.ReplaceAllString(s, "\n") // no blank lines — compact, token-lean output
	return strings.TrimSpace(s)
}

func renderNode(b *strings.Builder, n *html.Node) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(strings.ReplaceAll(n.Data, "\n", " "))
		return
	case html.ElementNode:
		if skipMarkdown[n.Data] {
			return
		}
	default:
		if n.Type != html.DocumentNode {
			return
		}
	}
	tag := ""
	if n.Type == html.ElementNode {
		tag = n.Data
	}
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		b.WriteString("\n\n" + strings.Repeat("#", int(tag[1]-'0')) + " ")
		renderChildren(b, n)
		b.WriteString("\n\n")
	case "title":
		b.WriteString("\n\n# ")
		renderChildren(b, n)
		b.WriteString("\n\n")
	case "p", "div", "section", "article", "header", "footer", "main", "ul", "ol", "table", "tr", "blockquote":
		b.WriteString("\n\n")
		renderChildren(b, n)
		b.WriteString("\n\n")
	case "br":
		b.WriteString("\n")
	case "hr":
		b.WriteString("\n\n---\n\n")
	case "li":
		b.WriteString("\n- ")
		renderChildren(b, n)
	case "a":
		var inner strings.Builder
		renderChildren(&inner, n)
		text := strings.TrimSpace(inner.String())
		if href := attr(n, "href"); href != "" && text != "" {
			fmt.Fprintf(b, "[%s](%s)", text, href)
		} else {
			b.WriteString(text)
		}
	case "img":
		if src := attr(n, "src"); src != "" {
			fmt.Fprintf(b, "![%s](%s)", attr(n, "alt"), src)
		}
	case "strong", "b":
		b.WriteString("**")
		renderChildren(b, n)
		b.WriteString("**")
	case "em", "i":
		b.WriteString("*")
		renderChildren(b, n)
		b.WriteString("*")
	case "code":
		b.WriteString("`")
		renderChildren(b, n)
		b.WriteString("`")
	case "pre":
		var inner strings.Builder
		textOnly(&inner, n)
		b.WriteString("\n\n```\n" + strings.TrimSpace(inner.String()) + "\n```\n\n")
	default:
		renderChildren(b, n)
	}
}

func renderChildren(b *strings.Builder, n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderNode(b, c)
	}
}

// extractRecon walks the document for security-relevant signal that Markdown
// rendering drops: comments, script sources, inline endpoints, forms, meta, links.
func extractRecon(doc *html.Node) string {
	var comments, scriptSrcs, inlineEndpoints, forms, metas, links []string
	seenLink := map[string]bool{}

	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.CommentNode:
			if c := oneLine(n.Data, 300); c != "" {
				comments = append(comments, c)
			}
		case html.ElementNode:
			switch n.Data {
			case "script":
				if src := attr(n, "src"); src != "" {
					scriptSrcs = append(scriptSrcs, src)
				} else {
					var body strings.Builder
					textOnly(&body, n)
					for _, m := range reEndpoint.FindAllStringSubmatch(body.String(), 40) {
						inlineEndpoints = append(inlineEndpoints, m[1])
					}
				}
			case "form":
				forms = append(forms, describeForm(n))
			case "meta":
				name := attr(n, "name")
				if name == "" {
					name = attr(n, "property")
				}
				if content := attr(n, "content"); name != "" && content != "" {
					metas = append(metas, name+"="+oneLine(content, 120))
				}
			case "a", "link":
				if h := attr(n, "href"); h != "" && !seenLink[h] {
					seenLink[h] = true
					links = append(links, h)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	var b strings.Builder
	b.WriteString("=== RECON ===")
	reconSection(&b, "COMMENTS", comments)
	reconSection(&b, "SCRIPTS (src)", dedup(scriptSrcs))
	reconSection(&b, "INLINE ENDPOINTS", dedup(inlineEndpoints))
	reconSection(&b, "FORMS", forms)
	reconSection(&b, "META", metas)
	reconSection(&b, "LINKS", capSlice(links, 100))
	if b.Len() == len("=== RECON ===") {
		return "" // nothing worth reporting
	}
	return b.String()
}

// describeForm summarizes a <form> as "METHOD action → name(type[=value]) …".
// Hidden inputs keep their value (CSRF tokens, parameter defaults matter in recon).
func describeForm(form *html.Node) string {
	method := strings.ToUpper(attr(form, "method"))
	if method == "" {
		method = "GET"
	}
	var inputs []string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "input", "textarea", "select":
				typ := attr(n, "type")
				if typ == "" {
					typ = n.Data
				}
				desc := attr(n, "name") + "(" + typ
				if typ == "hidden" {
					if v := attr(n, "value"); v != "" {
						desc += "=" + oneLine(v, 60)
					}
				}
				inputs = append(inputs, desc+")")
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(form)
	return fmt.Sprintf("%s %s → %s", method, attr(form, "action"), strings.Join(inputs, " "))
}

// --- small helpers ---

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func textOnly(b *strings.Builder, n *html.Node) {
	if n.Type == html.TextNode {
		b.WriteString(n.Data)
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		textOnly(b, c)
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

func reconSection(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString("\n\n## " + title + "\n")
	for _, it := range items {
		b.WriteString("- " + it + "\n")
	}
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	out := in[:0:0]
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func capSlice(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return append(in[:n:n], fmt.Sprintf("… (%d more)", len(in)-n))
}

// webFetchDirectFallbackEnabled reports whether the no-proxy retry is allowed.
//
// Default OFF: the direct retry bypasses the recording proxy, so the request
// leaves the machine with no task-identity token — neither scope-checked nor
// captured. Set NORMA_WEBFETCH_DIRECT_FALLBACK=1 to opt in explicitly.
func webFetchDirectFallbackEnabled() bool {
	v := strings.TrimSpace(os.Getenv("NORMA_WEBFETCH_DIRECT_FALLBACK"))
	return v == "1" || strings.EqualFold(v, "true")
}
