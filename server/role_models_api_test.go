package server

// K-09（0.15.235）六角色模型分配的 HTTP 层测试。走真实路由表（s.Handler()）+
// operator JWT：六行视图默认全回退（卡面验收①前半）、非法角色 400（验收：admin
// 被拒）、不存在 profile 400、绑定→视图同步→解绑→回退（验收②）、监测绑定
// 真接线（roleBoundProvider 解析到绑定 profile 的 provider；验收③的 monitor 面）
// 与无 token 401 门。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func roleModelsServer(t *testing.T) (*Server, func(string, string, string) *httptest.ResponseRecorder) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	if _, err := s.m.pg.Exec(
		`INSERT INTO llm_profiles(name,format,base_url,model,api_key) VALUES ('k09srv','openai','https://k09srv.example/v1','srv-model','k09-test-key')
		 ON CONFLICT (name) DO UPDATE SET model=EXCLUDED.model, api_key=EXCLUDED.api_key`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.m.pg.Exec(`DELETE FROM llm_profiles WHERE name='k09srv'`) })
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
}

func TestRoleModelsAPIViewAndGates(t *testing.T) {
	s, req := roleModelsServer(t)

	// 六行视图：默认全部未绑定回退、调用点状态逐角色如实（monitor=wired，
	// gate/review=pending-tier0，supervise=pending-call-point，main/command=agent-surface）。
	w := req("GET", "/api/llm/role-models", "")
	if w.Code != 200 {
		t.Fatalf("GET role-models: %d %s", w.Code, w.Body)
	}
	var list struct {
		Roles []roleModelView `json:"roles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Roles) != 6 {
		t.Fatalf("应恰六行，得到 %d", len(list.Roles))
	}
	byRole := map[string]roleModelView{}
	order := make([]string, 0, 6)
	for _, v := range list.Roles {
		byRole[v.Role] = v
		order = append(order, v.Role)
	}
	want := []string{db.RoleMain, db.RoleGate, db.RoleReview, db.RoleSupervise, db.RoleCommand, db.RoleMonitor}
	for i, r := range want {
		if order[i] != r {
			t.Fatalf("第 %d 行应 %s，得到 %s", i, r, order[i])
		}
	}
	for _, role := range want {
		v := byRole[role]
		if !v.Fallback {
			t.Fatalf("%s 初始应未绑定回退: %+v", role, v)
		}
		if v.Note == "" || v.CallPoint == "" {
			t.Fatalf("%s 缺调用点标注: %+v", role, v)
		}
	}
	if byRole[db.RoleMonitor].CallPoint != "wired" ||
		byRole[db.RoleGate].CallPoint != "pending-tier0" ||
		byRole[db.RoleReview].CallPoint != "pending-tier0" ||
		byRole[db.RoleSupervise].CallPoint != "pending-call-point" ||
		byRole[db.RoleMain].CallPoint != "agent-surface" {
		t.Fatalf("调用点状态与口径不符: monitor=%s gate=%s review=%s supervise=%s main=%s",
			byRole[db.RoleMonitor].CallPoint, byRole[db.RoleGate].CallPoint,
			byRole[db.RoleReview].CallPoint, byRole[db.RoleSupervise].CallPoint, byRole[db.RoleMain].CallPoint)
	}

	// 闸门：非法角色（admin）400——卡面验收原文；不存在 profile 400；空体 400。
	if w = req("PUT", "/api/llm/role-models/admin", `{"profile_name":"k09srv"}`); w.Code != 400 {
		t.Fatalf("非法角色 admin 应 400，得到 %d %s", w.Code, w.Body)
	}
	if w = req("PUT", "/api/llm/role-models/monitor", `{"profile_name":"不存在的配置"}`); w.Code != 400 {
		t.Fatalf("不存在 profile 应 400，得到 %d %s", w.Code, w.Body)
	}
	if w = req("PUT", "/api/llm/role-models/monitor", `{}`); w.Code != 400 {
		t.Fatalf("空 profile_name 应 400，得到 %d %s", w.Code, w.Body)
	}

	// 绑定 monitor → 视图同步（fallback=false、模型快照、调用点 wired）→
	// roleBoundProvider 解析到的就是绑定 profile 的构建源（真接线证明）→
	// 解绑 → 视图回到回退、provider 解析回退。
	if w = req("PUT", "/api/llm/role-models/monitor", `{"profile_name":"k09srv"}`); w.Code != 200 {
		t.Fatalf("绑定 monitor: %d %s", w.Code, w.Body)
	}
	if w = req("GET", "/api/llm/role-models", ""); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	list.Roles = nil
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, v := range list.Roles {
		if v.Role != db.RoleMonitor {
			continue
		}
		if v.Fallback || v.ProfileName != "k09srv" || v.Model != "srv-model" || v.UpdatedBy != "operator" {
			t.Fatalf("绑定视图未同步: %+v", v)
		}
	}
	boundProv, _, boundOK := s.roleBoundProvider(db.RoleMonitor)
	if !boundOK || boundProv == nil {
		t.Fatal("绑定后 roleBoundProvider 应解析到绑定的 provider（监测真接线）")
	}
	fallbackProv, _, fallbackOK := s.roleBoundProvider(db.RoleGate)
	if fallbackOK || fallbackProv != nil {
		t.Fatal("未绑定的 gate 应解析不到 provider（回退语义）")
	}
	// 绑定态的 MonitorJudgeFromServer 与全局装配面都可用（绑定缺失/不可用才回退）。
	if s.MonitorJudgeFromServer() == nil {
		t.Fatal("绑定态 MonitorJudgeFromServer 不应为 nil")
	}
	if w = req("DELETE", "/api/llm/role-models/monitor", ""); w.Code != 200 {
		t.Fatalf("解绑: %d %s", w.Code, w.Body)
	}
	if w = req("GET", "/api/llm/role-models", ""); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	list.Roles = nil
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, v := range list.Roles {
		if v.Role == db.RoleMonitor && !v.Fallback {
			t.Fatalf("解绑后应回退: %+v", v)
		}
	}
	if _, _, ok := s.roleBoundProvider(db.RoleMonitor); ok {
		t.Fatal("解绑后 roleBoundProvider 应回到未绑定语义")
	}

	// 门：无 token 401（settings 面与其它 /api 一致）。
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/llm/role-models"},
		{"PUT", "/api/llm/role-models/monitor"},
		{"DELETE", "/api/llm/role-models/monitor"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		wr := httptest.NewRecorder()
		s.Handler().ServeHTTP(wr, r)
		if wr.Code != 401 {
			t.Fatalf("%s %s 无 token 应 401，得到 %d", tc.method, tc.path, wr.Code)
		}
	}
}
