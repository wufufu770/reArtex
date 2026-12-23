package server

// ROLE-1（0.18.108）：角色绑定三态与写入口审计。复用既有 roleModelsServer
// harness，不改既有测试。

import (
	"encoding/json"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestRoleModelsListMarksDanglingBinding(t *testing.T) {
	s, req := roleModelsServer(t)
	// 直接插一条指向不存在 profile 的绑定（绕过 API 写入口，模拟悬空）。
	if _, err := s.m.pg.Exec(`INSERT INTO role_models(role, profile_name) VALUES ('gate','不存在的配置')
ON CONFLICT (role) DO UPDATE SET profile_name=EXCLUDED.profile_name`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM role_models WHERE role='gate'`) })

	w := req("GET", "/api/llm/role-models", "")
	var list struct {
		Roles []roleModelView `json:"roles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range list.Roles {
		if v.Role != db.RoleGate {
			continue
		}
		found = true
		if v.Fallback || v.BindingValid || v.InvalidReason == "" {
			t.Fatalf("悬空绑定必须如实标记（非回退、binding_valid=false、有原因）: %+v", v)
		}
	}
	if !found {
		t.Fatal("缺少 gate 行")
	}
}

func TestRoleModelsAuditOnBindAndUnbind(t *testing.T) {
	s, req := roleModelsServer(t)
	if w := req("PUT", "/api/llm/role-models/monitor", `{"profile_name":"k09srv"}`); w.Code != 200 {
		t.Fatalf("绑定: %d %s", w.Code, w.Body)
	}
	if w := req("DELETE", "/api/llm/role-models/monitor", ""); w.Code != 200 {
		t.Fatalf("解绑: %d %s", w.Code, w.Body)
	}
	var n int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE tool_name='role-models' AND action IN ('role_models.set','role_models.delete')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("绑定与解绑都应留审计，实际 %d 条", n)
	}
}
