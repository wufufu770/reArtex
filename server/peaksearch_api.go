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
//
// P1-4 / P1-19（0.18.531 上线前加固）：
//   - 出口 TLS 校验仅在合法录制代理 CA（存在且可解析 PEM）时跳过；直连/代理两条
//     分支均由 netguard 段守卫覆盖，代理分支另逐请求 CheckURLHost 预检真实目标；
//   - 人工专属升级为「服务端操作者会话/角色 + UI 头 + 一次性 nonce」双要素，并把
//     3.1 声明的四条件（高/严重漏洞 + 无现成验证信息 + 已确认暴露面 + 允许出网）
//     落成服务端出网前置校验（不满足 403，满足/拒绝均落审计字段）。

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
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
	"github.com/Autumn-27/artex/traffic"
	"github.com/golang-jwt/jwt/v5"
)

// peakSearchUIHeader 是人工界面的显式标识头。
const peakSearchUIHeader = "X-Peak-Search-UI"

const (
	// peakOperatorSubject / peakOperatorRole 是当前单管理员 JWT 模型下唯一可靠的
	// 操作者身份（auth.go signJWT 恒签 subject=ARTEX；无角色表，不能以
	// runProfileOperator 的无 token 兜底值 "ARTEX" 作授权依据）。
	peakOperatorSubject = "ARTEX"
	peakOperatorRole    = "operator"
	peakNonceTTL        = 5 * time.Minute
	peakNonceMax        = 4096
)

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

// ── P1-19：服务端操作者会话/角色 + UI 头双要素 + 一次性 nonce ────────────────

type peakOperatorSession struct {
	Subject string
	Role    string
	Nonce   string
}

// peakFourConditions 是 3.1 声明的四条件服务端判定结果（全部来自 DB/服务端配置，
// 不采信请求体自陈布尔值）。
type peakFourConditions struct {
	AnchorFindingID   int64  `json:"anchor_finding_id"`
	EgressApplicable  bool   `json:"egress_applicable"`
	HighOrCritical    bool   `json:"high_or_critical_vuln"`
	NoReadyValidation bool   `json:"no_ready_validation_info"`
	ConfirmedExposure bool   `json:"confirmed_exposure"`
	EgressAllowed     bool   `json:"egress_allowed"`
	EgressReason      string `json:"egress_reason,omitempty"`
	DenyReason        string `json:"deny_reason,omitempty"`
}

type peakGateInfo struct {
	Session    peakOperatorSession
	Conditions peakFourConditions
}

type peakGateContextKey struct{}

func peakGateFromCtx(ctx context.Context) (peakGateInfo, bool) {
	info, ok := ctx.Value(peakGateContextKey{}).(peakGateInfo)
	return info, ok
}

type peakNonceEntry struct {
	subject string
	issued  time.Time
}

// peakNonceLedger 是服务端一次性 UI 凭证的有界台账（TTL + 容量上限）。
var peakNonceLedger = struct {
	mu      sync.Mutex
	entries map[string]peakNonceEntry
}{entries: map[string]peakNonceEntry{}}

func peakNoncePruneLocked(now time.Time) {
	for k, e := range peakNonceLedger.entries {
		if now.Sub(e.issued) > peakNonceTTL {
			delete(peakNonceLedger.entries, k)
		}
	}
	for len(peakNonceLedger.entries) >= peakNonceMax {
		for k := range peakNonceLedger.entries {
			delete(peakNonceLedger.entries, k)
			break
		}
	}
}

func peakIssueNonce(subject string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "" // fail-closed
	}
	nonce := hex.EncodeToString(buf)
	now := time.Now()
	peakNonceLedger.mu.Lock()
	defer peakNonceLedger.mu.Unlock()
	peakNoncePruneLocked(now)
	peakNonceLedger.entries[nonce] = peakNonceEntry{subject: subject, issued: now}
	return nonce
}

func peakConsumeNonce(nonce, subject string) bool {
	if nonce == "" || subject == "" {
		return false
	}
	peakNonceLedger.mu.Lock()
	defer peakNonceLedger.mu.Unlock()
	e, ok := peakNonceLedger.entries[nonce]
	delete(peakNonceLedger.entries, nonce) // 一次性：任何消费尝试都抹掉，防重放探测
	return ok && e.subject == subject && time.Since(e.issued) <= peakNonceTTL
}

func peakNonceAuditHash(nonce string) string {
	if nonce == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(nonce))
	return hex.EncodeToString(sum[:8])
}

func peakOperatorValid(sess peakOperatorSession) bool {
	return sess.Subject == peakOperatorSubject && sess.Role == peakOperatorRole && sess.Nonce != ""
}

// peakOperatorSession 从请求 JWT 校验服务端操作者会话与角色。当前系统单账号
// JWT 模型（无角色表，runProfileOperator 在无 token 时兜底 "ARTEX" 不可作授权
// 依据），唯一可靠的操作者判据是「持有本服务 jwtKey 签发的未过期 HS256 JWT 且
// subject==ARTEX」；密钥缺失则 fail-closed。
func (s *Server) peakOperatorSession(r *http.Request) (peakOperatorSession, string) {
	if len(s.jwtKey) == 0 {
		return peakOperatorSession{}, "尖峰探索操作者会话密钥不可用（fail-closed）"
	}
	tok := extractToken(r)
	if tok == "" || !verifyJWT(tok, s.jwtKey) {
		return peakOperatorSession{}, "尖峰探索仅限已认证人工操作者会话"
	}
	t, err := jwt.Parse(tok, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return s.jwtKey, nil
	})
	if err != nil || t == nil || !t.Valid {
		return peakOperatorSession{}, "尖峰探索仅限已认证人工操作者会话"
	}
	sub, err := t.Claims.GetSubject()
	if err != nil || strings.TrimSpace(sub) != peakOperatorSubject {
		return peakOperatorSession{}, "尖峰探索仅限操作者角色（" + peakOperatorSubject + "）"
	}
	return peakOperatorSession{Subject: peakOperatorSubject, Role: peakOperatorRole}, ""
}

// requirePeakUI 是 human-only 双要素守卫：
//
//	① 显式 UI 头 `X-Peak-Search-UI: 1`（缺失即 403，人工专属纪律零放宽）；
//	② 服务端操作者会话/角色 + 一次性 nonce（由 peakOperatorGate 在 HTTP 路由
//	   边界验签并写入 context，handler 消费一次，重放/伪造即 403）。
//
// fail-closed 说明：当前 handler 本身没有独立可靠的操作者身份来源，故操作者
// 校验前移到 registerPeakSearchRoutes 的 peakOperatorGate——所有 HTTP 入口必经
// 该闸，无有效操作者 JWT 在进 handler 前即被 403；仅包内单测直接调用 handler
// （不经 mux、无 HTTP 入口）时 context 不含 gate 信息，维持 UI 头单测形态。
func requirePeakUI(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(peakSearchUIHeader) != "1" {
		writeErr(w, 403, "尖峰探索仅限人工界面（缺少 UI 标识头）")
		return false
	}
	if info, ok := peakGateFromCtx(r.Context()); ok {
		if !peakOperatorValid(info.Session) || !peakConsumeNonce(info.Session.Nonce, info.Session.Subject) {
			writeErr(w, 403, "尖峰探索仅限已认证人工操作者会话（一次性 UI 凭证失效）")
			return false
		}
	}
	return true
}

// peakAuditGate 为前置闸门写审计（放行与拒绝均记录操作者、一次性 nonce 摘要和
// 四条件判定）。N-2：审计写入失败一律上抛，由闸门 fail-closed 拒绝，
// 不允许出现「无审计痕迹的越闸放行」。
func (s *Server) peakAuditGate(action, subject string, conds peakFourConditions, nonce string) error {
	if s.m == nil || s.m.pg == nil {
		return errors.New("审计链未连接")
	}
	actor := subject
	if actor == "" {
		actor = "peak-search:gate"
	}
	payload, err := json.Marshal(map[string]any{
		"four_conditions": conds,
		"ui_nonce_sha256": peakNonceAuditHash(nonce),
		"gate_action":     action,
	})
	if err != nil {
		return err
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: actor, ToolName: "peak_search", Action: action, Payload: payload, Source: "peaksearch",
	}); err != nil {
		log.Printf("[peak-search] 前置闸审计写入失败: %v", err)
		return err
	}
	return nil
}

// peakEgressAllowed 判定「允许出网」条件：目标先过 netguard 恒拒/受限段守卫，
// 再要求命中 operator 启动期登记的 enrich 平台通道最小主机表（文件缺失/损坏 =
// 空白名单全拒，与 traffic/platform_channels.go 同口径）。
func peakEgressAllowed(rawURL string) (bool, string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false, "目标不是合法 http(s) URL"
	}
	if err := netguard.AgentEgress.CheckURLHost(u.String()); err != nil {
		return false, "出网段守卫拒绝（" + err.Error() + "）"
	}
	path := strings.TrimSpace(os.Getenv(traffic.EnvPlatformChannels))
	if path == "" {
		return false, "未登记允许出网平台通道（" + traffic.EnvPlatformChannels + " 缺失=全拒）"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, "允许出网通道配置不可读（fail-closed）"
	}
	var chans []traffic.PlatformChannel
	if err := json.Unmarshal(raw, &chans); err != nil {
		return false, "允许出网通道配置非法（fail-closed）"
	}
	host := strings.ToLower(u.Hostname())
	for _, ch := range chans {
		if !strings.EqualFold(strings.TrimSpace(ch.Name), peakPlatformChannel) {
			continue
		}
		for _, h := range ch.Hosts {
			h = strings.ToLower(strings.TrimSpace(h))
			if h == "" {
				continue
			}
			if h == host || (strings.HasPrefix(h, ".") && (strings.HasSuffix(host, h) || host == strings.TrimPrefix(h, "."))) {
				return true, peakPlatformChannel + ":" + h
			}
		}
	}
	return false, "目标主机不在允许出网通道白名单"
}

// peakEvaluateFourConditions 把 3.1 的四条件写成服务端前置校验：
//  1. 高/严重漏洞：锚点 finding.severity ∈ {high, critical}；
//  2. 无现成验证信息：无 reproduced 复测、无 done 验证队列行、evidence_status≠verified；
//  3. 已确认暴露面：finding.status=confirmed 且 asset_ids 关联到真实资产；
//  4. 允许出网：目标过 netguard 段守卫且命中 enrich 通道最小主机表。
//
// P1-19（B-1 后复审收口）：所有非人工粘贴（text 为空）路径均属出网路径，
// 一律过四条件；纯关键词查询与离线粘贴不触网，但纯关键词也不得装配网络检索链。
// 任一不满足则 DenyReason 非空 ⇒ 403。
func (s *Server) peakEvaluateFourConditions(ctx context.Context, findingID, taskID int64, query, text string) peakFourConditions {
	out := peakFourConditions{}
	target := strings.TrimSpace(query)
	out.EgressApplicable = strings.TrimSpace(text) == ""
	if !out.EgressApplicable {
		return out
	}
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		out.DenyReason = "外网检索仅接受 http(s) URL；纯关键词查询请改用离线粘贴 text"
		return out
	}
	if s.m == nil || s.m.pg == nil {
		out.DenyReason = "尖峰探索存储不可用，无法核验前置条件"
		return out
	}
	pg := s.m.pg
	anchor := findingID
	if anchor > 0 {
		var ownerTask int64
		if err := pg.QueryRowContext(ctx, `SELECT COALESCE(task_id,0) FROM findings WHERE id=$1`, anchor).Scan(&ownerTask); err != nil || taskID <= 0 || ownerTask != taskID {
			out.DenyReason = "锚点 finding_id 不存在或不属于当前 task_id"
			return out
		}
	} else if taskID > 0 {
		if err := pg.QueryRowContext(ctx, `SELECT id FROM findings
			WHERE task_id=$1 AND lower(severity) IN ('high','critical') ORDER BY id DESC LIMIT 1`, taskID).Scan(&anchor); err != nil {
			out.DenyReason = "缺少可核验的高/严重漏洞锚点（finding_id / task_id）"
			return out
		}
	} else {
		out.DenyReason = "缺少可核验的高/严重漏洞锚点（finding_id / task_id）"
		return out
	}
	out.AnchorFindingID = anchor

	var highOrCritical, noReadyValidation, confirmedExposure bool
	err := pg.QueryRowContext(ctx, `
SELECT
  lower(COALESCE(f.severity,'')) IN ('high','critical'),
  (lower(COALESCE(f.evidence_status,'')) <> 'verified'
    AND NOT EXISTS (SELECT 1 FROM finding_retests r WHERE r.finding_id=f.id AND r.verdict='reproduced')
    AND (to_regclass('public.finding_validation_queue') IS NULL
         OR NOT EXISTS (SELECT 1 FROM finding_validation_queue q WHERE q.finding_id=f.id AND q.status='done'))),
  (f.status='confirmed'
    AND jsonb_array_length(COALESCE(f.asset_ids,'[]'::jsonb)) > 0
    AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(COALESCE(f.asset_ids,'[]'::jsonb)) e(aid)
                JOIN assets a ON a.id::text = e.aid))
FROM findings f WHERE f.id=$1`, anchor).Scan(&highOrCritical, &noReadyValidation, &confirmedExposure)
	if err != nil {
		out.DenyReason = "漏洞前置条件读库失败（fail-closed）"
		return out
	}
	out.HighOrCritical = highOrCritical
	out.NoReadyValidation = noReadyValidation
	out.ConfirmedExposure = confirmedExposure
	allowed, reason := peakEgressAllowed(target)
	out.EgressAllowed = allowed
	out.EgressReason = reason
	switch {
	case !out.HighOrCritical:
		out.DenyReason = "仅高/严重漏洞可发起尖峰外网检索"
	case !out.NoReadyValidation:
		out.DenyReason = "该漏洞已有现成验证信息，无需尖峰外网检索"
	case !out.ConfirmedExposure:
		out.DenyReason = "暴露面尚未确认（需 confirmed 且关联已发现资产）"
	case !out.EgressAllowed:
		out.DenyReason = "不允许出网：" + out.EgressReason
	}
	return out
}

// peakOperatorGate 是所有 peaksearch HTTP 路由的 fail-closed 前置闸：
// UI 头 → 操作者会话/角色 → 一次性 nonce → 外网检索四条件 → 注入 ctx。
func (s *Server) peakOperatorGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		audit := func(action, subject string, conds peakFourConditions, nonce string) bool {
			if err := s.peakAuditGate(action, subject, conds, nonce); err != nil {
				writeErr(w, 503, "尖峰探索审计链不可用（fail-closed）")
				return false
			}
			return true
		}
		// 卡1/P1-20：分功能独立开关，显式 false 即 403 并落拒绝审计。
		if !db.FeatureEnabled("peak_search") {
			if !audit("gate_denied", "", peakFourConditions{DenyReason: "feature_disabled:peak_search"}, "") {
				return
			}
			writeErr(w, 403, "尖峰探索功能开关已关闭（feature_disabled:peak_search）")
			return
		}
		if r.Header.Get(peakSearchUIHeader) != "1" {
			writeErr(w, 403, "尖峰探索仅限人工界面（缺少 UI 标识头）")
			return
		}
		sess, denyReason := s.peakOperatorSession(r)
		if sess.Subject == "" {
			if !audit("gate_denied", "", peakFourConditions{DenyReason: denyReason}, "") {
				return
			}
			writeErr(w, 403, denyReason)
			return
		}
		sess.Nonce = peakIssueNonce(sess.Subject)
		if sess.Nonce == "" {
			if !audit("gate_denied", sess.Subject, peakFourConditions{DenyReason: "一次性 UI 凭证签发失败"}, "") {
				return
			}
			writeErr(w, 403, "尖峰探索 UI 凭证不可用（fail-closed）")
			return
		}
		var conds peakFourConditions
		if r.Method == http.MethodPost && r.URL.Path == "/api/peak-search/search" {
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512<<10))
			if err != nil {
				peakConsumeNonce(sess.Nonce, sess.Subject)
				writeErr(w, 400, "bad json: "+err.Error())
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var probe struct {
				Query     string `json:"query"`
				Text      string `json:"text,omitempty"`
				TaskID    int64  `json:"task_id,omitempty"`
				FindingID int64  `json:"finding_id,omitempty"`
			}
			if err := json.Unmarshal(raw, &probe); err != nil {
				peakConsumeNonce(sess.Nonce, sess.Subject)
				writeErr(w, 400, "bad json: "+err.Error())
				return
			}
			conds = s.peakEvaluateFourConditions(r.Context(), probe.FindingID, probe.TaskID, probe.Query, probe.Text)
			if conds.DenyReason != "" {
				if !audit("gate_denied", sess.Subject, conds, sess.Nonce) {
					peakConsumeNonce(sess.Nonce, sess.Subject)
					return
				}
				peakConsumeNonce(sess.Nonce, sess.Subject)
				writeErr(w, 403, "尖峰探索前置条件不满足: "+conds.DenyReason)
				return
			}
		}
		if !audit("gate_allowed", sess.Subject, conds, sess.Nonce) {
			peakConsumeNonce(sess.Nonce, sess.Subject)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peakGateContextKey{}, peakGateInfo{
			Session: sess, Conditions: conds,
		})))
	})
}

// registerPeakSearchRoutes 注册三端点（全部经 peakOperatorGate fail-closed 守卫）。
func (s *Server) registerPeakSearchRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/peak-search/search", s.peakOperatorGate(http.HandlerFunc(s.peakSearch)))
	mux.Handle("GET /api/peak-search/proposals", s.peakOperatorGate(http.HandlerFunc(s.peakProposalsGet)))
	mux.Handle("POST /api/peak-search/proposals/{id}/decide", s.peakOperatorGate(http.HandlerFunc(s.peakProposalDecide)))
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
	if err := decode(r, &req); err != nil {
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
		info, ok := peakGateFromCtx(r.Context())
		if !ok || !info.Conditions.EgressApplicable || info.Conditions.DenyReason != "" {
			writeErr(w, 403, "尖峰探索外网前置四条件未通过（禁止纯关键词/无锚点出网）")
			return
		}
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
	// 查询词、路径与来源 URL 摘要；P1-19 追加操作者会话/一次性 nonce 摘要与四条件。
	searchDetail := map[string]any{
		"query": req.Query, "repo": repo, "pathway": pathway,
		"sources": peakSourceURLs(docs), "overlaps": len(overlaps),
	}
	if info, ok := peakGateFromCtx(r.Context()); ok {
		searchDetail["operator_subject"] = info.Session.Subject
		searchDetail["operator_role"] = info.Session.Role
		searchDetail["ui_nonce_sha256"] = peakNonceAuditHash(info.Session.Nonce)
		searchDetail["four_conditions"] = info.Conditions
	}
	s.peakAudit("search", searchDetail)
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
				if allowed, _ := peakEgressAllowed(endpoint); !allowed {
					continue // 未命中 enrich 平台通道白名单的 MCP 端点一律不装配
				}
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

// peakProxyDialContext 代理分支的 netguard 拨号守卫：恒拒黑面（云元数据/链路本地
// 等，任何开关都不放开）在拨号层无条件拦下；非环回代理地址走 AgentEgress 的
// ResolveOnceDialContext 完整段守卫。operator 显式配置的本地录制代理（常见于
// 127.0.0.1）允许环回建连，真实目标由 proxyURLGuardTransport 逐请求 CheckURLHost
// 判定，不放开任何目标侧环回逃生。
func peakProxyDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		if _, forbidden := netguard.ForbiddenIP(ip); forbidden {
			return nil, fmt.Errorf("[%s] 拒绝连接受限地址 %s（任何开关都不放开）", netguard.AgentEgress.Name, ip)
		}
		if ip.IsLoopback() {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
		}
	}
	return netguard.AgentEgress.Transport(nil).DialContext(ctx, network, addr)
}

// peakProxyClient 录制代理口径出口客户端（P1-4，对照 finding_retests.go:499-544）：
//   - TLS：仅当录制代理 CA 明确存在且可解析 PEM 时保留 InsecureSkipVerify 并加载
//     RootCAs；全局代理/直连一律默认校验证书，绝不因为「配了代理」放宽 TLS；
//   - 两条分支均施加 netguard 段守卫：直连以 ResolveOnceDialContext 为拨号期权威
//     判据；代理分支拨号守卫覆盖代理地址，并由 proxyURLGuardTransport 逐请求对
//     真实目标做 CheckURLHost（受限段/恒拒黑面），拨号守卫只看见代理地址；
//   - 三条网络检索路径共用本客户端：平台通道身份（peakChannelTransport，含 CONNECT
//     ProxyConnectHeader）+ netguard.CheckRedirect（拒绝跨主机重定向与协议降级）。
func (s *Server) peakProxyClient() *http.Client {
	tr := &http.Transport{
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 8 * time.Second,
		// 默认直连拨号守卫；代理分支下面再替换为 peakProxyDialContext。
		DialContext: netguard.AgentEgress.Transport(nil).DialContext,
	}
	proxyAddr, caFile := "", ""
	if s.m != nil {
		proxyAddr = strings.TrimSpace(s.m.ProxyAddr())
		if proxyAddr != "" && s.m.TrafficEnabled() {
			caFile = s.m.ProxyCACert()
		}
	}
	if caFile != "" {
		if pemBytes, rerr := os.ReadFile(caFile); rerr == nil {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(pemBytes) {
				// 录制代理 CA 明确存在且可解析 PEM：以该 CA 作为唯一信任根校验
				// 代理重签证书，不再全局 InsecureSkipVerify（RootCAs 才真正生效）。
				tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		}
	}
	var rt http.RoundTripper = tr
	if proxyAddr != "" {
		if pu, perr := url.Parse(proxyAddr); perr == nil && (pu.Scheme == "http" || pu.Scheme == "https") {
			tr.Proxy = http.ProxyURL(pu)
			tr.ProxyConnectHeader = http.Header{peakPlatformChannelHeader: []string{peakPlatformChannel}}
			tr.DialContext = peakProxyDialContext
			rt = proxyURLGuardTransport{base: tr}
		}
	}
	return &http.Client{
		Timeout:       20 * time.Second,
		Transport:     peakChannelTransport{base: rt, channel: peakPlatformChannel},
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
func (s *Server) peakAudit(action string, detail map[string]any) error {
	pg := s.m.pg
	if pg == nil {
		return errors.New("审计链未装配")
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
		log.Printf("[peak-search] 审计写入失败 action=%s: %v", action, err)
		return err
	}
	return nil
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
	// P2-69：任何校验失败或写盘失败都回填提议，避免人工草稿永久丢失。
	restore := func() {
		peakState.mu.Lock()
		peakState.proposals[id] = p
		peakState.mu.Unlock()
	}
	if req.Action == "reject" {
		// 审阅日志：拒绝不写任何东西（文件与索引均无变化，卡面验收）。
		s.peakAudit("reject", map[string]any{"proposal": id, "query": p.Query, "pathway": p.Pathway})
		writeJSON(w, 200, map[string]any{"ok": true, "action": "rejected"})
		return
	}
	if req.Action != "approve" && req.Action != "edit_approve" {
		restore()
		writeErr(w, 400, "action 必须是 approve|edit_approve|reject")
		return
	}
	title, body, repo := p.Draft.Title, p.Draft.Body, p.Draft.Repo
	if req.Action == "edit_approve" {
		if strings.TrimSpace(req.Body) == "" {
			restore()
			writeErr(w, 400, "edit_approve 需要 body")
			return
		}
		title, body, repo = req.Title, req.Body, orDefaultRepo(req.Repo, repo)
	}
	// 合并：新内容追加进既有条目（版本语义=文件内日期小节 + 索引 updated_at 刷新）。
	if mergeInto := strings.TrimSpace(req.MergeInto); mergeInto != "" {
		if err := s.mergeKnowledgeEntry(repo, mergeInto, title, body); err != nil {
			restore()
			writeErr(w, 500, "合并写入失败: "+err.Error())
			return
		}
		if aerr := s.peakAudit("merge", map[string]any{"proposal": id, "repo": repo, "slug": mergeInto,
			"query": p.Query, "pathway": p.Pathway, "sources": peakSourceURLs(p.Sources), "body": body}); aerr != nil {
			restore()
			writeErr(w, 503, "写入审计失败（提议保留待审）")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "action": "merged", "repo": repo, "slug": mergeInto})
		return
	}
	if err := s.writeKnowledgeEntry(repo, title, body, p.Query, p.Pathway); err != nil {
		restore()
		writeErr(w, 500, "知识条目写入失败: "+err.Error())
		return
	}
	slug := peakSlug(title)
	if aerr := s.peakAudit("commit", map[string]any{"proposal": id, "repo": repo, "slug": slug,
		"query": p.Query, "pathway": p.Pathway, "sources": peakSourceURLs(p.Sources), "body": body}); aerr != nil {
		restore()
		writeErr(w, 503, "写入审计失败（提议保留待审）")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "action": "committed", "repo": repo})
}

// writeKnowledgeEntry 原子写 knowledge 文件库（data/knowledge/{repo}/<slug>.md）
// + PG 索引表 knowledge_entries（若未建表则先建）。
func (s *Server) writeKnowledgeEntry(repo, title, body, query, pathway string) error {
	slug := peakSlug(title)
	dir := filepath.Join(s.dataDir, "knowledge", repo)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, slug+".md")
	content := fmt.Sprintf("---\nid: %s\nrepo: %s\ntitle: %s\nsources:\n  query: %s\n  pathway: %s\nstatus: approved\n---\n\n%s\n",
		slug, repo, title, query, pathway, body)
	// N-P1 / P1-21：不可预测临时名 + O_EXCL|O_NOFOLLOW 0600，消除可预测 .tmp
	// 软链抢注与 0644 世界可读；写失败即清理临时文件。
	f, err := os.CreateTemp(dir, ".entry-*.tmp") // 0600 + O_EXCL，随机名不可预测
	if err != nil {
		return err
	}
	tmpName := f.Name()
	if fi, serr := f.Stat(); serr != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		return fmt.Errorf("知识条目临时文件类型/权限异常")
	}
	if lfi, lerr := os.Lstat(tmpName); lerr != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return fmt.Errorf("知识条目临时文件符号链接/竞态拒绝")
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	// PG 索引（幂等建表 + upsert）。
	_, err = s.m.pg.Exec(`CREATE TABLE IF NOT EXISTS knowledge_entries (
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
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("合并目标不存在或不是常规文件: %s", clean)
	}
	section := fmt.Sprintf("\n\n## 合并增量 %s（Peak Search：%s）\n\n%s\n",
		timeNowRFC3339(), truncatePeak(title, 60), body)
	// O_NOFOLLOW + Lstat 常规文件前置校验，消除 Stat→OpenFile TOCTOU 软链追加。
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|openNoFollow, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(section); err != nil {
		return err
	}
	// 索引刷新按 (repo, slug) 精确匹配，失败记日志（不静默）。
	if _, uerr := s.m.pg.Exec(`UPDATE knowledge_entries SET updated_at=now() WHERE repo=$1 AND slug=$2`,
		repo, strings.TrimSuffix(clean, ".md")); uerr != nil {
		log.Printf("[peak-search] 合并索引刷新失败 repo=%s slug=%s: %v", repo, clean, uerr)
	}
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
