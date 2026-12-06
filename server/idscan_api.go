package server

// K-05（0.15.231）idscan 离线身份扫描器的 HTTP 面与扫描编排。
//
// 扫描编排（POST /api/idscan/scan）：读指纹与可匹配资产（PG）→ 纯函数匹配
// （agent.MatchIDScanSignatures）→ 读流量录制库的 host 集合算覆盖率 → 候选落库。
// 全程只经既有 DB 句柄读本地数据，**不发起任何网络请求**——本文件没有任何
// HTTP 客户端/拨号调用（测试里有静态检查 + 断网不变性用例兜底）。
//
// 复核（POST /api/idscan/candidates/{id}/review）只迁移候选状态，**不产生
// finding**——转 finding 仍走 agent 的 report_finding 审批（agent/approval_policy.go），
// 本文件没有任何写 findings 的路径。
//
// 所有路由都在 requireAuth 之内（operator 配置面）；指纹增改删、扫描、复核落审计链。
//
// 「未被任务覆盖」按卡面第 3 步以流量录制覆盖率为准；候选读面**不带出**资产的
// 任务引用关系——Asset.TaskIDs 明确不序列化（越过任务边界），本面不破例。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// idscanScanMu 串行化扫描：两轮扫描交错提交时，旧一轮的「未命中清理」会把新一轮
// 刚落库的 pending 候选删掉（要到下一次扫描才补回）。同一时刻只允许一轮。
var idscanScanMu sync.Mutex

// idscanRoutes 注册 /api/idscan/* 六条路由。
func (s *Server) idscanRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/idscan/signatures", s.idscanSignaturesHandler)
	mux.HandleFunc("POST /api/idscan/signatures", s.idscanSignatureSaveHandler)
	mux.HandleFunc("DELETE /api/idscan/signatures/{id}", s.idscanSignatureDeleteHandler)
	mux.HandleFunc("POST /api/idscan/scan", s.idscanScanHandler)
	mux.HandleFunc("GET /api/idscan/candidates", s.idscanCandidatesHandler)
	mux.HandleFunc("POST /api/idscan/candidates/{id}/review", s.idscanReviewHandler)
}

// IDScanSummary 是一轮扫描的汇总。
type IDScanSummary struct {
	AssetsScanned int    `json:"assets_scanned"` // 参与匹配的资产数
	Signatures    int    `json:"signatures"`     // 参与匹配的指纹数
	Candidates    int    `json:"candidates"`     // 命中并落库的候选数（资产×产品）
	WithTraffic   int    `json:"with_traffic"`   // 其中有流量录制覆盖
	NoTraffic     int    `json:"no_traffic"`     // 其中无流量录制覆盖
	TrafficStore  bool   `json:"traffic_store"`  // 流量录制库是否启用
	CoveredHosts  int    `json:"covered_hosts"`  // 录制库里不同 host 数
	Hint          string `json:"hint,omitempty"`
}

// idscanCoveredHosts 读流量录制侧有记录的 host 集合（归一化）。录制库未启用
// （Manager 没装配录制代理）或读失败 = 空集 + false：没有录制就没有覆盖，但汇总
// 必须如实报 traffic_store=false——否则「全部无覆盖」会被误读成资产都没被录到。
func (s *Server) idscanCoveredHosts() (map[string]bool, int, bool) {
	if s.m == nil || s.m.Traffic() == nil {
		return map[string]bool{}, 0, false
	}
	hosts, err := s.m.Traffic().Hosts()
	if err != nil {
		log.Printf("[idscan] 读流量录制 host 失败，按无覆盖处理: %v", err)
		return map[string]bool{}, 0, false
	}
	names := make([]string, 0, len(hosts))
	for _, h := range hosts {
		names = append(names, h.Host)
	}
	covered := agent.IDScanCoveredHosts(names)
	return covered, len(covered), true
}

// runIDScan 跑一轮离线扫描。失败发生在落库之前时不改任何候选。
func (s *Server) runIDScan() (*IDScanSummary, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, errors.New("管理后台数据源(PostgreSQL)未连接")
	}
	pg := s.m.pg
	sigRows, err := pg.ListIDScanSignatures()
	if err != nil {
		return nil, fmt.Errorf("读指纹: %w", err)
	}
	assets, err := pg.ListIDScanAssets()
	if err != nil {
		return nil, fmt.Errorf("读资产: %w", err)
	}
	// 匹配函数吃值切片（卡面签名）；库层回的是行指针，这里摊平一次。
	sigs := make([]db.IDScanSignature, 0, len(sigRows))
	for _, sg := range sigRows {
		sigs = append(sigs, *sg)
	}
	covered, coveredN, storeOK := s.idscanCoveredHosts()
	sum := &IDScanSummary{
		AssetsScanned: len(assets), Signatures: len(sigs),
		TrafficStore: storeOK, CoveredHosts: coveredN,
	}
	cands := make([]*db.IDScanCandidate, 0)
	for _, a := range assets {
		// 域名优先、其次 IP、再次 URL 主机名（端口不计）。
		host := agent.IDScanHostOf(*a)
		for _, c := range agent.MatchIDScanSignatures(*a, sigs) {
			c.HasTraffic = covered[host]
			if c.HasTraffic {
				sum.WithTraffic++
			} else {
				sum.NoTraffic++
			}
			cands = append(cands, &c)
		}
	}
	n, err := pg.ApplyIDScanCandidates(cands)
	if err != nil {
		return nil, fmt.Errorf("候选落库: %w", err)
	}
	sum.Candidates = n
	switch {
	case len(sigs) == 0:
		sum.Hint = "指纹库为空：没有可匹配的指纹，本轮已清掉全部未复核候选。"
	case !storeOK:
		sum.Hint = "流量录制库未启用（录制代理未配置）：所有候选按「无流量覆盖」计。"
	}
	return sum, nil
}

// idscanSignaturesHandler 处理 GET /api/idscan/signatures：全部指纹。
func (s *Server) idscanSignaturesHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	sigs, err := pg.ListIDScanSignatures()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"signatures": sigs})
}

// idscanSignatureSaveHandler 处理 POST /api/idscan/signatures：新增（无 id）或
// 改既有条目（带 id）。校验不过（含来源为空）回 400，不落库。
func (s *Server) idscanSignatureSaveHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		ID         int64  `json:"id"`
		Product    string `json:"product"`
		Field      string `json:"field"`
		Pattern    string `json:"pattern"`
		Confidence string `json:"confidence"`
		Source     string `json:"source"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	sig := db.IDScanSignature{ID: body.ID, Product: body.Product, Field: body.Field, Pattern: body.Pattern,
		Confidence: body.Confidence, Source: body.Source}
	id, err := pg.SaveIDScanSignature(&sig)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	action := "signature_saved"
	if body.ID > 0 {
		action = "signature_updated"
	}
	s.auditIDScan(action, map[string]any{
		"id": id, "product": sig.Product, "field": sig.Field, "pattern": sig.Pattern,
		"confidence": sig.Confidence, "source": sig.Source,
	})
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// idscanSignatureDeleteHandler 处理 DELETE /api/idscan/signatures/{id}。
func (s *Server) idscanSignatureDeleteHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "无效的指纹 id")
		return
	}
	// 删之前读出来给审计留痕（删掉的是什么）。
	removed := map[string]any{"id": id}
	if sigs, err := pg.ListIDScanSignatures(); err == nil {
		for _, sg := range sigs {
			if sg.ID == id {
				removed["product"], removed["field"], removed["pattern"] = sg.Product, sg.Field, sg.Pattern
				break
			}
		}
	}
	if err := pg.DeleteIDScanSignature(id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditIDScan("signature_deleted", removed)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// idscanScanHandler 处理 POST /api/idscan/scan：同步跑一轮离线扫描。
func (s *Server) idscanScanHandler(w http.ResponseWriter, r *http.Request) {
	if !idscanScanMu.TryLock() {
		writeErr(w, http.StatusConflict, "扫描进行中，请稍后刷新候选列表")
		return
	}
	defer idscanScanMu.Unlock()
	sum, err := s.runIDScan()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditIDScan("scan_run", map[string]any{
		"assets_scanned": sum.AssetsScanned, "signatures": sum.Signatures, "candidates": sum.Candidates,
		"with_traffic": sum.WithTraffic, "no_traffic": sum.NoTraffic, "traffic_store": sum.TrafficStore,
	})
	writeJSON(w, http.StatusOK, sum)
}

// idscanCandidatesHandler 处理 GET /api/idscan/candidates：候选列表（无流量
// 覆盖的在前、置信度高的在前）+ 分面计数。status 为空 = 全部；no_traffic=1 =
// 只看无流量覆盖。
func (s *Server) idscanCandidatesHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	status := strings.ToLower(strings.TrimSpace(q.Get("status")))
	switch status {
	case "", db.IDScanStatusPending, db.IDScanStatusConfirmed, db.IDScanStatusFalsePositive:
	default:
		writeErr(w, http.StatusBadRequest, "status 只能是 pending|confirmed|false_positive")
		return
	}
	limit := atoiDefault(q.Get("limit"), 500)
	onlyNoTraffic := q.Get("no_traffic") == "1" || strings.EqualFold(q.Get("no_traffic"), "true")
	cands, err := pg.ListIDScanCandidates(status, limit, onlyNoTraffic)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	counts, err := pg.CountIDScanCandidates()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": cands, "counts": counts})
}

// idscanReviewHandler 处理 POST /api/idscan/candidates/{id}/review：人工复核
// （confirmed / false_positive）。只迁移候选状态，不产生 finding；已复核或不
// 存在回 409。
func (s *Server) idscanReviewHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "无效的候选 id")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	status := strings.ToLower(strings.TrimSpace(body.Status))
	if status != db.IDScanStatusConfirmed && status != db.IDScanStatusFalsePositive {
		writeErr(w, http.StatusBadRequest, "复核状态只能是 confirmed|false_positive")
		return
	}
	// 复核前读出候选给审计留痕；不存在直接 409（不动库）。
	cand, err := pg.GetIDScanCandidate(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cand == nil || cand.Status != db.IDScanStatusPending {
		writeErr(w, http.StatusConflict, db.ErrIDScanAlreadyReviewed.Error())
		return
	}
	if err := pg.ReviewIDScanCandidate(id, status); err != nil {
		if errors.Is(err, db.ErrIDScanAlreadyReviewed) { // 并发下被别人先复核了
			writeErr(w, http.StatusConflict, db.ErrIDScanAlreadyReviewed.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditIDScan("candidate_reviewed", map[string]any{
		"id": id, "asset_id": cand.AssetID, "product": cand.Product,
		"confidence": cand.Confidence, "matched_on": cand.MatchedOn, "status": status,
	})
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": status})
}

// auditIDScan 落 idscan 配置面的审计链（指纹增改删/扫描/复核）。
func (s *Server) auditIDScan(action string, payload map[string]any) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "operator", ToolName: "idscan", Action: action,
		Reason: "idscan 离线身份扫描（operator 配置面）", Source: "idscan",
		Payload: mustJSONValue(payload),
	}); err != nil {
		log.Printf("[idscan] 审计落链失败 action=%s: %v", action, err)
	}
}
