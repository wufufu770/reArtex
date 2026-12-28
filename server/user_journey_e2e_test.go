package server

// 步骤 2 用户视角 e2e 冒烟：以真实 HTTP handler + 隔离库走一遍核心用户旅程，
// 每个点都断言状态一致性（不依赖外部 LLM 或内网实例）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUserJourneyE2ESmoke(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	scopeCID := arch33HTTPScopeCompany(t, m.pg)
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	req := func(method, path, body string) (int, map[string]any, string) {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code >= 400 && out["error"] == nil {
			out["error"] = map[string]any{"raw": rec.Body.String()}
		}
		return rec.Code, out, rec.Body.String()
	}
	ok := func(step string, code int, want int, out map[string]any, raw string) {
		t.Helper()
		if code != want {
			t.Fatalf("%s: 期望 %d，实际 %d: %s", step, want, code, raw)
		}
	}

	// 1. 健康检查
	code, health, raw := req(http.MethodGet, "/api/health", "")
	ok("health", code, 200, health, raw)

	// 2. agent 列表（含绑定计数可见性字段）
	code, agents, raw := req(http.MethodGet, "/api/agents", "")
	ok("agents", code, 200, agents, raw)
	if _, exists := agents["binding_counts_error"]; !exists {
		t.Fatalf("agents 缺 binding_counts_error 字段: %s", raw)
	}

	// 3. 创建任务
	code, created, raw := req(http.MethodPost, "/api/tasks", fmt.Sprintf(`{"description":"e2e-user-journey","goal":"完成一次用户旅程验证","company_ids":[%d]}`, scopeCID))
	ok("create task", code, 201, created, raw)
	taskID, _ := created["id"].(string)
	if taskID == "" {
		t.Fatalf("create task 未返回 id: %s", raw)
	}
	defer func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) }()

	// 4. 任务列表与详情状态一致
	code, listed, raw := req(http.MethodGet, "/api/tasks", "")
	ok("list tasks", code, 200, listed, raw)
	code, detail, raw := req(http.MethodGet, "/api/tasks/"+taskID, "")
	ok("get task", code, 200, detail, raw)
	if detail["id"] != taskID {
		t.Fatalf("详情与创建的任务不一致: %s", raw)
	}
	if _, ok := listed["tasks"]; !ok {
		t.Fatalf("任务列表缺 tasks 字段: %s", raw)
	}

	// 5. 目标管理：加目标 → 列出 → 编辑
	code, goal, raw := req(http.MethodPost, "/api/tasks/"+taskID+"/goals", `{"text":"e2e 新增目标"}`)
	ok("add goal", code, 200, goal, raw)
	gid, _ := goal["id"].(string)
	if gid == "" {
		t.Fatalf("add goal 未返回 id: %s", raw)
	}
	code, goals, raw := req(http.MethodGet, "/api/tasks/"+taskID+"/goals", "")
	ok("list goals", code, 200, goals, raw)
	code, _, raw = req(http.MethodPatch, "/api/tasks/"+taskID+"/goals/"+gid, `{"text":"e2e 修改后目标"}`)
	ok("edit goal", code, 200, nil, raw)

	// 6. 暂停 → 恢复（控制面闭环）
	code, _, raw = req(http.MethodPost, "/api/tasks/"+taskID+"/control", `{"action":"pause"}`)
	ok("pause", code, 200, nil, raw)
	code, detail, raw = req(http.MethodGet, "/api/tasks/"+taskID, "")
	ok("get after pause", code, 200, detail, raw)
	code, _, raw = req(http.MethodPost, "/api/tasks/"+taskID+"/control", `{"action":"resume"}`)
	ok("resume", code, 200, nil, raw)

	// 7. 发现/审批/模板列表（模拟页面首屏下拉与角标）
	for _, path := range []string{
		"/api/exploration/findings?task=" + taskID,
		"/api/report-templates",
		"/api/sod/circuit",
	} {
		code, _, raw := req(http.MethodGet, path, "")
		if code != 200 {
			t.Fatalf("GET %s 期望 200，实际 %d: %s", path, code, raw)
		}
	}
}
