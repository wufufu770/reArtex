// Package enrich is the engine-side (non-AI) asset auto-completion layer described
// in docs/资产模型与自动关联设计.md §5: an async worker pool that resolves domains
// (dnsx) and probes web assets (HTTP, through the recording proxy) and writes the
// results back into the asset graph — creating IP/port nodes, resolves/exposes
// edges, and filling attrs.dns / attrs.http. DNS is ungated; HTTP probing is gated
// by RoE (§5.2).
package enrich

import (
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

// engineCore owns the resolver, the proxy-routed HTTP client, and the worker pool.
// Worker goroutines hold only this core — never the *Engine handle — so a dropped
// Engine can be finalized and its workers shut down instead of leaking forever.
type engineCore struct {
	as     *db.AssetStore
	resolv *dnsx.DNSX
	client *http.Client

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
	// coolMaxEntries bounds the cooldown map in long-running processes: assets
	// come and go, but expired entries were never deleted before.
	coolMaxEntries = 4096
)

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
		client: buildClient(proxy),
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

// buildClient returns an HTTP client that dials via the recording proxy (resolved
// per-request via proxy(), so the traffic-capture toggle applies live) and skips
// TLS verification (the proxy re-signs with its MITM CA; targets are often
// self-signed — this is a pentest probe).
func buildClient(proxy func() string) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: httpTimeout,
	}
	if proxy != nil {
		tr.Proxy = func(*http.Request) (*url.URL, error) {
			p := proxy()
			if p == "" {
				return nil, nil // direct
			}
			return url.Parse(p)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   httpTimeout,
		// cap redirects; keep them within scope by re-checking at probe time
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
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
	host := hostOf(rawURL)
	if host == "" {
		return
	}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "artex-enrich/1.0")
	resp, err := c.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // cap 1 MiB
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

func extractTitle(body []byte) string {
	m := reTitle.FindSubmatch(body)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(string(m[1])))
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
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
