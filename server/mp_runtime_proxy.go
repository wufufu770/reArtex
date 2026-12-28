package server

// 小程序运行时反代（0.13.0 §四-B8 内嵌浏览器面板的数据面）。
//
// 需求：用户在小程序渗透页里【直接调试/点击】运行中的小程序页面——wxa-runner
// 把小程序编译成 Web 页面跑在本机端口上，把它反代到 artex 同源路径下，前端
// iframe 即可内嵌（客户端设备不需要访问服务器本机端口，同源无跨域）。
//
// 安全口径（SSRF 面）：
//   - 目标 URL 是【部署配置】（settings 键 miniprogram_runtime_url，操作者经 REST
//     设置），不是 agent 可控输入——agent 只能读不能改；
//   - scheme 必须 http/https；目标是【唯一固定目标】——路径由请求方拼接，host
//     恒等于配置值，不存在任意主机转发（与 WebFetch 的任意 URL 语义不同类）；
//   - 运行时（wxa-runner dev server）部署在 artex 同机，环回目标是部署形态的
//     必然形态（与 DB DSN、MCP stdio 的本机语义同类）；远端运行时同样支持
//     （配置成远端 http URL 即可，此时目标在受管网段由部署方授权）；
//   - 鉴权与凭据隔离（P1-1）：路由在 requireAuth 之内，且转发前剔除 Cookie 中的
//     artex_token、剥离 Authorization / X-KB-Token / Proxy-Authorization 与 ?token=，
//     避免同源 iframe 携带的控制台 JWT 被反代到被测运行时；被测运行时自身的 Cookie
//     原样保留，不打断运行中的会话（S3-23A 发现 2）；
//   - 残留取舍：同源 iframe 使用 sandbox="allow-scripts allow-same-origin"
//     （web/src/app/(main)/function/miniprogram/page.tsx），运行时页面脚本仍
//     可能读取宿主同源 localStorage/cookie；彻底隔离需独立源部署 + postMessage
//     桥接，属架构级改造，不在本卡强行改（反代层已不主动外带任何凭据）。

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
)

// mpRuntimeProxy 是运行时反代 handler（懒初始化 ReverseProxy：配置变更翻代）。
type mpRuntimeProxy struct {
	mu    sync.RWMutex
	url   *url.URL // 当前目标（nil = 未配置）
	proxy *httputil.ReverseProxy
}

var mpRuntime = &mpRuntimeProxy{}

// parseRuntimeURL 校验并解析反代目标（空串=清除）。REST 写路径先校验、
// 落库成功后再切内存目标，两者共用同一校验口径（C-P2-10）。
func parseRuntimeURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errRuntimeScheme
	}
	return u, nil
}

// mpRuntimeValidateURL 只校验不改内存目标（先落库前的输入闸）。
func mpRuntimeValidateURL(raw string) error {
	_, err := parseRuntimeURL(raw)
	return err
}

// mpRuntimeSetURL 更新反代目标（REST 设置时调用；空串=清除）。
func mpRuntimeSetURL(raw string) error {
	u, err := parseRuntimeURL(raw)
	if err != nil {
		return err
	}
	mpRuntime.mu.Lock()
	defer mpRuntime.mu.Unlock()
	if u == nil {
		mpRuntime.url = nil
		mpRuntime.proxy = nil
		return nil
	}
	mpRuntime.url = u
	mpRuntime.proxy = httputil.NewSingleHostReverseProxy(u)
	return nil
}

// mpRuntimeGetURL 读当前目标（前端状态面）。
func mpRuntimeGetURL() string {
	mpRuntime.mu.RLock()
	defer mpRuntime.mu.RUnlock()
	if mpRuntime.url == nil {
		return ""
	}
	return mpRuntime.url.String()
}

// mpRuntimeStripCookie 只从 Cookie 头剔除 artex_token（web/src/lib/auth.ts path=/），
// 其余被测运行时自身的 Cookie 原样转发，避免整段删 Cookie 打断被测会话。
func mpRuntimeStripCookie(r *http.Request) {
	values := r.Header.Values("Cookie")
	if len(values) == 0 {
		return
	}
	kept := make([]string, 0, len(values))
	for _, raw := range values {
		parts := strings.Split(raw, ";")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			name := part
			if i := strings.IndexByte(part, '='); i >= 0 {
				name = part[:i]
			}
			if strings.EqualFold(strings.TrimSpace(name), "artex_token") {
				continue
			}
			out = append(out, part)
		}
		if len(out) > 0 {
			kept = append(kept, strings.TrimSpace(strings.Join(out, ";")))
		}
	}
	if len(kept) == 0 {
		r.Header.Del("Cookie")
		return
	}
	r.Header["Cookie"] = kept
}

// mpRuntimeStripCredentials 剥掉 artex 自身的鉴权凭据后再转发：
// 同源 iframe 会自动带 artex_token cookie（web/src/lib/auth.ts path=/），
// requireAuth 也接受 Authorization / ?token=；这些是 artex 控制台的 JWT，
// 绝不能随反代落到被测运行时 dev server 上。X-KB-Token / Proxy-Authorization
// 同理属于平台侧服务凭据，不让被测应用拿到。
func mpRuntimeStripCredentials(r *http.Request) {
	mpRuntimeStripCookie(r)
	for _, k := range []string{"Authorization", "X-KB-Token", "Proxy-Authorization"} {
		r.Header.Del(k)
	}
	// 按原始键值对过滤，仅剥 token，其余查询串（含编码形态与顺序）保持原样。
	if raw := r.URL.RawQuery; raw != "" {
		parts := strings.Split(raw, "&")
		kept := make([]string, 0, len(parts))
		for _, part := range parts {
			key := part
			if i := strings.IndexByte(part, '='); i >= 0 {
				key = part[:i]
			}
			if k, err := url.QueryUnescape(key); err == nil && strings.EqualFold(k, "token") {
				continue
			}
			kept = append(kept, part)
		}
		r.URL.RawQuery = strings.Join(kept, "&")
	}
}

// handler 反代到运行时目标：前缀 /mp-runtime 剥离后转发（路径/非凭据查询原样拼接）。
func (p *mpRuntimeProxy) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.RLock()
		target, proxy := p.url, p.proxy
		p.mu.RUnlock()
		if target == nil || proxy == nil {
			http.Error(w, "小程序运行时未配置：先在「小程序渗透」页设置运行时地址（wxa-runner dev server）", http.StatusServiceUnavailable)
			return
		}
		single := *r.URL
		rel := strings.TrimPrefix(r.URL.Path, "/mp-runtime")
		single.Path = strings.TrimSuffix(target.Path, "/") + rel
		single.RawQuery = r.URL.RawQuery
		r2 := r.Clone(r.Context())
		r2.URL = &single
		mpRuntimeStripCredentials(r2)
		// Host 交给目标（wxa-runner 的路由对 Host 不敏感，但保留 Target.Host 是
		// ReverseProxy 标准行为）。
		r2.Host = target.Host
		proxy.ServeHTTP(w, r2)
	})
}

// errRuntimeScheme 是运行时 URL 的 scheme 校验错误（仅 http/https）。
var errRuntimeScheme = &runtimeSchemeError{}

type runtimeSchemeError struct{}

func (e *runtimeSchemeError) Error() string {
	return "运行时地址仅支持 http/https"
}
