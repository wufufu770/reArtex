package server

// 替换后审查报告 §3.4 P2-2：安全相关审计写入静默丢弃。
//
// 这里用真实数据库触发器让 db.AppendAuditEvent 返回错误（不是 mock 掉 Appender），
// 断言：
//   - 所有 11 处审计写失败都带 `[audit] 安全审计写入失败 actor=... action=...` 日志；
//   - 凭据拒绝 / 委派拒绝 / 熔断等关键面响应或状态明示 audit_recorded=false（fail-closed），
//     绝不静默当成功；
//   - 治理面的 actor 由已验签 JWT sub 派生（P1-2 口径），既有安全门与审批链哈希零放宽。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/credbreaker"
	"github.com/golang-jwt/jwt/v5"
)

const todoTestCredential = "AKIAIOSFODNN7EXAMPLE"

// todoAuditFailTrigger 在 audit_events 上装 BEFORE INSERT 失败触发器，
// 令真实 AppendAuditEvent 链路报错，测试结束卸载（测试库隔离，绝不碰现役库）。
func todoAuditFailTrigger(t *testing.T, pg *db.DB) {
	t.Helper()
	const fn = "artex_todo_audit_inject_fail"
	const trg = "artex_todo_audit_inject_fail_trg"
	if _, err := pg.Exec(`CREATE OR REPLACE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'injected audit append failure (P2-2)';
END $$;`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`CREATE TRIGGER ` + trg + ` BEFORE INSERT ON audit_events
FOR EACH ROW EXECUTE FUNCTION ` + fn + `()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DROP TRIGGER IF EXISTS ` + trg + ` ON audit_events`)
		_, _ = pg.Exec(`DROP FUNCTION IF EXISTS ` + fn + `()`)
	})
}

// todoAuditCaptureLog 收集 log.Printf 输出并恢复全局 logger。
func todoAuditCaptureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	origOut, origFlags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(origOut); log.SetFlags(origFlags) })
	return buf
}

func todoSignedToken(t *testing.T, s *Server, sub string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   sub,
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		IssuedAt:  jwt.NewNumericDate(time.Now()),
	}).SignedString(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func todoDo(t *testing.T, h http.Handler, tok, method, path string, body any) (int, string) {
	t.Helper()
	var req *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(method, path, bytes.NewReader(b))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func todoAssertAuditLog(t *testing.T, buf *bytes.Buffer, actor, action string) {
	t.Helper()
	want := fmt.Sprintf("[audit] 安全审计写入失败 actor=%s action=%s:", actor, action)
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("缺少审计失败日志 %q，实际日志：%s", want, buf.String())
	}
}

func todoAssertAuditRecordedFalse(t *testing.T, body, what string) {
	t.Helper()
	if !strings.Contains(body, "audit_recorded=false") {
		t.Fatalf("%s 未在审计写失败时明示 audit_recorded=false：%s", what, body)
	}
}

// TestTodoP22AuditFailKeySurfaces 钉住凭据拒绝 / 委派拒绝 / 熔断面在审计写失败时
// 不静默当成功（响应或状态 fail-closed），并全部输出 [audit] 日志。
func TestTodoP22AuditFailKeySurfaces(t *testing.T) {
	s, pg := taskHallTestServer(t)
	logBuf := todoAuditCaptureLog(t)

	// 先建好委派夹具，再注入审计写失败（夹具自身也要写审计链）。
	projID := personalFixtureProject(t, pg, "P2-2 审计失败项目")
	task := personalFixtureTask(t, pg, "P2-2 审计失败任务")
	delegID := personalCreateDelegationFor(t, s, projID, task.ID)
	t.Cleanup(func() { personalCleanupDelegation(t, pg, projID, task.ID, delegID) })
	// 终态委派用于触发 delegationEngineAction 的前置拒绝审计。
	if _, err := pg.Exec(`UPDATE delegations SET state='failed' WHERE id=$1`, delegID); err != nil {
		t.Fatal(err)
	}

	// 预置一条熔断冷却窗，待熔断审计失败时验证 forget 不抹掉持久化窗口（fail-closed）。
	cooldownKey := credbreaker.Key{ProfileID: 92221, Host: "cooldown.example"}
	until := time.Now().Add(20 * time.Minute)
	if err := pg.SaveCredBreakerState(db.CredBreakerState{
		ProfileID: cooldownKey.ProfileID, Host: cooldownKey.Host,
		Consecutive: 2, OpenUntil: &until, LastReason: "HTTP 401",
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.ClearCredBreakerState(cooldownKey.ProfileID, cooldownKey.Host) })

	todoAuditFailTrigger(t, pg)
	tok := todoSignedToken(t, s, "ARTEX")

	// ① personal_profile 凭据拒绝。
	logBuf.Reset()
	code, body := personalDo(t, s, http.MethodPut, "/api/personal/profile",
		map[string]any{"display_name": " tester ", "notes": todoTestCredential})
	if code != http.StatusBadRequest {
		t.Fatalf("凭据特征必须 400，实际 %d %v", code, body)
	}
	todoAssertAuditRecordedFalse(t, fmt.Sprint(body["error"]), "personal_profile 凭据拒绝")
	todoAssertAuditLog(t, logBuf, "owner", "credential_rejected")

	// ② personal_routine 创建凭据拒绝（routines 路由挂在 registerPersonalControlsRoutes）。
	logBuf.Reset()
	code, raw := todoDo(t, s.Handler(), tok, http.MethodPost, "/api/personal/routines",
		map[string]any{"name": todoTestCredential, "action": routineCheckBlocked, "interval_hours": 1})
	if code != http.StatusBadRequest {
		t.Fatalf("例行巡检凭据名必须 400，实际 %d %s", code, raw)
	}
	todoAssertAuditRecordedFalse(t, raw, "personal_routine 创建凭据拒绝")
	todoAssertAuditLog(t, logBuf, "owner", "credential_rejected")

	// ②b personal_routine 更新名称凭据拒绝（personalRoutineCredentialReject 第二调用点）。
	routine, rerr := pg.CreatePersonalRoutine("p22-正常巡检名", routineCheckBlocked, 1, true)
	if rerr != nil {
		t.Fatal(rerr)
	}
	t.Cleanup(func() { _ = pg.DeletePersonalRoutine(routine.ID) })
	logBuf.Reset()
	code, raw = todoDo(t, s.Handler(), tok, http.MethodPatch,
		fmt.Sprintf("/api/personal/routines/%d", routine.ID), map[string]any{"name": todoTestCredential})
	if code != http.StatusBadRequest {
		t.Fatalf("例行巡检改名凭据拦截必须 400，实际 %d %s", code, raw)
	}
	todoAssertAuditRecordedFalse(t, raw, "personal_routine 更新凭据拒绝")
	todoAssertAuditLog(t, logBuf, "owner", "credential_rejected")

	// ③ personal_pref 偏好凭据拒绝（PersonalMemory.SetPreference）。
	logBuf.Reset()
	mem := NewPersonalMemory(pg)
	err := mem.SetPreference(ScopeOwner, 0, "priority_policy", todoTestCredential)
	if err == nil || !strings.Contains(err.Error(), "audit_recorded=false") {
		t.Fatalf("偏好凭据拒绝+审计失败必须返回合并错误，实际 %v", err)
	}
	todoAssertAuditLog(t, logBuf, "owner", "credential_rejected")
	// 既有安全门零放宽：凭据值绝不可落库。
	var prefVal string
	if err := pg.QueryRow(`SELECT COALESCE(value,'') FROM preferences
WHERE scope='owner' AND scope_ref=0 AND pref_key='priority_policy'`).Scan(&prefVal); err == nil && prefVal != "" {
		t.Fatalf("凭据值不得写入偏好表: %q", prefVal)
	}

	// ④ TransitionDelegation 非法迁移拒绝审计。
	logBuf.Reset()
	err = TransitionDelegation(pg, delegID, "planned", "P2-2 非法迁移")
	if err == nil || !strings.Contains(err.Error(), "audit_recorded=false") {
		t.Fatalf("非法迁移+审计失败必须返回合并错误，实际 %v", err)
	}
	todoAssertAuditLog(t, logBuf, "owner", "delegation_transition_rejected")
	if g, gerr := pg.GetDelegation(delegID); gerr != nil || g == nil || g.State != "failed" {
		t.Fatalf("终态委派状态不得改变: %+v %v", g, gerr)
	}

	// ⑤ delegationEngineAction 前置拒绝审计（auditDelegationActionRejected）。
	logBuf.Reset()
	code, raw = todoDo(t, s.Handler(), tok, http.MethodPost,
		fmt.Sprintf("/api/personal/delegations/%d/cancel", delegID), nil)
	if code != http.StatusConflict {
		t.Fatalf("终态委派 cancel 必须 409，实际 %d %s", code, raw)
	}
	todoAssertAuditRecordedFalse(t, raw, "委派干预拒绝")
	todoAssertAuditLog(t, logBuf, "owner", "delegation_transition_rejected")

	// ⑥ 凭据熔断 onOpen 审计失败：日志可见，且按既有 fail-closed 口径禁止清除持久化冷却窗。
	logBuf.Reset()
	breaker := newCredBreakerRegistry(pg)
	tripKey := credbreaker.Key{ProfileID: 92221, Host: "trip.example"}
	breaker.Record(tripKey, 401)
	if !breaker.Record(tripKey, 403) {
		t.Fatal("第二次 401/403 必须触发熔断")
	}
	todoAssertAuditLog(t, logBuf, "platform", "cred_breaker.open")
	breaker.Reset(cooldownKey) // forget 在审计失败期间必须拒绝清除
	rows, err := pg.LoadCredBreakerState()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.ProfileID == cooldownKey.ProfileID && r.Host == cooldownKey.Host {
			found = true
		}
	}
	if !found {
		t.Fatal("熔断审计写入失败时不得清除持久化冷却窗（fail-closed）")
	}

	// 审计链哈希零放宽：失败注入回滚后链仍完整。
	if _, err := pg.VerifyAuditChain(); err != nil {
		t.Fatalf("审计链应保持完整: %v", err)
	}
}

// TestTodoP22AuditFailGovernanceAndActor 钉住治理面审计失败不吞错、
// actor 由 JWT sub 派生（P1-2 口径），既有审批链哈希零放宽。
func TestTodoP22AuditFailGovernanceAndActor(t *testing.T) {
	s, req := roleModelsServer(t)
	pg := s.m.pg
	const sub = "todo-p22-signed-actor"
	tok := todoSignedToken(t, s, sub)
	logBuf := todoAuditCaptureLog(t)

	// 先正常绑定一次，验证无失败注入时权威 actor 来自 JWT sub（不是 "operator"）。
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/api/llm/role-models/monitor", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("解绑: %d %s", w.Code, w.Body)
	}
	var cleanActor string
	if err := pg.QueryRow(`SELECT actor FROM audit_events
WHERE tool_name='role-models' AND action='role_models.delete' ORDER BY seq DESC LIMIT 1`).Scan(&cleanActor); err != nil {
		t.Fatal(err)
	}
	if cleanActor != sub {
		t.Fatalf("role_models.delete 权威 actor = %q，期望 JWT sub=%q", cleanActor, sub)
	}

	todoAuditFailTrigger(t, pg)

	// ① role_models.set 审计写失败。
	logBuf.Reset()
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodPut, "/api/llm/role-models/monitor",
		strings.NewReader(`{"profile_name":"k09srv"}`))
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("绑定: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"audit_recorded":false`) {
		t.Fatalf("role_models.set 审计失败必须在响应明示 audit_recorded=false: %s", w.Body.String())
	}
	todoAssertAuditLog(t, logBuf, sub, "role_models.set")

	// ② role_models.delete 审计写失败。
	logBuf.Reset()
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodDelete, "/api/llm/role-models/monitor", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("解绑: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"audit_recorded":false`) {
		t.Fatalf("role_models.delete 审计失败必须在响应明示 audit_recorded=false: %s", w.Body.String())
	}
	todoAssertAuditLog(t, logBuf, sub, "role_models.delete")

	// ③ strategy.edit 审计写失败。
	logBuf.Reset()
	strategyID, err := pg.CreateStrategy(&db.Strategy{
		Name:    "P2-2 审计失败策略",
		Summary: "对 $TARGET 的参数校验路径做一次枚举探测",
		Steps:   json.RawMessage(`["curl -X POST https://$TARGET/$PATH"]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body := todoDo(t, s.Handler(), tok, http.MethodPatch,
		fmt.Sprintf("/api/strategies/%d", strategyID), map[string]any{"summary": "人工编辑后的摘要文本"})
	if code != 200 {
		t.Fatalf("策略编辑: %d %s", code, body)
	}
	if !strings.Contains(body, `"audit_recorded":false`) {
		t.Fatalf("strategy.edit 审计失败必须在响应明示 audit_recorded=false: %s", body)
	}
	todoAssertAuditLog(t, logBuf, sub, "strategy.edit")

	// ④ skill.create_rate_alert 审计写失败（后台告警面至少日志可见）。
	logBuf.Reset()
	resetSkillCreateRate()
	if err := pg.SetSetting(skillTrustThresholdSetting, "1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.SetSetting(skillTrustThresholdSetting, "") })
	recordSkillCreateAndAlert(pg, "p22-skill-a")
	recordSkillCreateAndAlert(pg, "p22-skill-b")
	todoAssertAuditLog(t, logBuf, "platform", "skill.create_rate_alert")

	// 既有审批链哈希零放宽。
	if _, err := pg.VerifyAuditChain(); err != nil {
		t.Fatalf("审批链应保持完整: %v", err)
	}
	// 原 harness 路由仍能正常走通（无注入时），确认响应契约未破坏。
	if w := req("GET", "/api/llm/role-models", ""); w.Code != 200 {
		t.Fatalf("GET role-models: %d %s", w.Code, w.Body)
	}
}
