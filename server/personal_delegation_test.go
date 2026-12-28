package server

// J-03（0.15.221）委派生命周期与监控面测试：确定性状态机（迁移表外拒绝 + 库中
// 状态不变 + 拒绝落审计）、verified 复测证据门（复测未通过停在 completed）、
// 扩范围审批门（无审批记录不建委派）、profile/preferences/events/reminders/
// summaries/token 端点。engine 侧 pause/resume 只测非活任务路径（活任务的
// engine 控制链是既有 control-center 面已覆盖的行为，不重复测）。

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// personalCreateDelegationFor 是测试夹具：项目 + 任务 + 委派一条龙（都带清理）。
func personalCreateDelegationFor(t *testing.T, s *Server, projID, taskID int64) int64 {
	t.Helper()
	code, body := personalDo(t, s, http.MethodPost, "/api/personal/delegations",
		map[string]any{"project_id": projID, "task_id": taskID})
	if code != http.StatusOK {
		t.Fatalf("建委派应 200，实际 %d %v", code, body)
	}
	return int64(body["id"].(float64))
}

// TestPersonalDelegationLifecycleAndTimeline 全生命周期：created → planned →
// running → completed →（复测证据门 409 → 补证据 200）→ verified → reported →
// 终态不可迁出（拒绝落审计）；非法迁移库中状态不变。
func TestPersonalDelegationLifecycleAndTimeline(t *testing.T) {
	s, pg := taskHallTestServer(t)
	projID := personalFixtureProject(t, pg, "J-03 生命周期项目")
	task := personalFixtureTask(t, pg, "J-03 生命周期任务")
	delegID := personalCreateDelegationFor(t, s, projID, task.ID)
	t.Cleanup(func() { personalCleanupDelegation(t, pg, projID, task.ID, delegID) })

	// ① 非法迁移 created→verified：409 且库中状态不变。
	code, _ := personalDo(t, s, http.MethodPatch, "/api/personal/delegations/"+formatID(delegID),
		map[string]any{"state": "verified"})
	if code != http.StatusConflict {
		t.Fatalf("created→verified 应 409，实际 %d", code)
	}
	if g, _ := pg.GetDelegation(delegID); g == nil || g.State != "created" {
		t.Fatalf("非法迁移后状态应保持 created: %+v", g)
	}
	// ② 主链推进：created→planned→running→completed。
	for _, st := range []string{"planned", "running", "completed"} {
		code, body := personalDo(t, s, http.MethodPatch, "/api/personal/delegations/"+formatID(delegID),
			map[string]any{"state": st})
		if code != http.StatusOK {
			t.Fatalf("推进到 %s 应 200，实际 %d %v", st, code, body)
		}
	}
	// ③ verified 证据门：无复测结论 → 409（复测未通过停在 completed）。
	code, body := personalDo(t, s, http.MethodPatch, "/api/personal/delegations/"+formatID(delegID),
		map[string]any{"state": "verified"})
	if code != http.StatusConflict {
		t.Fatalf("无复测证据标 verified 应 409，实际 %d %v", code, body)
	}
	// 补证据：finding + reproduced=true 的复测结论。
	findingID, err := pg.AddFinding(task.ID, 0, "rce", "J-03 复测证据", "critical", "拿下域控", "证据", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO finding_retests (finding_id, status, verdict, reproduced, summary, snapshot, finished_at)
		VALUES ($1, 'completed', 'reproduced', TRUE, '复测复现', '{}', now())`, findingID); err != nil {
		t.Fatal(err)
	}
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/delegations/"+formatID(delegID),
		map[string]any{"state": "verified"})
	if code != http.StatusOK {
		t.Fatalf("有复测证据标 verified 应 200，实际 %d", code)
	}
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/delegations/"+formatID(delegID),
		map[string]any{"state": "reported"})
	if code != http.StatusOK {
		t.Fatalf("verified→reported 应 200，实际 %d", code)
	}
	// ④ 终态不可迁出：reported→running 409 + 拒绝落审计；cancel 409。
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/delegations/"+formatID(delegID),
		map[string]any{"state": "running"})
	if code != http.StatusConflict {
		t.Fatalf("reported→running 应 409，实际 %d", code)
	}
	var rejections int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE action='delegation_transition_rejected'
		AND source='personal'`).Scan(&rejections); err != nil || rejections < 2 {
		t.Fatalf("非法迁移应落审计（created→verified + reported→running ≥2 行）: %d %v", rejections, err)
	}
	code, _ = personalDo(t, s, http.MethodPost, "/api/personal/delegations/"+formatID(delegID)+"/cancel", nil)
	if code != http.StatusConflict {
		t.Fatalf("终态 cancel 应 409，实际 %d", code)
	}
	// ⑤ 时间线：created 开头、当前状态收尾、迁移事件按时间序在中间。
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/delegations/"+formatID(delegID)+"/timeline", nil)
	if code != http.StatusOK {
		t.Fatalf("时间线应 200，实际 %d", code)
	}
	tl := body["timeline"].([]any)
	if len(tl) < 7 { // created + 6 次成功迁移（planned/running/completed/verified/reported + rejected 不进时间线）
		t.Fatalf("时间线应含全部成功迁移: %d %v", len(tl), body)
	}
	first := tl[0].(map[string]any)
	last := tl[len(tl)-1].(map[string]any)
	if first["state"] != "created" || last["state"] != "reported" {
		t.Fatalf("时间线首尾应为 created/reported: %v … %v", first, last)
	}
	// ⑥ 详情四路聚合面：delegation + events 键在。
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/delegations/"+formatID(delegID), nil)
	if code != http.StatusOK || body["delegation"] == nil {
		t.Fatalf("详情应 200 且含 delegation: %d %v", code, body)
	}
}

// TestPersonalDelegationFlagAndDuplicate 一任务一存活委派 + flag 异常（原因必填）。
func TestPersonalDelegationFlagAndDuplicate(t *testing.T) {
	s, pg := taskHallTestServer(t)
	projID := personalFixtureProject(t, pg, "J-03 重复委派项目")
	task := personalFixtureTask(t, pg, "J-03 重复委派任务")
	delegID := personalCreateDelegationFor(t, s, projID, task.ID)
	t.Cleanup(func() { personalCleanupDelegation(t, pg, projID, task.ID, delegID) })

	// ① 同任务再委派 → 409。
	code, body := personalDo(t, s, http.MethodPost, "/api/personal/delegations",
		map[string]any{"project_id": projID, "task_id": task.ID})
	if code != http.StatusConflict {
		t.Fatalf("同任务存活委派再建应 409，实际 %d %v", code, body)
	}
	// ② flag 无原因 → 400；有原因 → 200 state=failed。
	code, _ = personalDo(t, s, http.MethodPost, "/api/personal/delegations/"+formatID(delegID)+"/flag",
		map[string]any{"reason": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("flag 无原因应 400，实际 %d", code)
	}
	code, _ = personalDo(t, s, http.MethodPost, "/api/personal/delegations/"+formatID(delegID)+"/flag",
		map[string]any{"reason": "环境炸了，等人工"})
	if code != http.StatusOK {
		t.Fatalf("flag 应 200，实际 %d", code)
	}
	if g, _ := pg.GetDelegation(delegID); g == nil || g.State != "failed" {
		t.Fatalf("flag 后应 failed: %+v", g)
	}
	// ③ failed 后同任务可重新委派（failed 不是存活态）。
	code, body = personalDo(t, s, http.MethodPost, "/api/personal/delegations",
		map[string]any{"project_id": projID, "task_id": task.ID})
	if code != http.StatusOK {
		t.Fatalf("failed 后应可重新委派，实际 %d %v", code, body)
	}
}

// TestPersonalDelegationScopeGate 扩范围审批门：项目锚公司 A、任务 scope 含锚外
// 公司 B ⇒ 无审批记录 403；approve-scope 落审计后放行；项目未锚公司不设门。
func TestPersonalDelegationScopeGate(t *testing.T) {
	s, pg := taskHallTestServer(t)
	aID, bID := personalFixtureCompany(t, pg, "J-03-锚公司"), personalFixtureCompany(t, pg, "J-03-锚外公司")
	projID, err := pg.CreatePersonalProject("J-03 锚项目", "", &aID)
	if err != nil {
		t.Fatal(err)
	}
	task := personalFixtureTask(t, pg, "J-03 跨范围任务")
	for _, cid := range []int64{aID, bID} {
		if _, err := pg.Exec(`INSERT INTO task_scope (task_id, kind, company_id, source) VALUES ($1,'company',$2,'manual')`,
			task.ID, cid); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1 OR task_id=$2`, projID, task.ID)
		_, _ = pg.Exec(`DELETE FROM events WHERE project_id=$1 OR task_id=$2`, projID, task.ID)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projID)
		_ = pg.DeleteTask(task.ID) // task_scope 级联
		_, _ = pg.Exec(`DELETE FROM companies WHERE id IN ($1,$2)`, aID, bID)
	})
	// ① 无审批记录：403，不建委派。
	code, body := personalDo(t, s, http.MethodPost, "/api/personal/delegations",
		map[string]any{"project_id": projID, "task_id": task.ID})
	if code != http.StatusForbidden {
		t.Fatalf("扩范围无审批应 403，实际 %d %v", code, body)
	}
	list, _ := pg.ListDelegations(projID)
	if len(list) != 0 {
		t.Fatalf("403 后不得建委派: %+v", list)
	}
	// ② approve-scope：reason 必填；落审计后放行。
	code, _ = personalDo(t, s, http.MethodPost, "/api/personal/delegations/approve-scope",
		map[string]any{"project_id": projID, "task_id": task.ID, "reason": ""})
	if code != http.StatusBadRequest {
		t.Fatalf("approve-scope 无 reason 应 400，实际 %d", code)
	}
	code, _ = personalDo(t, s, http.MethodPost, "/api/personal/delegations/approve-scope",
		map[string]any{"project_id": projID, "task_id": task.ID, "reason": "Owner 确认临时扩到 B 公司子域"})
	if code != http.StatusOK {
		t.Fatalf("approve-scope 应 200，实际 %d", code)
	}
	delegID := personalCreateDelegationFor(t, s, projID, task.ID)
	// ③ 项目未锚公司：直接放行（任务自身授权面在任务创建路径把关）。
	freeProj, err := pg.CreatePersonalProject("J-03 无锚项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, freeProj)
		_, _ = pg.Exec(`DELETE FROM events WHERE project_id=$1`, freeProj)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, freeProj)
	})
	task2 := personalFixtureTask(t, pg, "J-03 无锚任务")
	t.Cleanup(func() { _ = pg.DeleteTask(task2.ID) })
	code, body = personalDo(t, s, http.MethodPost, "/api/personal/delegations",
		map[string]any{"project_id": freeProj, "task_id": task2.ID})
	if code != http.StatusOK {
		t.Fatalf("无锚项目应直接放行，实际 %d %v", code, body)
	}
	_ = delegID // 锚项目委派已在断言中验证存在性（403→审批→200）
}

// TestPersonalProfilePrefsEventsSummaries profile/preferences/events/reminders/
// summaries/token 端点一组。
func TestPersonalProfilePrefsEventsSummaries(t *testing.T) {
	s, pg := taskHallTestServer(t)
	// ① profile：凭据形状值拒绝 + 审计；正常值往返。
	// audit_events 为 append-only HMAC 哈希链（禁止 DELETE 清理），共享测试库中
	// personal_api_paduet_test.go 已先写入同类行；按本次动作前后新增计数差断言。
	var auditBefore int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='personal_profile'
		AND action='credential_rejected'`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}
	code, _ := personalDo(t, s, http.MethodPut, "/api/personal/profile",
		map[string]any{"display_name": "x", "notes": "token=ghp_" + "0123456789abcdefghij"})
	if code != http.StatusBadRequest {
		t.Fatalf("profile 凭据值应 400，实际 %d", code)
	}
	var auditAfter int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='personal_profile'
		AND action='credential_rejected'`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter-auditBefore != 1 {
		t.Fatalf("profile 凭据拒绝应新增审计恰 1 行，实际新增 %d", auditAfter-auditBefore)
	}
	code, _ = personalDo(t, s, http.MethodPut, "/api/personal/profile",
		map[string]any{"display_name": "Sentinel", "notes": "只做授权内渗透"})
	if code != http.StatusOK {
		t.Fatalf("profile 正常写入应 200，实际 %d", code)
	}
	code, body := personalDo(t, s, http.MethodGet, "/api/personal/profile", nil)
	if code != http.StatusOK || body["initialized"] != true || body["display_name"] != "Sentinel" {
		t.Fatalf("profile 往返失败: %d %v", code, body)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM settings WHERE key='personal_profile'`)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
	})
	// ② preferences：白名单外 400；白名单内写入并可全量读。
	code, _ = personalDo(t, s, http.MethodPut, "/api/personal/preferences",
		map[string]any{"scope": "owner", "pref_key": "dentist_appointment", "pref_value": "周五"})
	if code != http.StatusBadRequest {
		t.Fatalf("白名单外偏好应 400，实际 %d", code)
	}
	code, _ = personalDo(t, s, http.MethodPut, "/api/personal/preferences",
		map[string]any{"scope": "owner", "pref_key": "report_language", "pref_value": "zh"})
	if code != http.StatusOK {
		t.Fatalf("白名单内偏好应 200，实际 %d", code)
	}
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/preferences", nil)
	if code != http.StatusOK {
		t.Fatalf("preferences 读应 200，实际 %d", code)
	}
	found := false
	for _, raw := range body["preferences"].([]any) {
		if p := raw.(map[string]any); p["pref_key"] == "report_language" && p["pref_value"] == "zh" {
			found = true
		}
	}
	if !found {
		t.Fatalf("preferences 应含刚写入的键: %v", body)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM preferences WHERE pref_key IN ('report_language','retest_first_severity','notify_channel')`)
	})
	// ③ events/ack/reminders：委派创建落事件；ack 后从未处理面消失。
	projID := personalFixtureProject(t, pg, "J-03 事件项目")
	task := personalFixtureTask(t, pg, "J-03 事件任务")
	delegID := personalCreateDelegationFor(t, s, projID, task.ID)
	t.Cleanup(func() { personalCleanupDelegation(t, pg, projID, task.ID, delegID) })
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/events?task_id="+formatID(task.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("events 读应 200，实际 %d", code)
	}
	var evID float64
	for _, raw := range body["events"].([]any) {
		if e := raw.(map[string]any); e["event_type"] == "delegation_created" {
			evID = e["id"].(float64)
		}
	}
	if evID == 0 {
		t.Fatalf("events 应含 delegation_created: %v", body)
	}
	code, _ = personalDo(t, s, http.MethodPost, "/api/personal/events/"+formatID(int64(evID))+"/ack", nil)
	if code != http.StatusOK {
		t.Fatalf("ack 应 200，实际 %d", code)
	}
	code, body = personalDo(t, s, http.MethodGet,
		"/api/personal/events?task_id="+formatID(task.ID)+"&unhandled=1", nil)
	for _, raw := range body["events"].([]any) {
		if e := raw.(map[string]any); e["id"].(float64) == evID {
			t.Fatalf("ack 后事件不得再出现在未处理面: %v", body)
		}
	}
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/reminders", nil)
	if code != http.StatusOK {
		t.Fatalf("reminders 应 200，实际 %d", code)
	}
	for _, raw := range body["reminders"].([]any) {
		if rm := raw.(map[string]any); rm["event_id"].(float64) == evID {
			t.Fatalf("ack 后提醒面不得再含该事件: %v", body)
		}
	}
	// ④ summaries：按项目出每任务确定性摘要（goals/findings/复测同源）。
	if _, err := pg.AddFinding(task.ID, 0, "sqli", "J-03 摘要发现", "high", "注入", "证据", "worker", nil); err != nil {
		t.Fatal(err)
	}
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/summaries?project_id="+formatID(projID), nil)
	if code != http.StatusOK {
		t.Fatalf("summaries 应 200，实际 %d", code)
	}
	sums := body["summaries"].([]any)
	if len(sums) != 1 {
		t.Fatalf("summaries 应恰 1 行: %v", body)
	}
	row := sums[0].(map[string]any)
	if row["task_id"].(float64) != float64(task.ID) || row["findings"].(float64) != 1 {
		t.Fatalf("摘要行不符: %v", row)
	}
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/summaries/"+formatID(task.ID), nil)
	// CreateTask(desc…) 只填 description 不填 name（name 空 = 未命名），断言 id+状态。
	if code != http.StatusOK || body["task_id"].(float64) != float64(task.ID) || body["task_status"] != "created" {
		t.Fatalf("单任务摘要应 200 且含 id/状态: %d %v", code, body)
	}
	code, _ = personalDo(t, s, http.MethodGet, "/api/personal/summaries/99999999", nil)
	if code != http.StatusNotFound {
		t.Fatalf("不存在任务摘要应 404，实际 %d", code)
	}
	// ⑤ token/summary：与 /api/tokens/usage 同口径（键在即可，数值不另造）。
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/token/summary", nil)
	if code != http.StatusOK || body["by_profile"] == nil || body["daily"] == nil {
		t.Fatalf("token/summary 应 200 且带 by_profile/daily: %d %v", code, body)
	}
}

// ── 夹具 ────────────────────────────────────────────────────────────────────

// personalFixtureProject 建项目（清理由用例的 t.Cleanup 统一做）。
func personalFixtureProject(t *testing.T, pg *db.DB, name string) int64 {
	t.Helper()
	id, err := pg.CreatePersonalProject(name, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// personalFixtureTask 建任务（清理由用例的 t.Cleanup 统一做）。
func personalFixtureTask(t *testing.T, pg *db.DB, desc string) *db.Task {
	t.Helper()
	task, err := pg.CreateTask(desc, "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// personalCleanupDelegation 清委派及其事件与审计（项目/任务由用例自清或在此一并清）。
func personalCleanupDelegation(t *testing.T, pg *db.DB, projID, taskID, delegID int64) {
	t.Helper()
	_, _ = pg.Exec(`DELETE FROM events WHERE project_id=$1 OR task_id=$2`, projID, taskID)
	_, _ = pg.Exec(`DELETE FROM delegations WHERE id=$1`, delegID)
	// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
	_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projID)
	_ = pg.DeleteTask(taskID)
}

// personalFixtureCompany 建公司行（唯一 nkey；清理由用例处理）。
func personalFixtureCompany(t *testing.T, pg *db.DB, name string) int64 {
	t.Helper()
	var id int64
	nkey := fmt.Sprintf("j03-%d", time.Now().UnixNano())
	if err := pg.QueryRow(`INSERT INTO companies(name, nkey) VALUES ($1,$2) RETURNING id`, name, nkey).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
