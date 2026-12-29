package server

// ---------- L-04（0.15.242）WebFuzz 发包工作台：改包重放 + PNG 证据 ----------
//
// POST /api/webfuzz/replay                改包重放：入参 项目 + 来源流量（可空）
//                                         + 改包后的请求原文。发包走该项目 MITM
//                                         代理的受控出口（A-01：不直连），带委派
//                                         任务的身份令牌；目标 host 必须在项目
//                                         scope 内，否则 403 且不落任何记录。
// GET  /api/webfuzz/replays?project_id=   重放历史（新→旧）。
// POST /api/webfuzz/replays/{id}/capture  请求/响应渲染成 PNG 存证据
//                                         （replay_capture，renderstore 落盘）。
// GET  /api/webfuzz/replays/{id}/capture.png  下载证据图。
//
// 与验收口径的对应：
//   * 「发包走受控出口，不直连」：http.Client 的 Transport.Proxy 指向项目代理——
//     每一包都过 egress 闸（含范围外的实际拦截与留痕），API 侧再用 TrafficScopeHosts
//     做一次干净预检（给操作者一个语义化 403，而不是代理的文本拒绝页）。
//   * 「403 且无发包记录」：预检在任何字节发出之前完成；403 路径既不落
//     replay_flows 也不产生流量记录。
//   * PNG 渲染路径（卡面「二选一」）：选定 Go 侧既有渲染管线——
//     renderpipeline.PlaywrightRenderer.RenderHTML（本卡新增的通用入口）出图，
//     renderstore 内容寻址落盘，哈希回写 replay_flows.capture_png。零新依赖。

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderpipeline"
	"github.com/Autumn-27/artex/traffic"
)

const (
	// webfuzzRespCap 是重放响应正文的最大读取量。replay_flows 只存响应头与长度
	//（卡面 DDL），正文不回传也不落库——工作台要的是「改包后目标怎么答」的元
	// 事实，不是整份响应的镜像（那是流量录制的事，代理侧本来就有）。
	webfuzzRespCap = 512 << 10
	// webfuzzReplayTimeout 是单次重放的整体超时。
	webfuzzReplayTimeout = 30 * time.Second
)

type webfuzzReplayRequest struct {
	ProjectID     int64    `json:"project_id"`
	FlowID        string   `json:"flow_id"`         // 来源流量 exchanges.id，可空（纯手写包）
	Request       string   `json:"request"`         // 改包后的请求原文（方法 + URL + 头 + 体）
	Manual        bool     `json:"manual"`          // 人工勾选：显式允许非高价值接口重放
	HighValueTags []string `json:"high_value_tags"` // 人工勾选的高价值标签（非空即人工触发）
	FindingID     int64    `json:"finding_id"`      // 可选：异常响应证据绑定到指定 finding
}

type webfuzzReplay struct {
	ID                int64    `json:"id"`
	FlowID            string   `json:"flow_id,omitempty"`
	StatusCode        int      `json:"status_code"`
	RespLen           int      `json:"resp_len"`
	CapturePNG        string   `json:"capture_png,omitempty"`         // replay_capture 产物哈希
	Error             string   `json:"error,omitempty"`               // 发包失败（连接层）时的说明
	HighValueTags     []string `json:"high_value_tags,omitempty"`     // ARCH-2.3 命中的高价值标签
	Trigger           string   `json:"trigger,omitempty"`             // high_value | manual
	EvidenceBindingID int64    `json:"evidence_binding_id,omitempty"` // 异常响应挂 evidence 的绑定 id
}

// webfuzzReplayHandler 是工作台的主入口。全部校验在任何出网字节之前完成。
func (s *Server) webfuzzReplayHandler(w http.ResponseWriter, r *http.Request) {
	var req webfuzzReplayRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "invalid body")
		return
	}
	if req.ProjectID <= 0 {
		writeErr(w, 400, "project_id 必填")
		return
	}
	if strings.TrimSpace(req.Request) == "" {
		writeErr(w, 400, "request 必填（改包后的请求原文）")
		return
	}
	// 受控出口的前提：项目代理在运行。重放永远不绕开它直连（卡面红线）。
	run, ok := s.m.mitmGet(req.ProjectID)
	if !ok {
		writeErr(w, 409, "项目代理未运行：重放必须走项目代理的受控出口（先在 MITM 中心启动）")
		return
	}
	// 解析请求原文。origin-form（GET /path HTTP/1.1 + Host 头）与 absolute-form
	// 都接受——工作台编辑器给的是从流量里带出来的 origin-form。
	httpReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(req.Request)))
	if err != nil {
		writeErr(w, 400, "请求原文解析失败: "+err.Error())
		return
	}
	// 协议来源：来源流量（有 FlowID 时，含 HTTPS）> 改包原文的绝对形态 > 默认 http。
	// 不能再无条件覆盖成 http，否则 HTTPS 来源流量会走明文/错误的 CONNECT 路径。
	scheme := strings.ToLower(httpReq.URL.Scheme)
	flowURL := ""
	if strings.TrimSpace(req.FlowID) != "" {
		srcScheme, srcURL, err := webfuzzFlowMeta(r.Context(), run, req.FlowID)
		if err != nil {
			writeErr(w, 404, "来源流量不存在: "+req.FlowID)
			return
		}
		flowURL = srcURL
		if srcScheme = strings.ToLower(strings.TrimSpace(srcScheme)); srcScheme != "" {
			scheme = srcScheme
		}
	}
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		writeErr(w, 400, "不支持的重放协议: "+scheme)
		return
	}
	if httpReq.Host == "" {
		writeErr(w, 400, "请求原文缺 Host 头（重放目标判不出）")
		return
	}
	httpReq.URL.Scheme = scheme
	httpReq.URL.Host = httpReq.Host
	httpReq.RequestURI = "" // client.Do 要求清空（原文里它是 origin-form）
	target := httpReq.URL.Hostname()
	if target == "" {
		writeErr(w, 400, "重放目标 host 判不出（检查 Host 头）")
		return
	}
	// 范围预检：目标 host 必须落在项目某委派任务的 scope 内。匹配语义与
	// traffic.hostAllowed 一致（trim + 大小写不敏感的精确比较）——那边的闸是
	// 最终裁决，这里只是把「必然被拒的包」提前变成干净的 403。
	tasks, err := mitmProjectTasks(s.m.pg, req.ProjectID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	chosenTask := int64(0)
	for _, taskID := range tasks {
		hosts, err := s.m.pg.TrafficScopeHosts(taskID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if hostInList(hosts, target) {
			chosenTask = taskID
			break
		}
	}
	if chosenTask <= 0 {
		// 验收红线：403 且无发包记录——不落 replay_flows，不发任何字节。
		writeErr(w, 403, fmt.Sprintf("目标 %q 不在项目范围内（项目委派任务 %d 个）", target, len(tasks)))
		return
	}

	// ARCH-2.3 高价值门槛：仅对登录/鉴权/上传/支付/参数敏感/状态变更标签
	// 或人工勾选（manual / high_value_tags 非空）触发；禁止全量 fuzz。
	var tags []string
	trigger := ""
	manualTags := normalizeWebfuzzTags(req.HighValueTags)
	switch {
	case req.Manual, len(manualTags) > 0:
		trigger = "manual"
		tags = manualTags
	default:
		tags = webfuzzHighValueTags(httpReq.Method, req.Request, flowURL)
		if len(tags) == 0 {
			writeErr(w, 403, "非高价值接口且未人工勾选：WebFuzz 禁止全量 fuzz")
			return
		}
		trigger = "high_value"
	}

	// 出包：任务令牌放在 proxyURL.User（userinfo 的用户位、空口令），Go 会为
	// 普通 HTTP 请求与 HTTPS CONNECT 隧道都生成 Proxy-Authorization: Basic base64("令牌:")，
	// 与 traffic/egress.go 的 parseProxyAuthTask 口径一致。不写内层请求头，避免
	// CONNECT 隧道把能力凭据透传给目标站。
	// P1-6：与 2.2 的活动轨迹回填同口径解析 chosenTask 的唯一 running intent，
	// 签进令牌，使录制的 exchanges 带 (egress_task_id, intent_id) 归属；
	// 无活动意图、多意图歧义或意图属于他任务时一律 0，不跨任务借用。
	intentTask, intentID := s.m.pg.ActiveIntentForTasks(r.Context(), []int64{chosenTask})
	if intentTask != chosenTask {
		intentID = 0
	}
	token := traffic.SignEgressToken(chosenTask, intentID)
	// 出网身份唯一来自 proxyURL.User（与 egressGate CONNECT 口径一致），
	// 同时剥离内层 Proxy-Authorization、X-Artex-Task-Token 与 X-Artex-Intent-ID，
	// 防止重放原文携带任意有效身份令牌绕过 chosenTask 的项目范围预检或伪造流量归属。
	httpReq.Header.Del("Proxy-Authorization")
	httpReq.Header.Del("X-Artex-Task-Token")
	httpReq.Header.Del(traffic.EgressIntentHeader)
	proxyURL := &url.URL{Scheme: "http", Host: run.addr, User: url.UserPassword(token, "")}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableCompression: true}
	if scheme == "https" {
		// HTTPS 重放经项目 MITM 代理时，目标站证书由项目 CA 签发；必须信任该 CA。
		// CA 加载失败一律 fail-closed（绝不 InsecureSkipVerify 或退回系统根静默放行）。
		pool, err := webfuzzMITMCAPool(s, req.ProjectID, run)
		if err != nil {
			writeErr(w, 409, "项目 MITM CA 不可用，HTTPS 重放已拒绝: "+err.Error())
			return
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   webfuzzReplayTimeout,
	}
	// WEBFUZZ-CONN-1：每次重放新建 Transport，不关空闲连接会为每个经本地代理的
	// 请求留下一个 keep-alive 连接到进程退出（长时间压测会耗尽 fd）。
	defer client.CloseIdleConnections()
	// ARCH-2.3 单任务次数上限：所有预检（范围/高价值/CA）通过后才原子预留一格，
	// 超额 429 且不发包、不落 replay_flows。
	if _, err := s.m.pg.ReserveWebfuzzQuota(chosenTask, webfuzzMaxPerTask); err != nil {
		if errors.Is(err, db.ErrWebfuzzQuotaExceeded) {
			writeErr(w, 429, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	startTS := time.Now().Unix()
	resp, err := client.Do(httpReq.WithContext(r.Context()))
	if err != nil {
		// 连接层失败也是一次真实尝试：照实落行（status 0 + 错误说明），历史里
		// 看得见试过什么。这不是范围拒绝——范围拒绝在上一段就已返回。
		msg := clipString("REPLAY_ERROR: "+err.Error(), 500)
		safeReq, _ := credentialRedact(req.Request)
		id, saveErr := s.m.pg.SaveReplayFlowWithMeta(req.ProjectID, chosenTask, req.FlowID,
			safeReq, 0, msg, 0, strings.Join(tags, ","), trigger, 0)
		if saveErr != nil {
			writeErr(w, 500, saveErr.Error())
			return
		}
		// P2-54：连接层失败（未触达目标）返还预留配额，不消耗单任务 ≤20 次预算。
		if rerr := s.m.pg.RefundWebfuzzQuota(chosenTask); rerr != nil {
			log.Printf("[webfuzz] 失败返还配额失败 task=%d: %v", chosenTask, rerr)
		}
		writeJSON(w, 200, webfuzzReplay{ID: id, FlowID: req.FlowID, Error: err.Error(),
			HighValueTags: tags, Trigger: trigger})
		return
	}
	defer resp.Body.Close()
	body, truncated := readCapped(resp.Body, webfuzzRespCap)
	respLen := len(body)
	head := webfuzzResponseHead(resp, respLen, truncated)
	tagText := strings.Join(tags, ",")
	var bindingID int64
	if webfuzzAnomalyStatus(resp.StatusCode) {
		bindingID = s.bindWebfuzzEvidence(r.Context(), run, chosenTask, intentID, req.FindingID,
			target, httpReq.Method, resp.StatusCode, startTS, tags, trigger)
	}
	// 凭据剥离：请求原文与响应头作为证据落库前统一脱敏（范围预检/全量转义不变）。
	safeReq, _ := credentialRedact(req.Request)
	safeHead, _ := credentialRedact(head)
	id, err := s.m.pg.SaveReplayFlowWithMeta(req.ProjectID, chosenTask, req.FlowID,
		safeReq, resp.StatusCode, safeHead, respLen, tagText, trigger, bindingID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, webfuzzReplay{ID: id, FlowID: req.FlowID,
		StatusCode: resp.StatusCode, RespLen: respLen,
		HighValueTags: tags, Trigger: trigger, EvidenceBindingID: bindingID})
}

// hostInList 与 traffic.hostAllowed 同语义的范围匹配（trim + EqualFold 精确比较）。
func hostInList(hosts []string, host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	for _, h := range hosts {
		if strings.EqualFold(strings.TrimSpace(h), host) {
			return true
		}
	}
	return false
}

// webfuzzMITMCAPool 从项目代理的受控数据目录加载 MITM CA 公钥证书。
// 路径只由项目 id 派生（traffic.CACertPath → Manager.MitmProjectDir），不接受
// 请求中的任意路径；越出项目目录、证书缺失或 PEM 无效一律报错，由调用方 fail-closed。
func webfuzzMITMCAPool(s *Server, projectID int64, run *mitmRun) (*x509.CertPool, error) {
	certPath := run.tr.CACertPath()
	base := filepath.Clean(s.m.MitmProjectDir(projectID))
	rel, err := filepath.Rel(base, filepath.Clean(certPath))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("CA 证书路径越出项目数据目录")
	}
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("读取 CA 证书失败: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("CA 证书 PEM 无效")
	}
	return pool, nil
}

// webfuzzFlowMeta 取来源流量的 scheme 与 URL（scheme 决定是否走 CONNECT，
// URL 参与高价值标签判定）。复用 ReadEvidence 只为读元数据，不持有正文。
func webfuzzFlowMeta(ctx context.Context, run *mitmRun, flowID string) (string, string, error) {
	scheme, flowURL := "", ""
	err := run.tr.ReadEvidence(ctx, []string{flowID}, func(e traffic.EvidenceExchange) error {
		flowURL = e.URL
		if u, err := url.Parse(e.URL); err == nil && u.Scheme != "" {
			scheme = u.Scheme
		}
		return nil
	})
	return scheme, flowURL, err
}

func readCapped(r io.Reader, cap int) ([]byte, bool) {
	b, err := io.ReadAll(io.LimitReader(r, int64(cap)+1))
	if err != nil {
		return b, false
	}
	if len(b) > cap {
		return b[:cap], true
	}
	return b, false
}

// webfuzzResponseHead 拼响应面原文：状态行 + 头（键排序求稳定）+ 截断标注。
func webfuzzResponseHead(resp *http.Response, bodyLen int, truncated bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", resp.Proto, resp.Status)
	keys := make([]string, 0, len(resp.Header))
	for k := range resp.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range resp.Header[k] {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	if truncated {
		fmt.Fprintf(&b, "…[truncated] 正文只保留了前 %d 字节\n", bodyLen)
	}
	return b.String()
}

func clipString(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return clipUTF8Bytes(s, n) + "…"
	}
	return s
}

// webfuzzReplaysHandler 重放历史（按项目，新→旧）。
func (s *Server) webfuzzReplaysHandler(w http.ResponseWriter, r *http.Request) {
	projectID, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("project_id")), 10, 64)
	if err != nil || projectID <= 0 {
		writeErr(w, 400, "project_id 必填")
		return
	}
	items, err := s.m.pg.ListReplayFlows(projectID, 200)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// webfuzzCaptureHandler 把一条重放的请求/响应渲染成 PNG 证据。幂等：已出图的
// 行直接返回既有哈希（内容寻址存储下重复出图只会得到同一张图）。
func (s *Server) webfuzzCaptureHandler(w http.ResponseWriter, r *http.Request) {
	row, ok := s.webfuzzReplayRow(w, r)
	if !ok {
		return
	}
	if row.CapturePNG != "" {
		writeJSON(w, 200, map[string]any{"capture_png": row.CapturePNG, "url": webfuzzCaptureURL(row.ID)})
		return
	}
	page := webfuzzCaptureHTML(row)
	png, err := (&renderpipeline.PlaywrightRenderer{}).RenderHTML(r.Context(), page)
	if err != nil {
		if errors.Is(err, renderpipeline.ErrRendererUnavailable) {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	hash, err := s.renderStore().Save(png)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := s.m.pg.SetReplayFlowCapture(row.ID, hash); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"capture_png": hash, "url": webfuzzCaptureURL(row.ID)})
}

// webfuzzCaptureImageHandler 下载证据图。归属校验 = replay 行本身（操作台 JWT），
// capture_png 为空 = 还没出过图。
func (s *Server) webfuzzCaptureImageHandler(w http.ResponseWriter, r *http.Request) {
	row, ok := s.webfuzzReplayRow(w, r)
	if !ok {
		return
	}
	if row.CapturePNG == "" {
		writeErr(w, 404, "该重放尚未生成 PNG 证据")
		return
	}
	png, err := s.renderStore().ReadAll(row.CapturePNG)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(png)))
	w.Write(png) //nolint:errcheck // 客户端中断的下载不值得记日志
}

func webfuzzCaptureURL(id int64) string {
	return fmt.Sprintf("/api/webfuzz/replays/%d/capture.png", id)
}

func (s *Server) webfuzzReplayRow(w http.ResponseWriter, r *http.Request) (*db.ReplayFlow, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "invalid replay id")
		return nil, false
	}
	row, err := s.m.pg.GetReplayFlow(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return nil, false
	}
	if row == nil {
		writeErr(w, 404, "重放记录不存在")
		return nil, false
	}
	return row, true
}

// webfuzzCaptureHTML 拼证据页。全量转义——请求/响应原文是证据，绝不能当标记
// 渲染（与 renderpipeline.buildAnnotatedHTML 同一纪律）。这里不复用那半个页面：
// 标注页的「红框」横幅语义对重放证据是错的，证据页讲的是「这一包发了什么、
// 目标答了什么」。
func webfuzzCaptureHTML(row *db.ReplayFlow) []byte {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><meta charset="utf-8"><style>
body{margin:0;background:#fff;font:13px/1.55 "SFMono-Regular",Consolas,Menlo,monospace;}
.wrap{padding:12px 16px;}
.bar{font:600 13px system-ui,sans-serif;color:#1e3a8a;background:#eff6ff;border:1px solid #bfdbfe;
border-radius:4px;padding:4px 10px;margin-bottom:10px;display:inline-block;}
h2{font:600 13px system-ui,sans-serif;color:#374151;margin:12px 0 4px;}
pre{margin:0;padding:8px 10px;background:#f9fafb;border:1px solid #e5e7eb;border-radius:4px;
white-space:pre-wrap;word-break:break-all;}
</style></head><body><div class="wrap">`)
	fmt.Fprintf(&b, `<div class="bar">WebFuzz 重放证据 · 重放 #%d · 项目 %d · 来源流量 %s · 抓取于 %s</div>`,
		row.ID, row.ProjectID, func() string {
			if row.FlowID == "" {
				return "（手写包）"
			}
			return "#" + row.FlowID
		}(), time.Now().Format("2006-01-02 15:04:05"))
	b.WriteString(`<h2>请求原文</h2><pre>`)
	b.WriteString(html.EscapeString(row.Request))
	b.WriteString(`</pre><h2>响应（状态 `)
	b.WriteString(strconv.Itoa(row.StatusCode))
	fmt.Fprintf(&b, `，正文 %d 字节）</h2><pre>`, row.RespLen)
	b.WriteString(html.EscapeString(row.ResponseHead))
	b.WriteString(`</pre></div></body></html>`)
	return []byte(b.String())
}
