package server

// 替换后审查报告 §2 P1-2 + V1 复核结论：治理面权威 actor 统一从已验签 JWT sub 派生。
// 客户端自报 actor/operator 绝不可落任何权威归因字段（audit_events.Actor、
// reviewed_by、decided_by、created_by、WrittenBy、ReleasePin(actor)、规则备注 by）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sodpolicy"
	"github.com/golang-jwt/jwt/v5"
)

const p12ForgedActor = "forged:root-admin"

// p12Env 起带真实路由表的服务并返回 JWT（signJWT 恒签发 sub=ARTEX）。
func p12Env(t *testing.T) (*Server, *db.DB, http.Handler, string) {
	t.Helper()
	strategyAPIResetSoDSlot(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable — skipping actor attribution test")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return s, m.pg, s.Handler(), tok
}

// p12Do 发一条带 JWT 的请求，返回状态码与 JSON 响应体。
func p12Do(t *testing.T, h http.Handler, tok, method, path string, body any) (int, string) {
	t.Helper()
	var r *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

// p12AuditActor 读最近一条匹配条件的审计事件 (actor, payload)。
func p12AuditActor(t *testing.T, pg *db.DB, where, arg string) (string, string) {
	t.Helper()
	var actor, payload string
	q := `SELECT actor, COALESCE(payload::text,'') FROM audit_events WHERE ` + where + ` ORDER BY seq DESC LIMIT 1`
	if err := pg.QueryRow(q, arg).Scan(&actor, &payload); err != nil {
		t.Fatalf("读审计事件 (%s=%s): %v", where, arg, err)
	}
	return actor, payload
}

func TestP12MemoryCurationForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	sfx := time.Now().UnixNano()
	scope := db.MemoryScope{Type: db.MemoryScopeTaskHall, ID: sfx % 100000000}
	for name, fn := range map[string]func() error{
		"memory":           pg.EnsureMemorySchema,
		"experience-width": pg.EnsureExperienceWeightSchema,
	} {
		if err := fn(); err != nil {
			t.Fatalf("schema %s: %v", name, err)
		}
	}

	// 晋级：三门评估先行，补 wins 让条目过门。
	entry, err := pg.AppendMemoryEntryChecked(scope, db.MemoryEntryInput{
		TopicKey:    fmt.Sprintf("p12-promote-%d", sfx),
		Title:       "P12 结构完整的一条记忆",
		SummaryLine: "摘要非空且与其他证伪结论无词集重叠",
		WrittenBy:   "agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	key := db.ExperiencePatternKeyForMemory(entry.ID)
	for i := 0; i < 2; i++ {
		if _, _, err := pg.RecordExperienceOutcome(key,
			"used_experience:"+key+" p12 验证路径被引用", "结论：p12 验证路径成立"); err != nil {
			t.Fatal(err)
		}
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/memory/entries/%d/promote", entry.ID),
		map[string]any{"actor": p12ForgedActor, "reason": "p12 promote"})
	if code != 200 {
		t.Fatalf("promote: %d %s", code, body)
	}
	var writtenBy string
	if err := pg.QueryRow(`SELECT written_by FROM memory_index WHERE topic_key=$1 AND state='active'`,
		fmt.Sprintf("p12-promote-%d", sfx)).Scan(&writtenBy); err != nil {
		t.Fatal(err)
	}
	if writtenBy != "host:ARTEX" {
		t.Fatalf("晋级条目的权威 WrittenBy = %q，期望 host:ARTEX", writtenBy)
	}
	actor, payload := p12AuditActor(t, pg, `tool_name='memory_curation' AND action='memory_entry_promoted' AND payload LIKE $1`,
		fmt.Sprintf(`%%"entry_id":%d%%`, entry.ID))
	if actor != "ARTEX" || !strings.Contains(payload, `"reported_actor":"`+p12ForgedActor+`"`) {
		t.Fatalf("晋级审计归因失配: actor=%q payload=%s", actor, payload)
	}

	// 退役：权威审计 Actor + memory_write_log.actor 均不得采信自报值。
	retire, err := pg.AppendMemoryEntryChecked(scope, db.MemoryEntryInput{
		TopicKey:    fmt.Sprintf("p12-retire-%d", sfx),
		Title:       "P12 待退役记忆",
		SummaryLine: "用于验证退役归因的摘要文本",
		WrittenBy:   "agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body = p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/memory/entries/%d/retire", retire.ID),
		map[string]any{"actor": p12ForgedActor, "reason": "p12 retire"})
	if code != 200 {
		t.Fatalf("retire: %d %s", code, body)
	}
	actor, payload = p12AuditActor(t, pg, `tool_name='memory_curation' AND action='memory_entry_retired' AND payload LIKE $1`,
		fmt.Sprintf(`%%"entry_id":%d%%`, retire.ID))
	if actor != "ARTEX" || !strings.Contains(payload, `"reported_actor":"`+p12ForgedActor+`"`) {
		t.Fatalf("退役审计归因失配: actor=%q payload=%s", actor, payload)
	}
	var logActor string
	if err := pg.QueryRow(`SELECT actor FROM memory_write_log WHERE op='retire' AND entry_id=$1 ORDER BY id DESC LIMIT 1`,
		strconv.FormatInt(retire.ID, 10)).Scan(&logActor); err != nil {
		t.Fatal(err)
	}
	if logActor != "ARTEX" {
		t.Fatalf("退役写入账 actor = %q，期望 ARTEX", logActor)
	}
}

func TestP12KBDraftReviewedByForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	sfx := time.Now().UnixNano()
	payload := map[string]any{
		"name":       fmt.Sprintf("p12-kb-%d", sfx),
		"template":   "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批门槛测试。",
		"applies_to": []string{"svc:http"},
	}
	approveID, err := pg.CreateKBDraft("strategy", payload)
	if err != nil {
		t.Fatal(err)
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/kb/drafts/%d/approve", approveID),
		map[string]any{"actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	var reviewedBy string
	if err := pg.QueryRow(`SELECT reviewed_by FROM kb_drafts WHERE id=$1`, approveID).Scan(&reviewedBy); err != nil {
		t.Fatal(err)
	}
	if reviewedBy != "ARTEX" {
		t.Fatalf("审批 reviewed_by = %q，期望 ARTEX", reviewedBy)
	}

	rejectID, err := pg.CreateKBDraft("strategy", payload)
	if err != nil {
		t.Fatal(err)
	}
	code, body = p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/kb/drafts/%d/reject", rejectID),
		map[string]any{"actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("reject: %d %s", code, body)
	}
	if err := pg.QueryRow(`SELECT reviewed_by FROM kb_drafts WHERE id=$1`, rejectID).Scan(&reviewedBy); err != nil {
		t.Fatal(err)
	}
	if reviewedBy != "ARTEX" {
		t.Fatalf("驳回 reviewed_by = %q，期望 ARTEX", reviewedBy)
	}
}

func TestP12StrategyGovernanceForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	sfx := time.Now().UnixNano()

	// 提议裁决：decided_by + audit_events.Actor。
	pid, err := pg.CreateStrategyProposal(&db.StrategyProposal{
		Route:     db.StrategyRouteCreateNew,
		Payload:   json.RawMessage(`{"summary":"p12 裁决归因验证"}`),
		Reason:    "p12",
		CreatedBy: "planner",
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/strategy-proposals/%d/decide", pid),
		map[string]any{"status": "approved", "reason": "p12 decide", "actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("decide: %d %s", code, body)
	}
	var decidedBy string
	if err := pg.QueryRow(`SELECT decided_by FROM strategy_proposals WHERE id=$1`, pid).Scan(&decidedBy); err != nil {
		t.Fatal(err)
	}
	if decidedBy != "ARTEX" {
		t.Fatalf("提议 decided_by = %q，期望 ARTEX", decidedBy)
	}
	if actor, _ := p12AuditActor(t, pg, `action='decide:approved' AND payload LIKE $1`, fmt.Sprintf(`%%"proposal_id":%d%%`, pid)); actor != "ARTEX" {
		t.Fatalf("提议裁决审计 actor = %q，期望 ARTEX", actor)
	}

	// pin 置位 / 解除（ReleasePin）。
	id, err := pg.CreateStrategy(&db.Strategy{
		Name:    fmt.Sprintf("p12 策略-%d", sfx),
		Summary: "对 $TARGET 的参数校验路径做一次枚举探测",
		Steps:   json.RawMessage(`["curl -X POST https://$TARGET/$PATH"]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body = p12Do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/strategies/%d/pin", id),
		map[string]any{"pinned": true, "reason": "p12 pin", "actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("pin set: %d %s", code, body)
	}
	if actor, _ := p12AuditActor(t, pg, `action='pin' AND payload LIKE $1`, fmt.Sprintf(`%%"strategy_id":%d%%`, id)); actor != "ARTEX" {
		t.Fatalf("pin 置位审计 actor = %q，期望 ARTEX", actor)
	}
	code, body = p12Do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/strategies/%d/pin", id),
		map[string]any{"pinned": false, "reason": "p12 unpin", "actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("pin release: %d %s", code, body)
	}
	if actor, _ := p12AuditActor(t, pg, `action='strategy_pin_released' AND payload LIKE $1`, fmt.Sprintf(`%%"strategy_id":%d%%`, id)); actor != "ARTEX" {
		t.Fatalf("ReleasePin 审计 actor = %q，期望 ARTEX", actor)
	}

	// 退役 + 复活。
	code, body = p12Do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/strategies/%d/retire", id),
		map[string]any{"reason": "p12 retire", "actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("retire: %d %s", code, body)
	}
	if actor, _ := p12AuditActor(t, pg, `tool_name='strategy_retire' AND action='retire' AND payload LIKE $1`, fmt.Sprintf(`%%"strategy_id":%d%%`, id)); actor != "ARTEX" {
		t.Fatalf("退役审计 actor = %q，期望 ARTEX", actor)
	}
	code, body = p12Do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/strategies/%d/revive", id),
		map[string]any{"actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("revive: %d %s", code, body)
	}
	if actor, _ := p12AuditActor(t, pg, `action='revive' AND tool_name='strategy_revive' AND payload LIKE $1`, fmt.Sprintf(`%%"strategy_id":%d%%`, id)); actor != "ARTEX" {
		t.Fatalf("复活审计 actor = %q，期望 ARTEX", actor)
	}
}

func TestP12SoDReviewForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	task, err := pg.CreateTask("p12 sod review", "复核归因", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	taskID := task.ID
	decID, err := pg.RecordSoDDecision(&db.SoDDecision{
		TaskID:        &taskID,
		SourceAgent:   "work#1",
		ToolName:      "list_assets",
		Verdict:       sodpolicy.VerdictNeedsReview,
		ReasonCode:    "needs_review",
		PayloadDigest: fmt.Sprintf("p12-digest-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/sod/decisions/%d/review", decID),
		map[string]any{"scope": "once", "reason": "p12 review", "operator": p12ForgedActor})
	if code != 200 {
		t.Fatalf("review: %d %s", code, body)
	}
	var createdBy string
	if err := pg.QueryRow(`SELECT created_by FROM sod_manual_overrides WHERE decision_id=$1 ORDER BY id DESC LIMIT 1`, decID).Scan(&createdBy); err != nil {
		t.Fatal(err)
	}
	if createdBy != "ARTEX" {
		t.Fatalf("人工改判 created_by = %q，期望 ARTEX", createdBy)
	}
}

func TestP12SoDCategoryCreateForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	name := fmt.Sprintf("p12-cat-%d", time.Now().UnixNano())
	code, body := p12Do(t, h, tok, http.MethodPost, "/api/sod/categories",
		map[string]any{"name": name, "kind": "custom", "pattern": `^list_assets p12-cat$`,
			"action": "ask", "created_by": p12ForgedActor})
	if code != 200 {
		t.Fatalf("create category: %d %s", code, body)
	}
	var createdBy string
	if err := pg.QueryRow(`SELECT created_by FROM sod_categories WHERE name=$1`, name).Scan(&createdBy); err != nil {
		t.Fatal(err)
	}
	if createdBy != "ARTEX" {
		t.Fatalf("种类 created_by = %q，期望 ARTEX", createdBy)
	}
}

func TestP12SoDCategorySuggestionForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	name := fmt.Sprintf("p12-sug-%d", time.Now().UnixNano())
	if err := pg.CreateSodCategorySuggestion(name, "custom", `^grep p12-[a-z]+ /app/data$`, "ask", "p12 建议", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := pg.ListSodCategorySuggestions("pending", 200)
	if err != nil {
		t.Fatal(err)
	}
	var sugID int64
	for _, row := range rows {
		if row.Name == name {
			sugID = row.ID
			break
		}
	}
	if sugID == 0 {
		t.Fatal("找不到刚创建的建议")
	}
	// adopted 分支受 db/sod_categories.go:322 既有占位符跳号 bug（$1/$3 缺 $2）
	// 阻断，这里用 dismissed 分支钉住 decided_by 权威归因。
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/sod/category-suggestions/%d/decide", sugID),
		map[string]any{"decision": "dismissed", "operator": p12ForgedActor})
	if code != 200 {
		t.Fatalf("dismiss: %d %s", code, body)
	}
	var decidedBy string
	if err := pg.QueryRow(`SELECT decided_by FROM sod_category_suggestions WHERE id=$1`, sugID).Scan(&decidedBy); err != nil {
		t.Fatal(err)
	}
	if decidedBy != "ARTEX" {
		t.Fatalf("建议 decided_by = %q，期望 ARTEX", decidedBy)
	}
}

func TestP12TrustRuleAndLegacyDeleteForgedActor(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	sfx := time.Now().UnixNano()
	pattern := fmt.Sprintf(`^list_assets p12-%d$`, sfx)
	code, body := p12Do(t, h, tok, http.MethodPost, "/api/intercept/trust-rules",
		map[string]any{"tool": "list_assets", "pattern": pattern, "reason": "p12 trust", "operator": p12ForgedActor, "confirm": false})
	if code != 200 {
		t.Fatalf("trust rule: %d %s", code, body)
	}
	var note string
	if err := pg.QueryRow(`SELECT message FROM intercept_rules WHERE pattern=$1`, pattern).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "by ARTEX") || strings.Contains(note, p12ForgedActor) {
		t.Fatalf("信任规则备注权威归因失配: %q", note)
	}

	// legacy 删除：legacy_audit.operator 必须是 JWT 派生值。
	lid, err := pg.CreateLegacyNode(&db.LegacyNode{
		Kind:        "experience",
		Title:       fmt.Sprintf("p12 legacy-%d", sfx),
		Summary:     "P12 删除归因验证的摘要文本",
		Fingerprint: map[string]any{"scope": "p12-test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body = p12Do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/legacy/nodes/%d?operator=%s", lid, p12ForgedActor), nil)
	if code != 200 {
		t.Fatalf("legacy delete: %d %s", code, body)
	}
	var op string
	if err := pg.QueryRow(`SELECT operator FROM legacy_audit WHERE action='delete' AND node_id=$1 ORDER BY id DESC LIMIT 1`, lid).Scan(&op); err != nil {
		t.Fatal(err)
	}
	if op != "ARTEX" {
		t.Fatalf("legacy_audit.operator = %q，期望 ARTEX", op)
	}
}

func TestP12ControlCenterForgedActor(t *testing.T) {
	s, pg, h, tok := p12Env(t)
	task, err := s.m.CreateTask("p12 control center", "异常归因", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() { _ = pg.DeleteTask(tid) })
	eid, err := pg.RaiseException(task.ExpID, db.ExceptionCannotJudgeSafely,
		json.RawMessage(fmt.Sprintf(`{"task_id":%q,"tool_key":"Bash"}`, task.ID)), "system")
	if err != nil {
		t.Fatal(err)
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/control-center/tasks/%s/exceptions/%d/resolve", task.ID, eid),
		map[string]any{"action": "reject_action", "operator": p12ForgedActor})
	if code != 200 {
		t.Fatalf("resolve exception: %d %s", code, body)
	}
	var resolvedBy string
	if err := pg.QueryRow(`SELECT resolved_by FROM exceptions WHERE id=$1`, eid).Scan(&resolvedBy); err != nil {
		t.Fatal(err)
	}
	if resolvedBy != "ARTEX" {
		t.Fatalf("异常 resolved_by = %q，期望 ARTEX", resolvedBy)
	}
	if actor, _ := p12AuditActor(t, pg, `action='exception.resolved' AND payload LIKE $1`, fmt.Sprintf(`%%"exception_id":%d%%`, eid)); actor != "ARTEX" {
		t.Fatalf("异常结算审计 actor = %q，期望 ARTEX", actor)
	}

	code, body = p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/control-center/tasks/%s/pause", task.ID), nil)
	if code != 200 {
		t.Fatalf("pause: %d %s", code, body)
	}
	if actor, _ := p12AuditActor(t, pg, `action='control_center.task_paused' AND payload LIKE $1`, fmt.Sprintf(`%%"task_id":"%s"%%`, task.ID)); actor != "ARTEX" {
		t.Fatalf("控制中心暂停审计 actor = %q，期望 ARTEX", actor)
	}
}

// TestP12DerivedFromVerifiedJWSSub 证明权威归因随已验签 JWT 的 sub 变化，
// 而非硬编码 ARTEX 或采信请求自报值。
func TestP12DerivedFromVerifiedJWSSub(t *testing.T) {
	s, pg, h, _ := p12Env(t)
	const sub = "p12-signed-user"
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   sub,
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		IssuedAt:  jwt.NewNumericDate(time.Now()),
	}).SignedString(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	draftID, err := pg.CreateKBDraft("strategy", map[string]any{
		"name":       fmt.Sprintf("p12-sub-%d", time.Now().UnixNano()),
		"template":   "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批门槛测试。",
		"applies_to": []string{"svc:http"},
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/kb/drafts/%d/approve", draftID),
		map[string]any{"actor": p12ForgedActor})
	if code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	var reviewedBy string
	if err := pg.QueryRow(`SELECT reviewed_by FROM kb_drafts WHERE id=$1`, draftID).Scan(&reviewedBy); err != nil {
		t.Fatal(err)
	}
	if reviewedBy != sub {
		t.Fatalf("reviewed_by = %q，期望验签 JWT sub=%q", reviewedBy, sub)
	}
}
