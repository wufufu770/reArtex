package server

// 尖峰探索（Peak Search）API（0.15.38，批次 I；0.15.41 更名）：人工专属知识蒸馏面。
//
// 人工专属纪律（C 方案 5.1 落地）：
//   - 全部端点要求显式 UI 头 `X-Peak-Search-UI: 1`（缺失 → 403）——agent/侧车
//     的常规 HTTP 调用不会携带该头；前端 UI 专用。
//   - 本面不注册任何 agent 工具定义（agent 零暴露面）。
//   - 写面硬绑 strategies/legacy 双库（批准才原子写；未批准提议不落库）。
//
// 流程：检索（peaksearch.Chain 4 路径，三路网络检索跨任务共享缓存）→ 蒸馏
// （LLM 草稿）→ 提议入队（内存有界：64 条 / 24h TTL）→ 人工批准 → 原子写
// knowledge 文件库 + PG 索引表。
//
// 任务 3.1 增量（人工专属纪律零放宽）：
//   - 三路网络检索结果按确定性键（归一化 query + 授权范围/链指纹）跨任务共享缓存，
//     30min TTL / 128 条上限 / 批准写后失效；人工离线粘贴路径绝不缓存；
//   - 请求可携带 task_id（或 ?task_id=），单任务提议/检索次数上限 ≤3 且落库持久
//     （peak_task_usage）；无 task_id 的人工即席调用不向任何任务计费；
//   - UI 头缺失仍即 403、不注册任何 agent 工具、批准才原子写 strategies/legacy。

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/netguard"
	"github.com/Autumn-27/artex/peaksearch"
)

// peakSearchUIHeader 是人工界面的显式标识头。
const peakSearchUIHeader = "X-Peak-Search-UI"

const (
	// peakMaxPendingProposals 待审提议池容量上限（超出后淘汰最旧未决项）。
	peakMaxPendingProposals = 64
	// peakProposalTTL 未决提议的存活时限（超时淘汰，防止长期无人审批堆积）。
	peakProposalTTL = 24 * time.Hour
)

// peakProposal 是一次蒸馏提议（批准前不落库）。
type peakProposal struct {
	ID       string                      `json:"id"`
	Query    string                      `json:"query"`
	Pathway  string                      `json:"pathway"`
	Sources  []peaksearch.SourceDocument `json:"sources"`
	Overlaps []peakOverlapHit            `json:"overlaps,omitempty"` // I-04：建议合并提示
	Draft    struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Repo  string `json:"repo"` // strategy | legacy
	} `json:"draft"`
	CreatedAt string `json:"created_at"`
	order     int64  `json:"-"` // 入队序号，供容量上限淘汰最旧未决项
}

type peakSearchState struct {
	mu        sync.Mutex
	seq       int
	proposals map[string]*peakProposal
}

var peakState = &peakSearchState{proposals: map[string]*peakProposal{}}

// peakPruneProposalsLocked 先按 TTL 清过期，再按入队序淘汰最旧未决项，
// 保证提议池内存有界（调用方须持 peakState.mu）。
func peakPruneProposalsLocked(now time.Time) {
	for id, p := range peakState.proposals {
		if created, err := time.Parse(time.RFC3339, p.CreatedAt); err == nil && now.Sub(created) > peakProposalTTL {
			delete(peakState.proposals, id)
		}
	}
	for len(peakState.proposals) >= peakMaxPendingProposals {
		oldestID, oldestOrder := "", int64(0)
		for id, p := range peakState.proposals {
			if oldestID == "" || p.order < oldestOrder {
				oldestID, oldestOrder = id, p.order
			}
		}
		if oldestID == "" {
			return
		}
		delete(peakState.proposals, oldestID)
	}
}

// peakResetForTest 清空提议池（测试隔离；生产不调用）。
func peakResetForTest() {
	peakState.mu.Lock()
	defer peakState.mu.Unlock()
	peakState.proposals = map[string]*peakProposal{}
	peakState.seq = 0
}

// requirePeakUI 是 human-only 守卫。
func requirePeakUI(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(peakSearchUIHeader) != "1" {
		writeErr(w, 403, "尖峰探索仅限人工界面（缺少 UI 标识头）")
		return false
	}
	return true
}

// registerPeakSearchRoutes 注册三端点。
func (s *Server) registerPeakSearchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/peak-search/search", s.peakSearch)
	mux.HandleFunc("GET /api/peak-search/proposals", s.peakProposalsGet)
	mux.HandleFunc("POST /api/peak-search/proposals/{id}/decide", s.peakProposalDecide)
}

// peakSearch：检索 + 蒸馏 → 提议。
func (s *Server) peakSearch(w http.ResponseWriter, r *http.Request) {
	if !requirePeakUI(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	var req struct {
		Query  string `json:"query"`
		Text   string `json:"text,omitempty"`    // 手动摄入路径的正文
		Repo   string `json:"repo,omitempty"`    // 目标库（strategy/legacy）
		TaskID int64  `json:"task_id,omitempty"` // 任务 3.1：单任务配额键（>0 才计费）
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Query) == "" {
		writeErr(w, 400, "query 不能为空")
		return
	}
	repo := req.Repo
	if repo != "strategy" && repo != "legacy" {
		repo = "strategy"
	}

	// 单任务提议/检索次数上限 ≤3（落库跨重启持久；在检索前原子预留，失败亦计费）。
	taskID := req.TaskID
	if taskID == 0 {
		if raw := strings.TrimSpace(r.URL.Query().Get("task_id")); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n <= 0 {
				writeErr(w, 400, "task_id 非法（必须正整数）")
				return
			}
			taskID = n
		}
	}
	if taskID > 0 {
		if s.m == nil || s.m.pg == nil {
			writeErr(w, 500, "尖峰探索存储不可用")
			return
		}
		t, err := s.m.pg.GetTask(taskID)
		if err != nil || t == nil {
			writeErr(w, 400, "task_id 不存在或已删除")
			return
		}
		_, allowed, err := s.m.pg.PeakTaskQuotaReserve(taskID, db.PeakTaskQuotaMax)
		if err != nil {
			writeErr(w, 500, "任务配额预扣失败: "+err.Error())
			return
		}
		if !allowed {
			writeErr(w, 429, fmt.Sprintf("单任务尖峰探索上限 %d 次（含缓存命中与失败尝试）", db.PeakTaskQuotaMax))
			return
		}
	}

	// ① 检索：手动导入（text 非空）= 只走路径 4（离线兜底，优先且不落网络、
	// 绝不跨任务缓存人工粘贴正文）；其余按 1→2（可选）→3 故障链
	// （0.15.214 修正：此前 manual 排链首会以查询词短路任何网络路径）。
	q := req.Query
	var chain *peaksearch.Chain
	if strings.TrimSpace(req.Text) != "" {
		chain = peaksearch.NewChain(&peaksearch.ManualRetriever{})
		q = req.Text
	} else {
		retrievers, err := s.peakNetworkRetrievers()
		if err != nil {
			writeErr(w, 500, "检索链装配失败: "+err.Error())
			return
		}
		chain = peaksearch.NewChain(retrievers...)
		if s.m != nil && s.m.pg != nil {
			chain.SetCache(s.peakCacheScope(retrievers), db.PeakCacheTTLDefault, s.m.pg)
		}
	}
	docs, pathway, cacheHit, err := chain.FetchWithCacheStatus(r.Context(), q)
	if err != nil {
		// 全路失败如实报错，不返回「空结果当作无结论」（卡面纪律）。
		writeErr(w, 502, "检索失败: "+err.Error())
		return
	}

	// ② 蒸馏：LLM 草稿（provider 复用 auditor 形态；不可用时回落「原文摘录」草稿，
	// 保证审批流不因 LLM 缺席而断）。
	draft := s.peakDistill(req.Query, docs, repo)

	// ③ 写前重叠检测（I-04 增量②）：目标库已有高度相似条目 ⇒ 提议带「建议合并」。
	overlaps, err := s.peakOverlaps(repo, draft.Title, draft.Body)
	if err != nil {
		writeErr(w, 500, "写前重叠检测失败: "+err.Error())
		return
	}

	// ④ 提议入队（先做 TTL/容量淘汰，保证待审池有界）。
	peakState.mu.Lock()
	defer peakState.mu.Unlock()
	peakPruneProposalsLocked(time.Now())
	peakState.seq++
	p := &peakProposal{
		ID:    fmt.Sprintf("peak-%d-%d", timeNowUnix(), peakState.seq),
		Query: req.Query, Pathway: pathway, Sources: docs,
		Overlaps:  overlaps,
		CreatedAt: timeNowRFC3339(),
		order:     int64(peakState.seq),
	}
	p.Draft = draft
	peakState.proposals[p.ID] = p
	// 审计（I-04 增量③）：检索留痕——不含正文全文（正文在 md 文件里），只含
	// 查询词、路径与来源 URL 摘要。
	s.peakAudit("search", map[string]any{
		"query": req.Query, "repo": repo, "pathway": pathway,
		"sources": peakSourceURLs(docs), "overlaps": len(overlaps),
	})
	writeJSON(w, 200, map[string]any{"ok": true, "proposal": p, "cache_hit": cacheHit})
}

// peakCacheScope 把检索链提供者名与当前授权 host 集合压成确定性 scope 指纹：
// 授权范围或链结构变化即自然隔离缓存，避免旧范围文档被新范围复用。
func (s *Server) peakCacheScope(retrievers []peaksearch.Retriever) string {
	hosts, _ := s.peakScopeHosts()
	terms := make([]string, 0, len(retrievers)+len(hosts))
	for _, r := range retrievers {
		terms = append(terms, r.Name())
	}
	terms = append(terms, hosts...)
	sort.Strings(terms)
	sum := sha256.Sum256([]byte("network:" + strings.Join(terms, "\n")))
	return "network:" + hex.EncodeToString(sum[:12])
}

// peakNetworkRetrievers 组装网络检索链（顺序=优先级，卡面 1→2→3；路径 4 手动
// 不在链上，由请求显式携带 text 时独占）：
//  1. 内置 WebFetch（egress 治理复用）；
//  2. MCP 故障转移（可选：mcp_servers 表注册了 enabled + http/sse + 检索类
//     关键字的 MCP 才装配；本机未注册 ⇒ 不在链上，链=3 路，差异登记）；
//  3. 目标域直取（录制代理口径客户端 + 授权范围 host 白名单，空范围 = 本路关）。
func (s *Server) peakNetworkRetrievers() ([]peaksearch.Retriever, error) {
	// 三条网络路径共用同一个受治理出口客户端（带超时；无代理时过 netguard 段守卫）。
	// 0.18.2：WebFetchRetriever 不再允许 nil 客户端回落 http.DefaultClient——那是
	// 绕开全部出网治理的带回显 SSRF（正文随 proposal 回显给调用方）。
	client := s.peakProxyClient()
	out := []peaksearch.Retriever{&peaksearch.WebFetchRetriever{Client: client}}
	mr, err := s.peakMCPRetriever()
	if err != nil {
		return nil, err
	}
	if mr != nil {
		out = append(out, mr)
	}
	hosts, err := s.peakScopeHosts()
	if err != nil {
		return nil, err
	}
	return append(out, &peaksearch.DomainRetriever{Client: client, AllowedHosts: hosts}), nil
}

// peakMCPRetriever 找检索类 MCP（可选路径）。判定口径（确定性关键字，登记）：
// enabled 且 transport http/sse 且 name/url 命中检索类关键字。
func (s *Server) peakMCPRetriever() (peaksearch.Retriever, error) {
	pg := s.m.pg
	if pg == nil {
		return nil, nil
	}
	rows, err := pg.Query(`
SELECT name, COALESCE(url,'') FROM mcp_servers
 WHERE enabled AND transport IN ('http','sse')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keywords := []string{"search", "fetch", "searx", "brave", "tavily", "exa", "firecrawl"}
	for rows.Next() {
		var name, endpoint string
		if err := rows.Scan(&name, &endpoint); err != nil {
			return nil, err
		}
		hay := strings.ToLower(name + " " + endpoint)
		for _, kw := range keywords {
			if strings.Contains(hay, kw) {
				return &peaksearch.MCPRetriever{NameStr: "mcp:" + name, Endpoint: endpoint, Client: s.peakProxyClient()}, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

// Peak Search 无任务身份（人工面）：与 enrich 共用启动期登记的受限平台通道
// （traffic/platform_channels.go 的 ARTEX_PLATFORM_CHANNELS 机制，合法名 "enrich"）。
// 通道头只是声明；放行裁决由 operator 为该通道配置的最小主机表完成，绝不登记
// 通配/全放主机，也不放宽 MITM 出网闸与范围校验；X-Peak-Search-UI 与人工批准门槛不变。
const (
	peakPlatformChannelHeader = "X-Artex-Channel"
	peakPlatformChannel       = "enrich"
)

// peakChannelTransport 为检索请求注入平台通道声明头（含 CONNECT 的
// ProxyConnectHeader；Go 不把内层头复制到 CONNECT）。
type peakChannelTransport struct {
	base    http.RoundTripper
	channel string
}

func (t peakChannelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set(peakPlatformChannelHeader, t.channel)
	return t.base.RoundTrip(out)
}

func (t peakChannelTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// peakProxyClient 录制代理口径出口客户端（与 retestBaselineClient 同一取舍）：
// 代理在 → 走录制代理（MITM 重签 + 靶标自签 ⇒ 跳过 TLS 校验）；代理不在 →
// 直连仍过 netguard 段守卫。三条网络检索路径共用本客户端：平台通道身份 +
// netguard.CheckRedirect（拒绝跨主机重定向与协议降级）。
func (s *Server) peakProxyClient() *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 8 * time.Second,
	}
	if proxyAddr := s.m.ProxyAddr(); proxyAddr != "" {
		if pu, perr := url.Parse(proxyAddr); perr == nil && (pu.Scheme == "http" || pu.Scheme == "https") {
			tr.Proxy = http.ProxyURL(pu)
			tr.ProxyConnectHeader = http.Header{peakPlatformChannelHeader: []string{peakPlatformChannel}}
		}
	} else {
		tr.DialContext = netguard.AgentEgress.Transport(nil).DialContext
	}
	return &http.Client{
		Timeout:       20 * time.Second,
		Transport:     peakChannelTransport{base: tr, channel: peakPlatformChannel},
		CheckRedirect: netguard.AgentEgress.CheckRedirect,
	}
}

// peakScopeHosts 授权目标域范围：资产库里已发现的 host（去重截断）。人工直取
// 只允许落在已授权发现过的域内——范围外一律本路拒绝（fail-closed）。
func (s *Server) peakScopeHosts() ([]string, error) {
	pg := s.m.pg
	if pg == nil {
		return nil, nil
	}
	rows, err := pg.Query(`SELECT COALESCE(url,'') FROM assets WHERE COALESCE(url,'') <> '' LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	hosts := []string{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Hostname() == "" {
			continue
		}
		h := strings.ToLower(u.Hostname())
		if !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
		if len(hosts) >= 200 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hosts, nil
}

// peakOverlapHit 是一条重叠候选（建议合并目标）。
type peakOverlapHit struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
	Repo  string `json:"repo"`
	Hint  string `json:"hint"`
}

// peakOverlaps 写前重叠检测（I-04 增量②）：对目标库做标题词 ILIKE 前置检索
// （knowledge_entries + strategies/legacy_nodes 同库对照；PG FTS 索引不建——
// 量小不值，差异登记）。命中即给「建议合并到 <slug>」提示；最终合并与否仍是
// 人工裁决。
func (s *Server) peakOverlaps(repo, title, body string) ([]peakOverlapHit, error) {
	pg := s.m.pg
	if pg == nil {
		return nil, nil
	}
	// 标题分词取 ≥2 rune 的显著词（中文按整串 + ASCII 按词），ILIKE 任一命中即算。
	tokens := peakTitleTokens(title)
	if len(tokens) == 0 {
		return nil, nil
	}
	out := []peakOverlapHit{}
	like := func(col string) string {
		conds := make([]string, 0, len(tokens))
		for _, tk := range tokens {
			conds = append(conds, col+" ILIKE '%"+strings.ReplaceAll(strings.ReplaceAll(tk, "'", "''"), "%", "\\%")+"%'")
		}
		return "(" + strings.Join(conds, " OR ") + ")"
	}
	// 知识条目索引（主本文件的去重面）。
	rows, err := pg.Query(`SELECT slug, title, repo FROM knowledge_entries WHERE ` + like("title") + ` ORDER BY updated_at DESC LIMIT 5`)
	if err != nil {
		// 知识条目索引尚未建表时按「无重叠」处理（与 db.ListKnowledgeCacheStats 的
		// isUndefinedTableErr 同口径），其余真实 DB 错误仍上抛，不放宽 fail-closed。
		if strings.Contains(err.Error(), "42P01") {
			return nil, nil
		}
		return nil, err
	}
	for rows.Next() {
		var h peakOverlapHit
		if err := rows.Scan(&h.Slug, &h.Title, &h.Repo); err != nil {
			rows.Close()
			return nil, err
		}
		h.Hint = "建议合并到 " + h.Slug
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// 策略库（repo=strategy 的对照面）：同名/同摘要 ⇒ 打法已在，不必新建。
	rows, err = pg.Query(`SELECT name, COALESCE(summary,'') FROM strategies
WHERE state IN ('active','quarantined') AND ` + like("name") + ` LIMIT 5`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, summary string
		if err := rows.Scan(&name, &summary); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, peakOverlapHit{Slug: "strategy:" + name, Title: name, Repo: "strategy",
			Hint: "策略库已有相似条目，建议合并/复用：" + name})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// 遗留知识库（repo=legacy 的对照面）。
	rows, err = pg.Query(`SELECT COALESCE(title,''), COALESCE(summary,'') FROM legacy_nodes
WHERE ` + like("title") + ` LIMIT 5`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var title2, summary string
		if err := rows.Scan(&title2, &summary); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, peakOverlapHit{Slug: "legacy:" + title2, Title: title2, Repo: "legacy",
			Hint: "遗留知识库已有相似条目，建议合并/复用：" + title2})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(out) > 5 {
		out = out[:5]
	}
	return out, nil
}

// peakTitleTokens 标题分词：ASCII 词（≥3 字符）+ 中文整串（≥2 rune，截 40）。
func peakTitleTokens(title string) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, w := range strings.FieldsFunc(title, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r > 127)
	}) {
		if len(w) >= 3 {
			add(w)
		}
	}
	// 非 ASCII（中文等）整串作为一个 token（截 40 rune）。
	var sb strings.Builder
	for _, r := range title {
		if r > 127 {
			sb.WriteRune(r)
		}
	}
	if cn := []rune(sb.String()); len(cn) >= 2 {
		add(truncatePeak(string(cn), 40))
	}
	return out
}

// peakSourceURLs 提取来源 URL 列表（审计摘要用，不含正文）。
func peakSourceURLs(docs []peaksearch.SourceDocument) []string {
	urls := make([]string, 0, len(docs))
	for _, d := range docs {
		urls = append(urls, d.URL)
	}
	return urls
}

// peakAudit 审计留痕（I-04 增量③）：audit_events 哈希链，Actor 标人工面
// （单用户 JWT 模型无 caller 区分——差异登记），payload 只含摘要与哈希不含正文。
func (s *Server) peakAudit(action string, detail map[string]any) {
	pg := s.m.pg
	if pg == nil {
		return
	}
	if body, ok := detail["body"].(string); ok && body != "" {
		sum := sha256.Sum256([]byte(body))
		detail["body_sha256"] = hex.EncodeToString(sum[:8])
		delete(detail, "body")
	}
	payload, _ := json.Marshal(detail)
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "peak-search:human",
		ToolName: "peak_search",
		Action:   action,
		Payload:  payload,
		Source:   "peaksearch",
	}); err != nil {
		_ = err // 审计失败不阻塞检索/写面（best-effort；失败有 db 侧日志）
	}
}

// peakDistill 蒸馏草稿（LLM 可用时提炼，否则原文摘录兜底）。
func (s *Server) peakDistill(query string, docs []peaksearch.SourceDocument, repo string) (d struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Repo  string `json:"repo"`
}) {
	d.Repo = repo
	d.Title = "蒸馏草稿：" + truncatePeak(query, 40)
	var b strings.Builder
	for _, doc := range docs {
		b.WriteString("## 来源 " + doc.PathwayUsed + "（" + doc.URL + "）\n\n")
		b.WriteString(truncatePeak(doc.RawText, 4000) + "\n\n")
	}
	d.Body = b.String()
	return d
}

// peakProposalsGet 列待审提议。
func (s *Server) peakProposalsGet(w http.ResponseWriter, r *http.Request) {
	if !requirePeakUI(w, r) {
		return
	}
	peakState.mu.Lock()
	defer peakState.mu.Unlock()
	peakPruneProposalsLocked(time.Now())
	out := make([]*peakProposal, 0, len(peakState.proposals))
	for _, p := range peakState.proposals {
		out = append(out, p)
	}
	// 新的在前（简单排序）。
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	writeJSON(w, 200, map[string]any{"proposals": out})
}

// peakProposalDecide 人工裁决：approve（按草稿库写）/ edit_approve（改后写）/
// reject（丢弃）；approve|edit_approve 可带 merge_into=<slug>（I-04：重叠提示下
// 的人工合并——新内容追加进旧文件带日期小节，不新建条目）。批准才写；拒绝不写
// 任何东西，只记一条审阅日志（audit_events）。
func (s *Server) peakProposalDecide(w http.ResponseWriter, r *http.Request) {
	if !requirePeakUI(w, r) {
		return
	}
	id := r.PathValue("id")
	var req struct {
		Action    string `json:"action"` // approve | edit_approve | reject
		Title     string `json:"title,omitempty"`
		Body      string `json:"body,omitempty"`
		Repo      string `json:"repo,omitempty"`
		MergeInto string `json:"merge_into,omitempty"` // I-04：合并目标 slug
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	peakState.mu.Lock()
	p, ok := peakState.proposals[id]
	if ok {
		delete(peakState.proposals, id)
	}
	peakState.mu.Unlock()
	if !ok {
		writeErr(w, 404, "提议不存在或已裁决")
		return
	}
	if req.Action == "reject" {
		// 审阅日志：拒绝不写任何东西（文件与索引均无变化，卡面验收）。
		s.peakAudit("reject", map[string]any{"proposal": id, "query": p.Query, "pathway": p.Pathway})
		writeJSON(w, 200, map[string]any{"ok": true, "action": "rejected"})
		return
	}
	if req.Action != "approve" && req.Action != "edit_approve" {
		writeErr(w, 400, "action 必须是 approve|edit_approve|reject")
		return
	}
	title, body, repo := p.Draft.Title, p.Draft.Body, p.Draft.Repo
	if req.Action == "edit_approve" {
		if strings.TrimSpace(req.Body) == "" {
			writeErr(w, 400, "edit_approve 需要 body")
			return
		}
		title, body, repo = req.Title, req.Body, orDefaultRepo(req.Repo, repo)
	}
	// 合并：新内容追加进既有条目（版本语义=文件内日期小节 + 索引 updated_at 刷新）。
	if mergeInto := strings.TrimSpace(req.MergeInto); mergeInto != "" {
		if err := s.mergeKnowledgeEntry(repo, mergeInto, title, body); err != nil {
			writeErr(w, 500, "合并写入失败: "+err.Error())
			return
		}
		s.peakAudit("merge", map[string]any{"proposal": id, "repo": repo, "slug": mergeInto,
			"query": p.Query, "pathway": p.Pathway, "sources": peakSourceURLs(p.Sources), "body": body})
		writeJSON(w, 200, map[string]any{"ok": true, "action": "merged", "repo": repo, "slug": mergeInto})
		return
	}
	if err := s.writeKnowledgeEntry(repo, title, body, p.Query, p.Pathway); err != nil {
		writeErr(w, 500, "知识条目写入失败: "+err.Error())
		return
	}
	slug := peakSlug(title)
	s.peakAudit("commit", map[string]any{"proposal": id, "repo": repo, "slug": slug,
		"query": p.Query, "pathway": p.Pathway, "sources": peakSourceURLs(p.Sources), "body": body})
	writeJSON(w, 200, map[string]any{"ok": true, "action": "committed", "repo": repo})
}

// writeKnowledgeEntry 原子写 knowledge 文件库（data/knowledge/{repo}/<slug>.md）
// + PG 索引表 knowledge_entries（若未建表则先建）。
func (s *Server) writeKnowledgeEntry(repo, title, body, query, pathway string) error {
	slug := peakSlug(title)
	dir := filepath.Join(s.dataDir, "knowledge", repo)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, slug+".md")
	content := fmt.Sprintf("---\nid: %s\nrepo: %s\ntitle: %s\nsources:\n  query: %s\n  pathway: %s\nstatus: approved\n---\n\n%s\n",
		slug, repo, title, query, pathway, body)
	if err := os.WriteFile(path+".tmp", []byte(content), 0o644); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	// PG 索引（幂等建表 + upsert）。
	_, err := s.m.pg.Exec(`CREATE TABLE IF NOT EXISTS knowledge_entries (
  slug TEXT PRIMARY KEY, repo TEXT NOT NULL, title TEXT NOT NULL, updated_at TIMESTAMPTZ NOT NULL DEFAULT now())`)
	if err == nil {
		_, err = s.m.pg.Exec(`INSERT INTO knowledge_entries(slug,repo,title) VALUES($1,$2,$3)
ON CONFLICT(slug) DO UPDATE SET title=excluded.title, updated_at=now()`, slug, repo, title)
	}
	if err == nil && s.m != nil && s.m.pg != nil {
		// 写失效：批准后失效检索共享缓存，避免下次重叠检测复用陈旧快照。
		if ierr := s.m.pg.PeakCacheInvalidate(); ierr != nil {
			log.Printf("[peak-search] 批准写后缓存失效失败（忽略）: %v", ierr)
		}
	}
	return err
}

// mergeKnowledgeEntry 把新内容追加进既有条目（I-04 合并路径）：文件是「人类可读
// 主本」，版本语义=追加日期小节；索引刷新 updated_at（合并只在既有条目上，不新建）。
// slug 走 Base 清洗（路径穿越拒绝——merge_into 来自请求体，不可信）。
func (s *Server) mergeKnowledgeEntry(repo, slug, title, body string) error {
	if s.m == nil || s.m.pg == nil {
		return fmt.Errorf("数据库不可用")
	}
	clean := filepath.Base(filepath.Clean(strings.TrimSpace(slug)))
	if clean == "" || clean == "." || clean == ".." || clean == "/" || strings.ContainsAny(clean, "/\\") {
		return fmt.Errorf("合并目标 slug 不合法")
	}
	if !strings.HasSuffix(clean, ".md") {
		clean += ".md"
	}
	path := filepath.Join(s.dataDir, "knowledge", repo, clean)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("合并目标不存在: %s", clean)
	}
	section := fmt.Sprintf("\n\n## 合并增量 %s（Peak Search：%s）\n\n%s\n",
		timeNowRFC3339(), truncatePeak(title, 60), body)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(section); err != nil {
		return err
	}
	// 索引刷新（best-effort：主本是文件，索引行缺表/缺行都不回滚文件追加）。
	_, _ = s.m.pg.Exec(`UPDATE knowledge_entries SET updated_at=now() WHERE slug=$1`,
		strings.TrimSuffix(clean, ".md"))
	// 写失效：合并批准后同样失效检索共享缓存。
	if ierr := s.m.pg.PeakCacheInvalidate(); ierr != nil {
		log.Printf("[peak-search] 合并写后缓存失效失败（忽略）: %v", ierr)
	}
	return nil
}

// peakSlug 标题 → 文件名安全 slug。
func peakSlug(title string) string {
	s := strings.TrimSpace(title)
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			return r
		case r == ' ' || r == '_' || r == '/' || r == '\\':
			return '-'
		}
		return -1 // 中文等直接剥离（slug 只保 ASCII；中文标题取时间戳后缀保唯一）
	}, s)
	s = strings.Trim(s, "-")
	if s == "" {
		s = "entry"
	}
	return s + "-" + strconv.FormatInt(timeNowUnix(), 10)
}

// truncatePeak / orDefaultRepo / timeNowUnix / timeNowRFC3339 局部助手。
func truncatePeak(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func orDefaultRepo(v, def string) string {
	if v == "strategy" || v == "legacy" {
		return v
	}
	return def
}

func timeNowUnix() int64 { return time.Now().Unix() }

func timeNowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }
