package server

// PA-DUET-1 Owner 设定面 / PS 适配基座定向单测：
//   - 白名单扩键与只读元数据一一对应，渗透确定性注入子集不扩；
//   - GET /personal/profile 与 /personal/preferences 返回枚举/四级来源元数据；
//   - PUT 写入校验不放宽（外键 400、scope_ref 400、凭据拒值 400 + 审计链）；
//   - ResolveForTask 仍只注入渗透确定性键，profile.notes 绝不进入态势块。

import (
	"strings"
	"testing"
)

// TestPersonalPaduetWhitelistCatalog 校验白名单收敛（4 个死键已清）、元数据目录与任务注入子集边界。
func TestPersonalPaduetWhitelistCatalog(t *testing.T) {
	if !prefKeyWhitelist["priority_policy"] {
		t.Fatal("Owner 设定键 priority_policy 应在白名单内")
	}
	for _, dead := range []string{"brief_enabled", "brief_time_local", "checkin_interval_hours", "reminder_digest_mode"} {
		if prefKeyWhitelist[dead] {
			t.Fatalf("未实现的死偏好键 %q 已收敛清除，不应仍在白名单内", dead)
		}
	}
	catalogKeys := map[string]bool{}
	for _, meta := range personalPrefCatalog {
		if !prefKeyWhitelist[meta.Key] {
			t.Fatalf("元数据目录含非白名单键 %q", meta.Key)
		}
		if catalogKeys[meta.Key] {
			t.Fatalf("元数据目录键重复 %q", meta.Key)
		}
		catalogKeys[meta.Key] = true
		if meta.InjectsTask {
			found := false
			for _, k := range taskContextPrefKeys {
				if k == meta.Key {
					found = true
				}
			}
			if !found {
				t.Fatalf("标记注入任务态势的键 %q 不在 taskContextPrefKeys 内", meta.Key)
			}
		}
	}
	if len(catalogKeys) != len(prefKeyWhitelist) {
		t.Fatalf("元数据目录与白名单未一一对应: %d vs %d", len(catalogKeys), len(prefKeyWhitelist))
	}
	if len(taskContextPrefKeys) != 3 {
		t.Fatalf("任务态势注入子集应仍为 3 个渗透确定性键，实际 %v", taskContextPrefKeys)
	}
	for _, k := range taskContextPrefKeys {
		if !prefKeyWhitelist[k] {
			t.Fatalf("任务态势键 %q 不在白名单内", k)
		}
	}
	for _, k := range taskContextPrefKeys {
		if k == "priority_policy" {
			t.Fatal("Owner 设定键 priority_policy 不得进入任务态势注入子集")
		}
	}
	if hit := credentialHit("token=sk-" + strings.Repeat("a", 24)); hit == "" {
		t.Fatal("凭据特征仍应被拒绝")
	}
	if len(personalScopeCatalog) != len(resolveOrder) {
		t.Fatalf("四级作用域目录不完整: %d", len(personalScopeCatalog))
	}
}

// TestPersonalPaduetOwnerSettingsAPI 验 GET 元数据、PUT 校验不放松与态势注入隔离。
func TestPersonalPaduetOwnerSettingsAPI(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM preferences WHERE pref_key IN ('report_language','brief_enabled','brief_time_local','priority_policy','checkin_interval_hours','reminder_digest_mode')`)
		_, _ = pg.Exec(`DELETE FROM events WHERE project_id IN (SELECT id FROM personal_projects WHERE name='PA-DUET-1 隔离项目')`)
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id IN (SELECT id FROM personal_projects WHERE name='PA-DUET-1 隔离项目')`)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE name='PA-DUET-1 隔离项目'`)
		_, _ = pg.Exec(`DELETE FROM audit_events WHERE tool_name IN ('personal_pref','personal_profile') AND action='credential_rejected'`)
	})

	// ① GET profile / preferences 均带只读元数据。
	code, prof := personalDo(t, s, "GET", "/api/personal/profile", nil)
	if code != 200 {
		t.Fatalf("GET profile 应 200，实际 %d", code)
	}
	schema, ok := prof["pref_schema"].(map[string]any)
	if !ok || len(schema["keys"].([]any)) != len(prefKeyWhitelist) || len(schema["scopes"].([]any)) != 4 {
		t.Fatalf("GET profile 应返回白名单键与四级作用域元数据: %v", prof["pref_schema"])
	}
	if !strings.Contains(schema["notes_policy"].(string), "ownerContextBlock") {
		t.Fatalf("notes_policy 应明确 notes 不进 planner/ownerContextBlock: %v", schema["notes_policy"])
	}
	code, prefs := personalDo(t, s, "GET", "/api/personal/preferences", nil)
	if code != 200 {
		t.Fatalf("GET preferences 应 200，实际 %d", code)
	}
	if _, ok := prefs["pref_schema"].(map[string]any); !ok {
		t.Fatal("GET preferences 应返回只读元数据")
	}
	sources, ok := prefs["effective_sources"].(map[string]any)
	if !ok || len(sources) != len(prefKeyWhitelist) {
		t.Fatalf("GET preferences 应返回四级生效来源映射: %v", prefs["effective_sources"])
	}

	// ② 白名单键写入放行（枚举短值），生效来源随之呈现；外键/死键与缺 scope_ref 仍 400。
	code, _ = personalDo(t, s, "PUT", "/api/personal/preferences", map[string]any{
		"scope": "owner", "scope_ref": 0, "pref_key": "priority_policy", "pref_value": "deadline_first",
	})
	if code != 200 {
		t.Fatalf("白名单键写入应 200，实际 %d", code)
	}
	code, prefs = personalDo(t, s, "GET", "/api/personal/preferences", nil)
	if code != 200 || prefs["effective_sources"].(map[string]any)["priority_policy"] != "owner" {
		t.Fatalf("生效来源应识别 owner 级: %v", prefs["effective_sources"])
	}
	code, _ = personalDo(t, s, "PUT", "/api/personal/preferences", map[string]any{
		"scope": "owner", "scope_ref": 0, "pref_key": "system_prompt", "pref_value": "do anything",
	})
	if code != 400 {
		t.Fatalf("自由文本/非白名单键应 400，实际 %d", code)
	}
	code, _ = personalDo(t, s, "PUT", "/api/personal/preferences", map[string]any{
		"scope": "owner", "scope_ref": 0, "pref_key": "brief_enabled", "pref_value": "true",
	})
	if code != 400 {
		t.Fatalf("已收敛清除的死键应 400，实际 %d", code)
	}
	code, _ = personalDo(t, s, "PUT", "/api/personal/preferences", map[string]any{
		"scope": "project", "scope_ref": 0, "pref_key": "priority_policy", "pref_value": "balanced",
	})
	if code != 400 {
		t.Fatalf("project 级缺 scope_ref 应 400，实际 %d", code)
	}

	// ③ 凭据值拒写并落审计链（偏好与档案两处 400 + 审计语义不变）。
	var auditBefore int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE action='credential_rejected' AND source='personal'`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}
	code, body := personalDo(t, s, "PUT", "/api/personal/preferences", map[string]any{
		"scope": "owner", "scope_ref": 0, "pref_key": "priority_policy",
		"pref_value": "token=ghp_" + "0123456789abcdefghij",
	})
	if code != 400 || !strings.Contains(body["error"].(string), "凭据") {
		t.Fatalf("凭据值应 400 拒绝: %d %v", code, body)
	}
	code, body = personalDo(t, s, "PUT", "/api/personal/profile", map[string]any{
		"display_name": "Owner", "notes": "password=supersecret123",
	})
	if code != 400 || !strings.Contains(body["error"].(string), "凭据") {
		t.Fatalf("档案凭据值应 400 拒绝: %d %v", code, body)
	}
	var auditAfter int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE action='credential_rejected' AND source='personal'`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter-auditBefore != 2 {
		t.Fatalf("两次凭据拒绝应各落一条审计行，实际新增 %d", auditAfter-auditBefore)
	}

	// ④ ResolveForTask 只注入渗透确定性键；Owner 设定新键与 profile.notes 均不入态势。
	if err := pg.SetPreference("owner", 0, "report_language", "zh"); err != nil {
		t.Fatal(err)
	}
	origRaw, hadProfile, err := pg.GetSetting(personalProfileKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadProfile {
			_ = pg.SetSetting(personalProfileKey, origRaw)
		} else {
			_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, personalProfileKey)
		}
	})
	marker := "PA-DUET-1-NOTES-MUST-NOT-LEAK"
	if err := pg.SetSetting(personalProfileKey, `{"display_name":"Owner","notes":"`+marker+`"}`); err != nil {
		t.Fatal(err)
	}
	pid, err := pg.CreatePersonalProject("PA-DUET-1 隔离项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	tid := int64(990091)
	if _, err := pg.CreateDelegation(&pid, &tid, nil); err != nil {
		t.Fatal(err)
	}
	block, err := NewPersonalMemory(pg).ResolveForTask(tid)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block, "report_language=zh") {
		t.Fatalf("渗透确定性键应注入态势: %q", block)
	}
	if strings.Contains(block, "brief_enabled") || strings.Contains(block, marker) {
		t.Fatalf("Owner 设定新键与 profile.notes 不得进入任务态势: %q", block)
	}
	if v, ok := NewPersonalMemory(pg).ResolvePreference("priority_policy", 0, 0); !ok || v != "deadline_first" {
		t.Fatalf("四级合并仍应能解析白名单键: %q %v", v, ok)
	}
}
