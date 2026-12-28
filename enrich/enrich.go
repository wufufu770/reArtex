// Package enrich is the engine-side (non-AI) asset auto-completion layer described
// in docs/资产模型与自动关联设计.md §5: an async worker pool that resolves domains
// (dnsx) and probes web assets (HTTP, through the recording proxy) and writes the
// results back into the asset graph — creating IP/port nodes, resolves/exposes
// edges, and filling attrs.dns / attrs.http. DNS is ungated; HTTP probing is gated
// by RoE (§5.2).
package enrich

import (
	"context"
	"crypto/tls"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/netguard"
	"github.com/Autumn-27/artex/traffic"

	"github.com/miekg/dns"
	"github.com/projectdiscovery/dnsx/libs/dnsx"
)

type jobKind int

const (
	jobDNS  jobKind = iota // resolve a domain
	jobHTTP                // probe a web asset (site)
)

type job struct {
	kind jobKind
	id   int64  // asset id (domain for DNS, site for HTTP)
	arg  string // host (DNS) or url (HTTP)
}

// engineCore owns the resolver, the proxy selector, and the worker pool.
// Worker goroutines hold only this core — never the *Engine handle — so a dropped
// Engine can be finalized and its workers shut down instead of leaking forever.
type engineCore struct {
	as     *db.AssetStore
	resolv *dnsx.DNSX
	proxy  func() string
	sem    chan struct{} // 出网探测并发上限（独立于 worker 数）

	jobs        chan job
	coolMu      sync.Mutex
	cool        map[string]time.Time // dedup/cooldown: "kind:id" -> time.Time (last run)
	coolSweptAt time.Time
	once        sync.Once
	closed      chan struct{}
}

// Engine is the public handle to the enrichment worker pool.
type Engine struct {
	core *engineCore
}

const (
	cooldown    = 5 * time.Minute
	httpTimeout = 12 * time.Second
	queueSize   = 1024
	// 单探测递增超时（4s → 8s → 12s）与有界重试：慢目标不留长连接占满 worker。
	maxProbeAttempts    = 3
	probeRetryBackoff   = 250 * time.Millisecond
	maxProbeConcurrency = 8
	maxProbeBody        = 1 << 20 // 1 MiB 响应体上界
	// coolMaxEntries bounds the cooldown map in long-running processes: assets
	// come and go, but expired entries were never deleted before.
	coolMaxEntries = 4096
)

// enrichEgress 是引擎侧资产探测的出网口径。资产库中的渗透目标常为 RFC1918
// 私网，故 AllowPrivate=true；但环回与 ForbiddenIP 恒拒黑面（169.254.169.254
// 等云元数据端点）默认拒绝，任何开关都不放开黑面。
var enrichEgress = netguard.Policy{
	Name:              "enrich 资产探测",
	AllowPrivate:      true,
	EscapeEnv:         "ARTEX_ENRICH_EGRESS_ALLOW_LOCAL",
	LoopbackEscapeEnv: "ARTEX_ENRICH_EGRESS_ALLOW_LOOPBACK",
}

// enrichPlatformChannel 是平台通道白名单（traffic/platform_channels.go、
// ARTEX_PLATFORM_CHANNELS 启动期装载）中登记的「enrich」无任务通道名。
// 头部只是声明、不是防伪边界：放行裁决取决于 operator 为该通道登记的最小主机表；
// 本处不写任何通配/全放主机、不放宽 MITM 出网闸、不伪造任务范围身份。
const (
	platformChannelHeader = "X-Artex-Channel"
	enrichPlatformChannel = "enrich"
)

// channelTransport 在请求发出前注入平台通道声明头。
// 明文代理请求与 CONNECT 隧道分别由 RoundTrip 和 Transport.ProxyConnectHeader
// 覆盖（Go 不会把内层请求头复制到 CONNECT）。
type channelTransport struct {
	base    http.RoundTripper
	channel string
}

func (t channelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set(platformChannelHeader, t.channel)
	return t.base.RoundTrip(out)
}

func (t channelTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// New builds the engine. proxy() returns the recording-proxy address to route HTTP
// probes through (so they land in the traffic store), evaluated per request so the
// runtime traffic-capture toggle takes effect live; "" = direct. Returns a usable
// engine even if the resolver fails to init (DNS becomes a no-op).
// Callers should call Close on shutdown; a finalizer is registered as a fallback
// so abandoned engines still stop their worker goroutines.
func New(as *db.AssetStore, proxy func() string, workers int) *Engine {
	if workers <= 0 {
		workers = 4
	}
	if workers > maxProbeConcurrency {
		workers = maxProbeConcurrency
	}
	resolv, err := dnsx.New(dnsx.Options{
		BaseResolvers: dnsx.DefaultResolvers,
		MaxRetries:    3,
		QuestionTypes: []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME},
		Timeout:       4 * time.Second,
	})
	if err != nil {
		log.Printf("[enrich] dnsx 初始化失败，DNS 解析停用：%v", err)
		resolv = nil
	}
	c := &engineCore{
		as:     as,
		resolv: resolv,
		proxy:  proxy,
		sem:    make(chan struct{}, maxProbeConcurrency),
		jobs:   make(chan job, queueSize),
		cool:   map[string]time.Time{},
		closed: make(chan struct{}),
	}
	for i := 0; i < workers; i++ {
		go c.worker()
	}
	e := &Engine{core: c}
	// 兜底收口：workers 只持有 core，不持有 Engine ⇒ Engine 不可达时最终器
	// 触发 Close() 关停 worker；显式 Close() 仍然幂等且立即生效。
	runtime.SetFinalizer(e, func(eng *Engine) { eng.Close() })
	return e
}

// buildClient returns a single-attempt HTTP client for an asset probe.
//
// Direct mode wraps netguard's ResolveOnceDialContext + dial Control (ForbiddenIP
// 恒拒黑面、环回取舍、DNS 重绑定防护). Proxy mode preserves the recording/global
// proxy semantics; the dial guard only sees the proxy address there, so doHTTP
// performs CheckDestination + CheckURLHost on the real target before dialing.
// TLS verification stays off (MITM proxy re-signs; pentest targets are often
// self-signed) and redirects are never followed, keeping probes within one hop.
// Requests carry the registered platform channel declaration so capture-proxy
// egress gating can match the operator-configured minimal host table.
func buildClient(proxyAddr string, timeout time.Duration) *http.Client {
	base := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 8 * time.Second,
	}
	var tr *http.Transport
	if strings.TrimSpace(proxyAddr) == "" {
		tr = enrichEgress.Transport(base)
	} else {
		pu, err := url.Parse(strings.TrimSpace(proxyAddr))
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https" && pu.Scheme != "socks5") {
			return nil // 代理配置非法 → fail-closed，不回退直连
		}
		tr = base
		tr.Proxy = http.ProxyURL(pu)
		// HTTPS 经 HTTP 代理的 CONNECT 由代理的 authProxy 闸判定，必须带通道声明；
		// 未被 operator 登记或主机不在最小主机表内仍由出网闸拒绝（fail-closed）。
		tr.ProxyConnectHeader = http.Header{platformChannelHeader: []string{enrichPlatformChannel}}
	}
	return &http.Client{
		Transport: channelTransport{base: tr, channel: enrichPlatformChannel},
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// probeTimeout 按重试次数递增单次请求超时（上限 httpTimeout）。
func probeTimeout(attempt int) time.Duration {
	if attempt <= 0 {
		return 4 * time.Second
	}
	if d := time.Duration(attempt+1) * 4 * time.Second; d < httpTimeout {
		return d
	}
	return httpTimeout
}

// ResolveDomain enqueues a DNS resolution for a domain asset (ungated). host is the
// FQDN. No-op for an empty engine.
func (e *Engine) ResolveDomain(id int64, host string) {
	if e == nil || e.core == nil {
		return
	}
	e.core.enqueue(job{jobDNS, id, host})
}

// ProbeSite enqueues an HTTP probe for a web-asset (site). rawURL is the site URL.
func (e *Engine) ProbeSite(id int64, rawURL string) {
	if e == nil || e.core == nil {
		return
	}
	e.core.enqueue(job{jobHTTP, id, rawURL})
}

func (c *engineCore) enqueue(j job) {
	if c == nil || id0(j.id) || j.arg == "" {
		return
	}
	select {
	case c.jobs <- j:
	default: // queue full → drop (best-effort enrichment)
		log.Printf("[enrich] 队列已满，丢弃任务 kind=%d id=%d", j.kind, j.id)
	}
}

func id0(id int64) bool { return id <= 0 }

// Close stops the workers (idempotent).
func (e *Engine) Close() {
	if e == nil || e.core == nil {
		return
	}
	e.core.once.Do(func() { close(e.core.closed) })
}

func (c *engineCore) worker() {
	for {
		select {
		case <-c.closed:
			return
		case j := <-c.jobs:
			if c.onCooldown(j) {
				continue
			}
			switch j.kind {
			case jobDNS:
				c.doDNS(j.id, j.arg)
			case jobHTTP:
				c.doHTTP(j.id, j.arg)
			}
		}
	}
}

// onCooldown returns true (skip) if this (kind,id) ran within the cooldown window.
// Expired entries are swept on write and the map is hard-capped at coolMaxEntries,
// so long-running engines cannot accumulate one key per asset ever created.
func (c *engineCore) onCooldown(j job) bool {
	key := string(rune(j.kind)) + ":" + itoa(j.id)
	now := time.Now()
	c.coolMu.Lock()
	defer c.coolMu.Unlock()
	if c.cool == nil {
		c.cool = map[string]time.Time{}
	}
	if t, ok := c.cool[key]; ok && now.Sub(t) < cooldown {
		return true
	}
	c.sweepCoolLocked(now)
	c.cool[key] = now
	return false
}

// sweepCoolLocked removes entries past the cooldown window (TTL) and, if still
// over capacity, evicts the oldest ones. Caller must hold c.coolMu.
func (c *engineCore) sweepCoolLocked(now time.Time) {
	if now.Sub(c.coolSweptAt) >= cooldown || len(c.cool) >= coolMaxEntries {
		for k, t := range c.cool {
			if now.Sub(t) >= cooldown {
				delete(c.cool, k)
			}
		}
		c.coolSweptAt = now
	}
	if len(c.cool) < coolMaxEntries {
		return
	}
	type entry struct {
		key string
		at  time.Time
	}
	entries := make([]entry, 0, len(c.cool))
	for k, t := range c.cool {
		entries = append(entries, entry{key: k, at: t})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	cut := len(entries) - (coolMaxEntries - 1)
	for _, item := range entries[:cut] {
		delete(c.cool, item.key)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// ---- DNS ----

func (c *engineCore) doDNS(id int64, host string) {
	if c.resolv == nil {
		return
	}
	data, err := c.resolv.QueryMultiple(host)
	if err != nil || data == nil {
		return
	}
	ips := uniq(append(append([]string{}, data.A...), data.AAAA...))
	// Upsert resolved IPs into the asset store.
	for _, ip := range ips {
		_, _ = c.as.UpsertIP(db.UpsertIPReq{
			IP:           ip,
			BoundDomains: []string{host},
		})
	}
	// Record A records as subdomains if host looks like a subdomain.
	for _, a := range data.A {
		_, _ = c.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "A",
			RecordValue: []string{a},
		})
	}
	for _, aaaa := range data.AAAA {
		_, _ = c.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "AAAA",
			RecordValue: []string{aaaa},
		})
	}
	for _, cname := range data.CNAME {
		_, _ = c.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "CNAME",
			RecordValue: []string{cname},
		})
	}
}

// ---- HTTP probe ----

var reTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

func (c *engineCore) doHTTP(id int64, rawURL string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return // 拒绝非 http(s)/缺主机/内嵌凭据的资产 URL
	}
	host := u.Hostname()
	proxyAddr := ""
	if c.proxy != nil {
		proxyAddr = strings.TrimSpace(c.proxy())
	}
	ctx := context.Background()
	// 前置目的地守卫：解析结果不得命中 ForbiddenIP 恒拒黑面（含云元数据），
	// 字面环回/localhost 亦拒绝；走代理时这是权威判据（拨号守卫只能看到代理）。
	if err := enrichEgress.CheckDestination(ctx, host); err != nil {
		return
	}
	if err := enrichEgress.CheckURLHost(u.String()); err != nil {
		return
	}

	// 并发上限 + 递增超时有界重试，避免慢目标打满出网。
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-c.closed:
		return
	}
	var resp *http.Response
	for attempt := 0; attempt < maxProbeAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-c.closed:
				return
			case <-time.After(time.Duration(attempt) * probeRetryBackoff):
			}
		}
		client := buildClient(proxyAddr, probeTimeout(attempt))
		if client == nil {
			return
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if rerr != nil {
			return
		}
		req.Header.Set("User-Agent", "artex-enrich/1.0")
		r, derr := client.Do(req)
		if derr != nil {
			client.CloseIdleConnections()
			continue
		}
		resp = r
		break
	}
	if resp == nil {
		return
	}
	defer resp.Body.Close()
	method, reqURL := http.MethodGet, u.String()
	if resp.Request != nil {
		method = resp.Request.Method
		if resp.Request.URL != nil {
			reqURL = resp.Request.URL.String()
		}
	}
	// 出网闸拒绝（403 + X-Artex-Egress-Decision: deny）是平台判定，不是目标站响应；
	// 仅在确实过本平台录制代理（proxyAddr != ""）时启用跳过分支，避免把 403 写成
	// 资产状态污染资产图。直连模式下同名头完全由目标站控制；录制代理在转发上游
	// 响应前剥除全部 X-Artex-Egress-*，因此经代理到达此处的拒绝标记只可能由
	// writeEgressDenied 签发；带证明头时再做进程内 HMAC 验真（防伪造/篡改/重放）。
	if proxyAddr != "" && resp.StatusCode == http.StatusForbidden &&
		isPlatformEgressDenial(resp.Header, method, reqURL, host) {
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody)) // cap 1 MiB
	statusCode := resp.StatusCode
	bodyLen := int64(len(body))
	title := extractTitle(body)
	_, _ = c.as.UpsertHTTPService(db.UpsertHTTPServiceReq{
		URL:           rawURL,
		StatusCode:    &statusCode,
		ContentLength: &bodyLen,
		PageTitle:     title,
	})
}

// isPlatformEgressDenial 识别平台出网闸拒绝标记。
// 证明头存在时必须由本进程 HMAC 验真；未带证明头的裸标记依赖录制代理的上游剥除
// 保证真实性（兼容未签名的平台通道测试桩），直连模式已由调用方按 proxyAddr 排除。
func isPlatformEgressDenial(h http.Header, method, rawURL, host string) bool {
	if !strings.EqualFold(strings.TrimSpace(h.Get("X-Artex-Egress-Decision")), "deny") {
		return false
	}
	if strings.TrimSpace(h.Get(traffic.EgressDenialProofHeader)) == "" {
		return true
	}
	return traffic.VerifyEgressDenialHeader(h, method, rawURL, host)
}

func extractTitle(body []byte) string {
	m := reTitle.FindSubmatch(body)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(string(m[1])))
}

func uniq(in []string) []string {
	seen := map[string]struct{}{}
	out := in[:0]
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
