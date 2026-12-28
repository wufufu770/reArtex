package server

// J-01（0.15.219）四级记忆合并与守门测试：白名单外键拒、凭据值拒+审计链、
// 四级同名键合并优先级（chat > task-hall > project > owner）、项目隔离（无关
// 项目偏好不进态势）、planner ownerContext 块空串不注入。

import (
	"strings"
	"testing"
)

// TestPersonalPreferenceGates 偏好写入的门：白名单 + 凭据拦截（含审计链）。
func TestPersonalPreferenceGates(t *testing.T) {
	_, pg := taskHallTestServer(t)
	mem := NewPersonalMemory(pg)
	// ① 白名单外键拒绝（通用日程/生活类键），不落库。
	if err := mem.SetPreference(ScopeOwner, 0, "dentist_appointment", "周五"); err == nil {
		t.Fatal("白名单外键应被拒绝")
	}
	if err := mem.SetPreference(ScopeOwner, 0, "mail_password", "x"); err == nil {
		t.Fatal("白名单外键应被拒绝（凭据类键同样不在白名单）")
	}
	prefs, err := pg.ListPreferences("owner", 0)
	if err != nil || len(prefs) != 0 {
		t.Fatalf("被拒键不得落库: %+v %v", prefs, err)
	}
	// ② 凭据类值拒绝并落审计链（键在白名单内、值像凭据）。
	// audit_events 为 append-only HMAC 哈希链（禁止 DELETE 清理），共享测试库中
	// personal_api_paduet_test.go 已先写入同类行；按本次动作前后新增计数差断言。
	var auditBefore int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='personal_pref'
		AND action='credential_rejected' AND source='personal'`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}
	if err := mem.SetPreference(ScopeOwner, 0, "notify_channel", "token=ghp_"+"0123456789abcdefghij"); err == nil {
		t.Fatal("凭据类值应被拒绝")
	}
	var auditAfter int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='personal_pref'
		AND action='credential_rejected' AND source='personal'`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter-auditBefore != 1 {
		t.Fatalf("凭据拒绝应新增一条审计行，实际新增 %d", auditAfter-auditBefore)
	}
	// ③ 白名单内正常值落库；project/chat 级必须带非零 ref。
	if err := mem.SetPreference(ScopeOwner, 0, "report_language", "zh"); err != nil {
		t.Fatal(err)
	}
	if err := mem.SetPreference(ScopeProject, 0, "report_language", "zh"); err == nil {
		t.Fatal("project 级无 ref 应被拒绝")
	}
	if err := mem.SetPreference(ScopeChat, 0, "report_language", "zh"); err == nil {
		t.Fatal("chat 级无 ref 应被拒绝")
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM preferences WHERE pref_key IN ('report_language','retest_first_severity','notify_channel')`)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
	})
}

// TestPersonalScopeMergePriority 四级同名键合并：chat > task-hall > project >
// owner；缺级跳过；无关项目偏好不进本任务态势。
func TestPersonalScopeMergePriority(t *testing.T) {
	_, pg := taskHallTestServer(t)
	mem := NewPersonalMemory(pg)
	pid, err := pg.CreatePersonalProject("合并优先级项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := pg.CreatePersonalProject("无关项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	set := func(scope string, ref int64, val string) {
		if err := pg.SetPreference(scope, ref, "report_language", val); err != nil {
			t.Fatal(err)
		}
	}
	// 只有 owner 级 ⇒ 直接生效。
	set("owner", 0, "zh")
	if v, ok := mem.ResolvePreference("report_language", 0, pid); !ok || v != "zh" {
		t.Fatalf("owner 级应生效: %q %v", v, ok)
	}
	// project 级覆盖 owner 级。
	set("project", pid, "en")
	if v, _ := mem.ResolvePreference("report_language", 0, pid); v != "en" {
		t.Fatalf("project 级应覆盖 owner 级: %q", v)
	}
	// task-hall 级覆盖 project 级。
	set("task-hall", 0, "ja")
	if v, _ := mem.ResolvePreference("report_language", 0, pid); v != "ja" {
		t.Fatalf("task-hall 级应覆盖 project 级: %q", v)
	}
	// chat 级最高（有 chatRef 时）。
	set("chat", 77, "fr")
	if v, _ := mem.ResolvePreference("report_language", 77, pid); v != "fr" {
		t.Fatalf("chat 级应最高: %q", v)
	}
	// 无 chatRef ⇒ chat 级跳过，回到 task-hall。
	if v, _ := mem.ResolvePreference("report_language", 0, pid); v != "ja" {
		t.Fatalf("无 chatRef 应回落 task-hall: %q", v)
	}
	// 无关项目偏好不串（other 项目没有 project 级 ⇒ 回落 task-hall 的 ja——
	// 但 owner 级被 project 覆盖过的语义只对有 project 级的项目成立）。
	if v, _ := mem.ResolvePreference("report_language", 0, otherID); v != "ja" {
		t.Fatalf("无关项目应按自身链路合并: %q", v)
	}
	// 态势块：ResolveForTask 经委派链取项目级 + owner 兜底；键序稳定。
	tid := int64(990077)
	projID, otherProj := pid, otherID
	if _, err := pg.CreateDelegation(&projID, &tid, nil); err != nil {
		t.Fatal(err)
	}
	block, err := mem.ResolveForTask(tid)
	if err != nil || block == "" {
		t.Fatalf("有委派链的任务应产出态势块: %q %v", block, err)
	}
	if !strings.Contains(block, "report_language=ja") {
		t.Fatalf("态势块应含合并结果: %s", block)
	}
	// 无委派任务：只有 owner 级兜底（task-hall 级 notify_channel 键不在解析面
	// 之外——白名单全键解析，含 task-hall 级的 notify_channel）。
	other := int64(990078)
	if _, err := pg.CreateDelegation(&otherProj, &other, nil); err != nil {
		t.Fatal(err)
	}
	blockOther, err := mem.ResolveForTask(other)
	if err != nil || !strings.Contains(blockOther, "report_language=ja") {
		t.Fatalf("无 project 级的项目应回落 owner/task-hall 链: %q %v", blockOther, err)
	}
	// planner 回调块装配断言在 agent 包（planner_owner_context_test.go）——
	// ownerContextBlock 是未导出方法。
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM events WHERE project_id IN ($1,$2)`, pid, otherID)
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id IN ($1,$2)`, pid, otherID)
		_, _ = pg.Exec(`DELETE FROM preferences WHERE pref_key IN ('report_language','retest_first_severity','notify_channel')`)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id IN ($1,$2)`, pid, otherID)
	})
}
