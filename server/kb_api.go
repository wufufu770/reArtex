package server

// I-03（0.15.213）skills/kb 实战打法库 —— server 侧：最小服务令牌面 + 草稿审批
// + planner 注入块 + 确定性记账钩子。
//
// 面（学 XIB 的 ADR-0003 最小面，卡面第 5 点）：
//   GET  /api/kb/search               —— 查重检索（X-KB-Token 或人工 JWT）
//   POST /api/kb/drafts               —— 草稿提交（X-KB-Token 或人工 JWT）
//   GET  /api/kb/drafts               —— 草稿列表（仅人工 JWT）
//   POST /api/kb/drafts/{id}/approve —— 审批通过（仅人工 JWT；quarantined 入库）
//   POST /api/kb/drafts/{id}/reject  —— 审批驳回（仅人工 JWT）
// 其余一律走人工 JWT（requireAuth 兜底）；worker/task 调用者 token 不是 JWT，
// 在 requireAuth 就被 401（卡面：worker token 一律拒绝）。
//
// 安全边界（卡面第 6 点）：KB 写入路径不经过 agent 工具 —— agent 侧没有任何
// 工具能把策略标成 active/retired；审批通过也只以 quarantined 态走 CreateStrategy
// （db.CreateStrategy 结构性只写 quarantined），晋级仍只能由 Curator 做。
//
// 注入（进程内，不走 HTTP，卡面第 2 点）：planner 态势按任务资产签名调
// SearchActiveStrategies 取 Top-3，以【历史打法】块注入（与 I-02 playbook 块
// 同位不同块）；每条带 strategy_id 引用；同一 strategy_id 在一次注入（含既有
// 策略摘要块）中只出现一次。块内只有摘要（无 steps —— 反模式 8，正文经
// strategy_get 按需加载）。

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// kbConsecutiveMissLimit 是连败退役阈值（卡面：连续失败 ≥5 次自动退役）。
const kbConsecutiveMissLimit = 5

// kbTokenPath 返回 KB 服务令牌文件路径（数据目录根，不在进程 env）。
func (s *Server) kbTokenPath() string {
	return filepath.Join(s.dataDir, "kb_token")
}

// loadKBToken 懒加载/生成 KB 服务令牌（0600 文件；进程 env 里永远没有它）。
// 数据目录为空（测试装配）= 令牌面关闭，kbTokenMatch 恒 false。
func (s *Server) loadKBToken() {
	s.kbTokenOnce.Do(func() {
		if s.dataDir == "" {
			return
		}
		p := s.kbTokenPath()
		if b, err := os.ReadFile(p); err == nil && len(b) >= 16 {
			s.kbToken = b
			return
		}
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			log.Printf("[kb] 生成 KB 服务令牌失败（令牌面不可用）: %v", err)
			return
		}
		tok := []byte(hex.EncodeToString(raw))
		if err := os.WriteFile(p, tok, 0o600); err != nil {
			log.Printf("[kb] KB 服务令牌落盘失败（令牌面不可用）: %v", err)
			return
		}
		s.kbToken = tok
	})
}

// kbTokenMatch 校验 X-KB-Token 头（constant-time 比较；空令牌 = 面关闭）。
func (s *Server) kbTokenMatch(r *http.Request) bool {
	s.loadKBToken()
	if len(s.kbToken) == 0 || r == nil {
		return false
	}
	got := r.Header.Get("X-KB-Token")
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), s.kbToken) == 1
}

// kbHumanOnly 要求人工 JWT 会话（审批/驳回/列表；服务令牌不可审批）。
// 能到 handler 的请求必然有 JWT 或 X-KB-Token 之一 —— 这里把后者挡掉。
func (s *Server) kbHumanOnly(w http.ResponseWriter, r *http.Request) bool {
	if verifyJWT(extractToken(r), s.jwtKey) {
		return true
	}
	writeErr(w, 403, "此操作仅限人工会话（JWT）；KB 服务令牌不可审批草稿")
	return false
}

// kbSearch GET /api/kb/search?q=... —— 查重检索（草稿提交前去重用）。
// 只查 active/quarantined 两态（retired/tombstone 是历史，不挡新打法）。
// 检索不计 retrieval_count：这是人工/CI 的查重面，不是 agent 使用面。
func (s *Server) kbSearch(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeErr(w, 400, "缺少检索词 q")
		return
	}
	rows, err := pg.Query(`
SELECT id, name, state, COALESCE(summary,'')
  FROM strategies
 WHERE state IN ('active','quarantined')
   AND (name ILIKE '%'||$1||'%' OR summary ILIKE '%'||$1||'%')
 ORDER BY id DESC LIMIT 10`, q)
	if err != nil {
		log.Printf("[kb] 查重检索失败: %v", err)
		writeErr(w, 500, errSourceUnavailable)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id int64
		var name, state, summary string
		if err := rows.Scan(&id, &name, &state, &summary); err != nil {
			writeSourceErr(w, "kb", err)
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "state": state, "summary": summary})
	}
	if err := rows.Err(); err != nil {
		log.Printf("[kb] 查重检索迭代失败: %v", err)
		writeErr(w, 500, errSourceUnavailable)
		return
	}
	writeJSON(w, 200, map[string]any{"query": q, "count": len(items), "strategies": items})
}

// kbCreateDraft POST /api/kb/drafts —— 草稿提交（免审批直插不存在）。
// payload: {category, template(>=20字), source, applies_to}；模板正文非空话。
func (s *Server) kbCreateDraft(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Kind    string         `json:"kind"`
		Payload map[string]any `json:"payload"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	if len(req.Payload) == 0 {
		writeErr(w, 400, "payload 不能为空")
		return
	}
	tmpl := kbPayloadString(req.Payload, "template")
	if len([]rune(strings.TrimSpace(tmpl))) < 20 {
		writeErr(w, 400, "打法模板正文至少 20 字（payload.template）")
		return
	}
	id, err := pg.CreateKBDraft(req.Kind, req.Payload)
	if err != nil {
		writeSourceErr(w, "kb", err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "id": id, "state": db.KBDraftDraft})
}

// kbDraftList GET /api/kb/drafts?state= —— 草稿列表（仅人工 JWT）。
func (s *Server) kbDraftList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if !s.kbHumanOnly(w, r) {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	drafts, err := pg.ListKBDrafts(strings.TrimSpace(r.URL.Query().Get("state")), limit)
	if err != nil {
		writeSourceErr(w, "kb", err)
		return
	}
	writeJSON(w, 200, map[string]any{"count": len(drafts), "drafts": drafts})
}

// kbDraftApprove POST /api/kb/drafts/{id}/approve —— 人工审批通过。
func (s *Server) kbDraftApprove(w http.ResponseWriter, r *http.Request) {
	s.kbDraftDecide(w, r, db.KBDraftApproved)
}

// kbDraftReject POST /api/kb/drafts/{id}/reject —— 人工审批驳回。
func (s *Server) kbDraftReject(w http.ResponseWriter, r *http.Request) {
	s.kbDraftDecide(w, r, db.KBDraftRejected)
}

// kbDraftDecide 是 approve/reject 的共同实现（人工 JWT 才能到这一步）。
// 审批硬门槛（卡面第 5 点）：通用性声明（applies_to 非空）—— 打法必须写清
// 适用条件，否则不予通过。先原子 CAS 抢占 draft -> approved|rejected（冲突 409），
// 胜者再以 quarantined 态写 strategies（CreateStrategy，晋级仍归 Curator）；
// 入库失败则补偿把草稿退回 draft，可改后重审。
func (s *Server) kbDraftDecide(w http.ResponseWriter, r *http.Request, state string) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if !s.kbHumanOnly(w, r) {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "草稿 id 无效")
		return
	}
	var req struct {
		Actor string `json:"actor"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	// 兼容既有请求契约仍要求 actor 字段，但绝不采信为权威归因（客户端可任意伪造）：
	// reviewed_by 一律取已验签 JWT 的 sub。
	if strings.TrimSpace(req.Actor) == "" {
		writeErr(w, 400, "审批必须写明操作人（actor）")
		return
	}
	actor := runProfileOperator(r, s.jwtKey)
	draft, err := pg.GetKBDraft(id)
	if err != nil {
		writeSourceErr(w, "kb", err)
		return
	}
	if draft == nil {
		writeErr(w, 404, "草稿不存在")
		return
	}
	if draft.State != db.KBDraftDraft {
		writeErr(w, 409, fmt.Sprintf("草稿已审结（%s），不可重复审批", draft.State))
		return
	}
	// 纯校验/构造先行：无副作用，硬门槛不过则草稿保持 draft（与既有 400 语义一致）。
	var st *db.Strategy
	if state == db.KBDraftApproved {
		applies := kbPayloadAppliesTo(draft.Payload)
		if len(applies) == 0 {
			writeErr(w, 400, "审批硬门槛：草稿未写通用性声明（payload.applies_to），不予通过")
			return
		}
		name := strings.TrimSpace(kbPayloadString(draft.Payload, "name"))
		if name == "" {
			name = strings.TrimSpace(kbPayloadString(draft.Payload, "category"))
		}
		if name == "" {
			writeErr(w, 400, "草稿缺少打法名称/类别（payload.name 或 payload.category）")
			return
		}
		// activation={}：草稿的适用条件落在 applies_to 列（自由文本声明），
		// 结构路径按「不声明即不约束」把它当全量候选池，取舍交给打分排序；
		// 与 knowledgeActivationJSON 全空组时的退化形状一致。
		st = &db.Strategy{
			Name:       name,
			Summary:    strings.TrimSpace(kbPayloadString(draft.Payload, "template")),
			Activation: json.RawMessage("{}"),
			Steps:      knowledgeMustJSON([]string{strings.TrimSpace(kbPayloadString(draft.Payload, "template"))}),
			AppliesTo:  knowledgeMustJSON(applies),
			State:      db.StrategyQuarantined,
		}
	}

	// P1-3：与 SetKBDraftState 同谓词的原子 CAS 前置（draft → approved|rejected），
	// 直接走 pg.Exec 是为了把「影响行数 0」精确映射为 409（并发/重复裁决），
	// 不靠错误文案匹配、也不把 CAS 冲突误报成 500（SetKBDraftState 无哨兵错误）。
	// reviewed_at 由下面的 CAS 原子写入，即本次认领时刻（P2-12 孤儿宽限窗口基准）。
	tag, err := pg.Exec(`
UPDATE kb_drafts
   SET state=$2, reviewed_by=$3, reviewed_at=now()
 WHERE id=$1 AND state=$4`, id, state, actor, db.KBDraftDraft)
	if err != nil {
		writeSourceErr(w, "kb", err)
		return
	}
	affected, err := tag.RowsAffected()
	if err != nil {
		writeSourceErr(w, "kb", err)
		return
	}
	if affected == 0 {
		writeErr(w, 409, "草稿已被并发审结或不存在，不可重复审批")
		return
	}

	strategyID := int64(0)
	if st != nil {
		sid, err := pg.CreateStrategy(st)
		if err != nil {
			// 补偿：把本次 CAS 认领的草稿退回 draft（清审批人/时间），
			// 保留「CreateStrategy 把关失败 → 草稿留 draft 可改后重审」语义。
			if _, rerr := pg.Exec(`
UPDATE kb_drafts
   SET state=$2, reviewed_by='', reviewed_at=NULL
 WHERE id=$1 AND state=$3 AND reviewed_by=$4`,
				id, db.KBDraftDraft, state, actor); rerr != nil {
				log.Printf("[kb] 草稿 %d 策略入库失败 err=%v 回退失败: %v", id, err, rerr)
				writeErr(w, 500, "策略入库被把关拒绝且草稿回退失败（需人工核对）")
				return
			}
			// CreateStrategy 的把关（真实目标地址拒写 / 只写 quarantined）失败
			// 只回固定文案，明细记服务端日志；草稿已退回 draft 可改后重审。
			log.Printf("[kb] 草稿 %d 策略入库被把关拒绝（已退回 draft）: %v", id, err)
			writeErr(w, 400, "策略入库被把关拒绝（草稿已退回 draft）")
			return
		}
		strategyID = sid
	}
	resp := map[string]any{"ok": true, "id": id, "state": state}
	if strategyID > 0 {
		resp["strategy_id"] = strategyID
		resp["strategy_state"] = db.StrategyQuarantined
	}
	writeJSON(w, 200, resp)
}

// kbPayloadString 从草稿 payload 里取字符串字段（payload 是自由 JSON）。
func kbPayloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	switch v := payload[key].(type) {
	case string:
		return v
	default:
		return ""
	}
}

// kbPayloadAppliesTo 取通用性声明（兼容 []string / []any / 单字符串三种形状）。
func kbPayloadAppliesTo(payload map[string]any) []string {
	if payload == nil {
		return nil
	}
	out := []string{}
	switch v := payload["applies_to"].(type) {
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case []string:
		for _, e := range v {
			if strings.TrimSpace(e) != "" {
				out = append(out, strings.TrimSpace(e))
			}
		}
	case string:
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---------- planner 注入块（进程内，不走 HTTP） ----------

// kbContextBlock 是 planner 的【历史打法】注入实现（Engine 持有；taskID 为数字
// 任务号，与 strategyProvider/playbookContext 同一口径）。空串 = 不注入。
// 去重：同一 strategy_id 在一次注入中只出现一次 —— 既有策略摘要块（任务快照）
// 里出现过的 id 在本块跳过，同 id 不重复进上下文。
func (e *Engine) kbContextBlock(taskID int64) string {
	if e == nil || e.m == nil || e.m.pg == nil || taskID <= 0 {
		return ""
	}
	pg := e.m.pg
	sig, err := pg.Assets().TaskAssetSignature(taskID)
	if err != nil {
		return ""
	}
	matches, err := pg.SearchActiveStrategies(taskID, sig, 3, db.StrategyMinRelevance)
	if err != nil {
		log.Printf("[kb] 任务 %d 打法检索失败（跳过注入）: %v", taskID, err)
		return ""
	}
	if len(matches) == 0 {
		return ""
	}
	seen := map[int64]bool{}
	if entries, err := pg.EnsureTaskStrategySnapshot(taskID); err == nil {
		for _, entry := range entries {
			seen[entry.StrategyID] = true
		}
	}
	var b strings.Builder
	n := 0
	for _, m := range matches {
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		n++
		fmt.Fprintf(&b, "%d. [strategy_id=%d] %s：%s（适用 %s，utility %.2f）\n",
			n, m.ID, m.Name, m.Summary, kbAppliesToText(m.AppliesTo), m.Utility)
		if n >= 3 {
			break
		}
	}
	if n == 0 {
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

// kbAppliesToText 把 applies_to JSONB 渲染成注入行的适用片段（失败返回空）。
func kbAppliesToText(raw json.RawMessage) string {
	var arr []string
	if len(raw) == 0 || json.Unmarshal(raw, &arr) != nil || len(arr) == 0 {
		return "未声明"
	}
	return strings.Join(arr, "/")
}

// recordKBOutcome 是意图终态的 KB 记账钩子（确定性，不调模型；与
// recordWorkerKnowledge / recordIntentBreaker 同位同纪律 —— fail-closed，
// 一切失败只记日志，不改写终态、不阻塞结算）。
//
// 兑现口径（裁决）：意图挂了策略引用（exploration_nodes.strategy_id，propose_intent
// W12 落列）且沿 yields 边产出过 finding = 兑现（hit 在 finding 确认时按引用记，
// 这里不重复记）；终态未产出 finding = 未兑现，记 miss。连败达阈值由确定性代码
// 退役（复用 AutoRetireStrategy，retired_reason 带 kb: 前缀；退役 ≠ 删除；
// pinned = 唯一证人保护，连败也不动 —— 与 curator 同一护栏）。
func (e *Engine) recordKBOutcome(t *Task, intent *db.Node, state string) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil || t.Store == nil || intent == nil {
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[kb] task %s 意图 #%d 记账 panic（忽略）: %v", t.ID, intent.ID, rec)
		}
	}()
	pg := e.m.pg
	taskNum, ok := e.taskNumericID(t)
	if !ok {
		return
	}
	var strategyID int64
	if err := pg.QueryRow(`SELECT COALESCE(strategy_id,0) FROM exploration_nodes WHERE id=$1`,
		intent.ID).Scan(&strategyID); err != nil || strategyID <= 0 {
		return // 没挂策略引用的意图不在 KB 记账面内
	}
	if kbIntentHasFinding(pg, intent.ID) {
		return // 兑现：hit 在 finding 确认时记账
	}
	n, err := pg.RecordKBMiss(strategyID, taskNum, intent.ID)
	if err != nil {
		log.Printf("[kb] task %s 意图 #%d miss 记账失败（忽略）: %v", t.ID, intent.ID, err)
		return
	}
	if n < kbConsecutiveMissLimit {
		return
	}
	changed, err := pg.AutoRetireStrategy(strategyID, "kb: 5 consecutive misses")
	if err != nil {
		log.Printf("[kb] 策略 %d 连败退役失败: %v", strategyID, err)
		return
	}
	if changed {
		log.Printf("[kb] 策略 %d 连续 %d 次 miss，自动退役（kb: 5 consecutive misses）", strategyID, n)
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "meter", Summary: "kb:retired",
			Detail: fmt.Sprintf("打法 strategy_id=%d 连续 %d 次意图未兑现，已自动退役（retired_reason=kb: 5 consecutive misses）。退役 ≠ 删除，证据链保留；复活请到策略库页人工操作，复活后失败计数清零重计。", strategyID, n)})
	}
}

// kbIntentHasFinding 判定意图是否沿 yields 边产出过 finding（任何状态 = 兑现）。
func kbIntentHasFinding(pg *db.DB, intentID int64) bool {
	var one int
	err := pg.QueryRow(`
SELECT 1 FROM exploration_edges ee
JOIN findings f ON f.node_id = ee.dst_id
WHERE ee.src_id=$1 AND ee.rel='yields' LIMIT 1`, intentID).Scan(&one)
	return err == nil
}

// kbHitForFinding 是 finding 确认路径的 hit 记账（按引用记成功）：沿 yields 边
// 找到产出意图，读意图挂的 strategy_id，非空则 hit_count+1 / usage_count+1 /
// run_utility+1 + kb_ledger 一行 hit。挂在 validator reproduced → confirmed 的
// 确定性节点上（与 playbook 沉淀同位）。best-effort：失败只记日志。
func kbHitForFinding(pg *db.DB, taskID, findingID int64) {
	if pg == nil || findingID <= 0 {
		return
	}
	var intentID, strategyID int64
	err := pg.QueryRow(`
SELECT ee.src_id, COALESCE(n2.strategy_id,0)
FROM findings f
JOIN exploration_nodes n  ON n.id = f.node_id
JOIN exploration_edges ee ON ee.exploration_id = n.exploration_id
                         AND ee.dst_id = f.node_id AND ee.rel = 'yields'
JOIN exploration_nodes n2 ON n2.id = ee.src_id
                         AND n2.exploration_id = n.exploration_id
WHERE f.id = $1
ORDER BY ee.src_id LIMIT 1`, findingID).Scan(&intentID, &strategyID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[kb] finding %d 的 hit 引用回溯失败（忽略）: %v", findingID, err)
		}
		return
	}
	if strategyID <= 0 {
		return
	}
	if err := pg.RecordKBHit(strategyID, taskID, intentID, findingID); err != nil {
		log.Printf("[kb] finding %d hit 记账失败（策略 %d，忽略）: %v", findingID, strategyID, err)
	}
}

// kbWired 防重复装配（与 strategyWired 同款守卫）。
var kbWired sync.Map

// wireKBContext 给 planner 装上【历史打法】注入回调（宿主侧，只装一次）。
func (e *Engine) wireKBContext(pl *agent.Planner) {
	if e == nil || pl == nil {
		return
	}
	if _, loaded := kbWired.LoadOrStore(pl, struct{}{}); loaded {
		return
	}
	pl.SetKBContextProvider(e.kbContextBlock)
}
