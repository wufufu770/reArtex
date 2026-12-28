package server

// K-02（0.15.228）外部测绘源客户端与入库（FOFA / 360 Quake / 奇安信 Hunter / Tavily）。
//
// 纪律（卡面口径）：
//   - 凭据只在内存里出现：客户端持解密后的凭据（构造即解密），不记日志、
//     不进错误消息（err 里的凭据值一律脱敏——错误只带响应码/截断正文）；
//   - 出网走受控出口：配了代理（录制/全局）就走代理——代理不可达即查询失败
//     （fail-closed，绝不回退直连）；没配代理走 netguard 段守卫直连（与
//     retestBaselineClient 同一纪律）。四个 API 端点是 operator 配置的情报源
//     （与 ScopeSentry MCP / nuclei git 同信任面），不带任务身份令牌——
//     按 traffic 口径它们不是任务靶标，任务范围校验会把它们全拒（差异登记）；
//   - 查询结果先过 internal/ingestsanitize 消毒（ScopeSentry 同步同一层），
//     再按类型分发进 db/assets.go 的 Upsert*（TaskID=0 未归属面，与 ScopeSentry
//     同步同口径——任务归属留给显式 insert_assets/scope 流程）；
//   - Verify 发最小代价探测：fofa/quake 有免费用户信息接口；hunter/tavily
//     无公开免费端点，用 page_size=1 / max_results=1 的最小查询（差异登记）。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/ingestsanitize"
	"github.com/Autumn-27/artex/netguard"
)

// ReconHit 是测绘源返回的一条候选资产（消毒后按 Kind 分发 Upsert*）。
type ReconHit struct {
	Kind  string         `json:"kind"` // subdomain | ip | service
	Value string         `json:"value"`
	Extra map[string]any `json:"extra,omitempty"`
}

// reconSourceClient 是测绘源客户端的统一面（卡面骨架）。
type reconSourceClient interface {
	Name() string
	// Verify 发最小代价探测；失败返回可展示的错误，不泄露凭据。
	Verify(ctx context.Context) error
	Search(ctx context.Context, query string, pageSize int) ([]ReconHit, error)
}

const reconHTTPTimeout = 30 * time.Second

// reconHTTPClient 受控出口客户端：代理路径 fail-closed，无代理走段守卫直连。
func (s *Server) reconHTTPClient() *http.Client {
	if s.m == nil {
		return &http.Client{
			Timeout:       reconHTTPTimeout,
			Transport:     netguard.AgentEgress.Transport(nil),
			CheckRedirect: netguard.AgentEgress.CheckRedirect,
		}
	}
	if addr := strings.TrimSpace(s.m.ProxyAddr()); addr != "" {
		// 走代理：代理端解析目标，拨号守卫看不见目的主机——逐请求经
		// proxyURLGuardTransport 做 CheckURLHost 字面预检（受限段/恒拒黑面），
		// CheckRedirect 再挡跨主机与 https→明文降级。代理挂=失败，
		// 不回退直连（卡面 fail-closed 验收）；凭据脱敏在 reconDo 统一处理。
		if pu, err := url.Parse(addr); err == nil && (pu.Scheme == "http" || pu.Scheme == "https") {
			return &http.Client{
				Timeout: reconHTTPTimeout,
				Transport: proxyURLGuardTransport{base: &http.Transport{
					Proxy:           http.ProxyURL(pu),
					IdleConnTimeout: 90 * time.Second,
				}},
				CheckRedirect: netguard.AgentEgress.CheckRedirect,
			}
		}
	}
	// 无代理：直连但拨号过段守卫（netguard 权威判据，挡私网/环回/重绑定）。
	return &http.Client{
		Timeout:       reconHTTPTimeout,
		Transport:     netguard.AgentEgress.Transport(nil),
		CheckRedirect: netguard.AgentEgress.CheckRedirect,
	}
}

// reconGet/reconPostJSON 发一次受控出口请求并读限长响应体。错误消息只带
// 状态码与截断正文（凭据在头里，绝不进错误串）。
func reconGet(ctx context.Context, c *http.Client, endpoint string, header map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New(redactExternalTransportError(err))
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return reconDo(ctx, c, req)
}

func reconPostJSON(ctx context.Context, c *http.Client, endpoint string, header map[string]string, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(b)))
	if err != nil {
		return nil, errors.New(redactExternalTransportError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return reconDo(ctx, c, req)
}

func reconDo(ctx context.Context, c *http.Client, req *http.Request) ([]byte, error) {
	// TRANSPORT-LEAK-1：reconHTTPClient 每次新建 Transport 无空闲超时，必须释放。
	defer c.CloseIdleConnections()
	resp, err := c.Do(req)
	if err != nil {
		// S3NZ-RECON-LEAK：*url.Error 原样带出 FOFA ?email=&key=、Hunter ?api-key=
		// 等完整端点 URL，经 verify_error/审计/HTTP 响应/LLM tool_result 落明文。
		// 统一剥掉 URL 与 query/userinfo，只保留底层原因（fail-closed 不变）。
		return nil, errors.New(redactExternalTransportError(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, errors.New(redactExternalTransportError(err))
	}
	if resp.StatusCode != http.StatusOK {
		// 非 200 响应片段可能回显带凭据的上游 URL——同样先脱敏再上抛。
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, redactExternalURLsInText(trunc(string(raw), 200)))
	}
	return raw, nil
}

// ── FOFA ─────────────────────────────────────────────────────────────────────

// fofaClient 凭据格式 "email:key"（空格/逗号分隔也容错）。
type fofaClient struct {
	base   string // 默认 https://fofa.info（测试可换 httpest 假端点）
	email  string
	key    string
	egress func() *http.Client
}

func (f *fofaClient) Name() string { return "fofa" }

func (f *fofaClient) header() map[string]string {
	// FOFA v4 同时支持 Authorization: email:key 明文头；带上它，query 参数方式作老库兼容。
	return map[string]string{"Authorization": f.email + ":" + f.key}
}

func (f *fofaClient) Verify(ctx context.Context) error {
	raw, err := reconGet(ctx, f.egress(), f.base+"/api/v1/info/my?email="+url.QueryEscape(f.email)+"&key="+url.QueryEscape(f.key), f.header())
	if err != nil {
		return err
	}
	var out struct {
		Error  bool   `json:"error"`
		Reason string `json:"reason"`
		Email  string `json:"email"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("响应不可解析: %w", err)
	}
	if out.Error {
		return fmt.Errorf("FOFA 校验失败: %s", redactExternalURLsInText(trunc(out.Reason, 200)))
	}
	return nil
}

func (f *fofaClient) Search(ctx context.Context, query string, pageSize int) ([]ReconHit, error) {
	qbase64 := base64.StdEncoding.EncodeToString([]byte(query))
	endpoint := f.base + "/api/v1/search/all?email=" + url.QueryEscape(f.email) + "&key=" + url.QueryEscape(f.key) +
		"&qbase64=" + url.QueryEscape(qbase64) + "&size=" + strconv.Itoa(pageSize)
	raw, err := reconGet(ctx, f.egress(), endpoint, f.header())
	if err != nil {
		return nil, err
	}
	var out struct {
		Error   bool    `json:"error"`
		Reason  string  `json:"reason"`
		Results [][]any `json:"results"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("响应不可解析: %w", err)
	}
	if out.Error {
		return nil, fmt.Errorf("FOFA 查询失败: %s", redactExternalURLsInText(trunc(out.Reason, 200)))
	}
	// fields=true 时 results 是数组流：[host, ip, port, title, domain]——按 size
	// 请求固定五字段（qbase64 检索的默认返回就是五列）。
	hits := []ReconHit{}
	for _, row := range out.Results {
		get := func(i int) string {
			if i < len(row) {
				if v, ok := row[i].(string); ok {
					return strings.TrimSpace(v)
				}
			}
			return ""
		}
		host, ip, port, title, domain := get(0), get(1), get(2), get(3), get(4)
		if domain != "" {
			hits = append(hits, ReconHit{Kind: "subdomain", Value: domain, Extra: map[string]any{"source": "fofa"}})
		}
		if ip != "" {
			hits = append(hits, ReconHit{Kind: "ip", Value: ip, Extra: map[string]any{"source": "fofa"}})
		}
		if host != "" && port != "" {
			scheme := "http"
			if strings.Contains(host, "https") || port == "443" {
				scheme = "https"
			}
			hits = append(hits, ReconHit{Kind: "service", Value: scheme + "://" + host + ":" + port,
				Extra: map[string]any{"source": "fofa", "page_title": title}})
		}
	}
	return hits, nil
}

// ── 360 Quake ────────────────────────────────────────────────────────────────

type quakeClient struct {
	base   string // 默认 https://quake.360.net
	key    string
	egress func() *http.Client
}

func (q *quakeClient) Name() string { return "quake" }

func (q *quakeClient) header() map[string]string { return map[string]string{"X-QuakeToken": q.key} }

func (q *quakeClient) Verify(ctx context.Context) error {
	raw, err := reconGet(ctx, q.egress(), q.base+"/api/v3/user/info", q.header())
	if err != nil {
		return err
	}
	var out struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("响应不可解析: %w", err)
	}
	if out.Code != 0 || len(out.Data) == 0 || string(out.Data) == "null" {
		return fmt.Errorf("Quake 校验失败: %s", redactExternalURLsInText(trunc(out.Message, 200)))
	}
	return nil
}

func (q *quakeClient) Search(ctx context.Context, query string, pageSize int) ([]ReconHit, error) {
	raw, err := reconPostJSON(ctx, q.egress(), q.base+"/api/v3/search/quake-service",
		q.header(), map[string]any{"query": query, "start": 0, "limit": pageSize})
	if err != nil {
		return nil, err
	}
	var out struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    []struct {
			IP       string `json:"ip"`
			Port     int    `json:"port"`
			Hostname string `json:"hostname"`
			Service  struct {
				HTTP struct {
					Host       string `json:"host"`
					Title      string `json:"title"`
					StatusCode int    `json:"status_code"`
				} `json:"http"`
			} `json:"service"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("响应不可解析: %w", err)
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("Quake 查询失败: %s", redactExternalURLsInText(trunc(out.Message, 200)))
	}
	hits := []ReconHit{}
	for _, d := range out.Data {
		if d.Hostname != "" {
			hits = append(hits, ReconHit{Kind: "subdomain", Value: d.Hostname, Extra: map[string]any{"source": "quake"}})
		}
		if d.IP != "" {
			hits = append(hits, ReconHit{Kind: "ip", Value: d.IP, Extra: map[string]any{"source": "quake"}})
		}
		if d.Service.HTTP.Host != "" {
			scheme := "http"
			if d.Port == 443 {
				scheme = "https"
			}
			hits = append(hits, ReconHit{Kind: "service", Value: fmt.Sprintf("%s://%s:%d", scheme, d.Service.HTTP.Host, d.Port),
				Extra: map[string]any{"source": "quake", "page_title": d.Service.HTTP.Title}})
		} else if d.IP != "" && d.Port > 0 {
			hits = append(hits, ReconHit{Kind: "ip", Value: d.IP, Extra: map[string]any{"source": "quake", "port": d.Port}})
		}
	}
	return hits, nil
}

// ── 奇安信 Hunter ────────────────────────────────────────────────────────────

type hunterClient struct {
	base   string // 默认 https://hunter.qianxin.com
	key    string
	egress func() *http.Client
}

func (h *hunterClient) Name() string { return "hunter" }

func (h *hunterClient) Verify(ctx context.Context) error {
	// 无免费信息端点：page_size=1 的最小查询当验证（消耗最小配额，差异登记）。
	_, err := h.search(ctx, "verify", 1)
	return err
}

func (h *hunterClient) search(ctx context.Context, query string, pageSize int) ([]ReconHit, error) {
	endpoint := h.base + "/openApi/search?api-key=" + url.QueryEscape(h.key) +
		"&search=" + url.QueryEscape(query) + "&page=1&page_size=" + strconv.Itoa(pageSize) + "&is_web=3"
	raw, err := reconGet(ctx, h.egress(), endpoint, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Arr []struct {
				URL      string `json:"url"`
				IP       string `json:"ip"`
				Port     int    `json:"port"`
				Domain   string `json:"domain"`
				WebTitle string `json:"web_title"`
			} `json:"arr"`
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("响应不可解析: %w", err)
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("Hunter 失败: %s", redactExternalURLsInText(trunc(out.Msg, 200)))
	}
	hits := []ReconHit{}
	for _, a := range out.Data.Arr {
		if a.Domain != "" {
			hits = append(hits, ReconHit{Kind: "subdomain", Value: a.Domain, Extra: map[string]any{"source": "hunter"}})
		}
		if a.IP != "" {
			hits = append(hits, ReconHit{Kind: "ip", Value: a.IP, Extra: map[string]any{"source": "hunter"}})
		}
		if a.URL != "" {
			hits = append(hits, ReconHit{Kind: "service", Value: a.URL,
				Extra: map[string]any{"source": "hunter", "page_title": a.WebTitle}})
		}
	}
	return hits, nil
}

func (h *hunterClient) Search(ctx context.Context, query string, pageSize int) ([]ReconHit, error) {
	return h.search(ctx, query, pageSize)
}

// ── Tavily ───────────────────────────────────────────────────────────────────

type tavilyClient struct {
	base   string // 默认 https://api.tavily.com
	key    string
	egress func() *http.Client
}

func (t *tavilyClient) Name() string { return "tavily" }

func (t *tavilyClient) searchCall(ctx context.Context, query string, maxResults int) ([]byte, error) {
	return reconPostJSON(ctx, t.egress(), t.base+"/search", nil,
		map[string]any{"api_key": t.key, "query": query, "max_results": maxResults})
}

func (t *tavilyClient) Verify(ctx context.Context) error {
	// 无免费信息端点：max_results=1 的最小查询当验证（差异登记）。
	_, err := t.searchCall(ctx, "connectivity check", 1)
	return err
}

func (t *tavilyClient) Search(ctx context.Context, query string, pageSize int) ([]ReconHit, error) {
	raw, err := t.searchCall(ctx, query, pageSize)
	if err != nil {
		return nil, err
	}
	var out struct {
		Results []struct {
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("响应不可解析: %w", err)
	}
	hits := []ReconHit{}
	for _, r := range out.Results {
		if r.URL != "" {
			hits = append(hits, ReconHit{Kind: "service", Value: r.URL,
				Extra: map[string]any{"source": "tavily", "page_title": r.Title}})
		}
	}
	return hits, nil
}

// ── 装配与入库 ───────────────────────────────────────────────────────────────

// buildReconClient 按源名构造客户端（解密凭据只在内存；credBase/credOverride
// 仅测试用——假端点与合成凭据，生产两参恒空）。
func (s *Server) buildReconClient(name, credBase, credOverride string) (reconSourceClient, error) {
	cred := credOverride
	if cred == "" {
		var err error
		cred, err = s.m.PG().ReconSourceCredential(name)
		if err != nil {
			return nil, err
		}
	}
	if cred == "" {
		return nil, errors.New("源未配置凭据")
	}
	eg := func() *http.Client { return s.reconHTTPClient() }
	switch name {
	case "fofa":
		email, key := cred, ""
		if i := strings.IndexAny(cred, ":， "); i >= 0 {
			email, key = cred[:i], strings.TrimSpace(cred[i+1:])
		}
		if email == "" || key == "" {
			return nil, errors.New("FOFA 凭据格式应为 email:key")
		}
		return &fofaClient{base: credBaseHost(credBase, "https://fofa.info"), email: email, key: key, egress: eg}, nil
	case "quake":
		return &quakeClient{base: credBaseHost(credBase, "https://quake.360.net"), key: cred, egress: eg}, nil
	case "hunter":
		return &hunterClient{base: credBaseHost(credBase, "https://hunter.qianxin.com"), key: cred, egress: eg}, nil
	case "tavily":
		return &tavilyClient{base: credBaseHost(credBase, "https://api.tavily.com"), key: cred, egress: eg}, nil
	}
	return nil, errors.New("未知测绘源: " + name)
}

// credBaseHost 测试覆盖：credBase 是 httptest 全 URL（http://127.0.0.1:port），
// 生产恒空串走官方默认端点。
func credBaseHost(credBase, fallback string) string {
	if credBase != "" {
		return credBase
	}
	return fallback
}

// ingestReconHits 消毒并按类型分发入库（ScopeSentry 同一口径：逐条 Sanitize，
// Dropped 计数、Warned 放行留痕；TaskID=0 未归属面）。
func (s *Server) ingestReconHits(source string, hits []ReconHit) (upserted, dropped int, err error) {
	store := s.m.PG().Assets()
	for _, h := range hits {
		raw, merr := json.Marshal(h)
		if merr != nil {
			continue
		}
		clean, action, serr := ingestsanitize.Sanitize("recon:"+source, raw)
		if serr != nil && action != ingestsanitize.ActionDropped {
			return upserted, dropped, serr // 非丢弃类意外错误才上抛
		}
		if action == ingestsanitize.ActionDropped {
			dropped++ // 丢弃自带说明性 error——计数跳过，不当失败（ScopeSentry 同款）
			continue
		}
		if action == ingestsanitize.ActionWarned {
			log.Printf("[recon] %s 内容可疑（注入软特征），消毒后放行", ingestsanitize.Marker("recon:"+source))
		}
		var hit ReconHit
		if jerr := json.Unmarshal(clean, &hit); jerr != nil {
			continue
		}
		switch hit.Kind {
		case "subdomain":
			if _, uerr := store.UpsertSubdomain(db.UpsertSubdomainReq{Domain: hit.Value, RecordType: "external"}); uerr == nil {
				upserted++
			}
		case "ip":
			if _, uerr := store.UpsertIP(db.UpsertIPReq{IP: hit.Value}); uerr == nil {
				upserted++
			}
		case "service":
			req := db.UpsertHTTPServiceReq{URL: hit.Value}
			if t, ok := hit.Extra["page_title"].(string); ok {
				req.PageTitle = t
			}
			if _, uerr := store.UpsertHTTPService(req); uerr == nil {
				upserted++
			}
		}
	}
	return upserted, dropped, nil
}
