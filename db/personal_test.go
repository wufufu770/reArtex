package db

// J-01（0.15.219）持久 Owner 上下文测试：建表幂等、单例 Owner（CHECK 挡第二组
// owner 行）、项目/目标/委派 CRUD 与状态机、偏好 UPSERT、事件流与未处理索引。

import (
	"encoding/json"
	"testing"
)

func TestPersonalSchemaAndAccessors(t *testing.T) {
	dsn, _, err := DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer pg.Close()
	// ① 建表幂等：连跑两次不报错。
	if err := pg.EnsurePersonalSchema(); err != nil {
		t.Fatal(err)
	}
	if err := pg.EnsurePersonalSchema(); err != nil {
		t.Fatalf("重复应用 personal schema 应幂等: %v", err)
	}
	// ② 项目 CRUD + 非法状态被 CHECK 拒。
	pid, err := pg.CreatePersonalProject("靶场项目 A", "季度授权靶场", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pg.GetPersonalProject(pid)
	if err == nil && (p == nil || p.Name != "靶场项目 A" || p.Status != "active") {
		t.Fatalf("项目读取不对: %+v %v", p, err)
	}
	if err := pg.SetPersonalProjectStatus(pid, "paused"); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetPersonalProjectStatus(pid, "退休"); err == nil {
		t.Fatal("非法项目状态应被 CHECK 拒绝")
	}
	// ③ 目标：criterion 可验证判定标准 + 状态机。
	oid, err := pg.CreateObjective(pid, "拿到域控", "存在证据链的域控会话")
	if err != nil {
		t.Fatal(err)
	}
	objs, err := pg.ListObjectives(pid)
	if err != nil || len(objs) != 1 || objs[0].Title != "拿到域控" {
		t.Fatalf("目标列表不对: %+v %v", objs, err)
	}
	if err := pg.SetObjectiveStatus(oid, "met"); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetObjectiveStatus(oid, "实现"); err == nil {
		t.Fatal("非法目标状态应被 CHECK 拒绝")
	}
	// ④ 委派：task 关联（无外键直连）+ 状态机 + 按任务取最新。
	tid := int64(4242)
	gid, err := pg.CreateDelegation(&pid, &tid, json.RawMessage(`{"note":"首轮"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.CreateDelegation(&pid, &tid, nil); err != nil {
		t.Fatal(err)
	}
	g, err := pg.DelegationByTask(tid)
	if err != nil || g == nil || g.ID == gid || g.Payload == nil {
		t.Fatalf("按任务取最新委派不对: %+v %v", g, err)
	}
	if g.ProjectID == nil || *g.ProjectID != pid {
		t.Fatalf("委派项目关联不对: %+v", g)
	}
	if err := pg.SetDelegationState(g.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetDelegationState(g.ID, "飞了"); err == nil {
		t.Fatal("非法委派状态应被 CHECK 拒绝")
	}
	// ⑤ 偏好 UPSERT：同键覆盖 + 四级作用域各一行。
	for _, tc := range []struct {
		scope string
		ref   int64
		key   string
		val   string
	}{{"owner", 0, "report_language", "zh"}, {"owner", 0, "report_language", "en"},
		{"project", pid, "report_language", "ja"}, {"task-hall", 0, "notify_channel", "dingtalk"},
		{"chat", 7, "report_language", "fr"}} {
		if err := pg.SetPreference(tc.scope, tc.ref, tc.key, tc.val); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := pg.ListPreferences("owner", 0)
	if err != nil || len(owner) != 1 || owner[0].PrefValue != "en" {
		t.Fatalf("owner 级偏好应 UPSERT 为 en: %+v %v", owner, err)
	}
	proj, err := pg.ListPreferences("project", pid)
	if err != nil || len(proj) != 1 || proj[0].PrefValue != "ja" {
		t.Fatalf("project 级偏好不对: %+v %v", proj, err)
	}
	// 单例 Owner：owner_id=0 之外的行写不进去（CHECK）。
	if _, err := pg.Exec(`INSERT INTO preferences (owner_id, scope, scope_ref, pref_key, pref_value)
		VALUES (1, 'owner', 0, 'report_language', 'xx')`); err == nil {
		t.Fatal("第二组 Owner 行应被 CHECK 挡住")
	}
	// ⑥ 事件流：落行 → 未处理列表 → 标记处理 → 消失。
	eid, err := pg.RecordPersonalEvent("task_blocked", &pid, &tid, json.RawMessage(`{"reason":"waiting approval"}`))
	if err != nil {
		t.Fatal(err)
	}
	un, err := pg.ListUnhandledEvents(10)
	if err != nil || len(un) == 0 {
		t.Fatalf("未处理事件应可见: %d %v", len(un), err)
	}
	found := false
	for _, e := range un {
		if e.ID == eid {
			found = true
		}
	}
	if !found {
		t.Fatal("新事件应在未处理列表")
	}
	if err := pg.MarkEventHandled(eid); err != nil {
		t.Fatal(err)
	}
	un, _ = pg.ListUnhandledEvents(10)
	for _, e := range un {
		if e.ID == eid {
			t.Fatal("已处理事件不应再出现在未处理列表")
		}
	}
	if _, err := pg.RecordPersonalEvent("", nil, nil, nil); err == nil {
		t.Fatal("空 event_type 应被拒绝")
	}
	// 清理（共享派生库）。
	_, _ = pg.Exec(`DELETE FROM events WHERE project_id=$1`, pid)
	_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, pid)
	_, _ = pg.Exec(`DELETE FROM preferences WHERE scope='project' AND scope_ref=$1`, pid)
	_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, pid)
}
