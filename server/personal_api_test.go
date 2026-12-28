package server

// J-02（0.15.220）项目/目标追踪 REST 面测试：项目 CRUD + 聚合位、目标
// criterion 必填门、met 确定性判定（无证据拒绝 → 证据齐放行 + 审计链）、
// task_id 联动读取。路由不带 requireAuth 包装（那是通用中间件，别处已测），
// 直接把 handler 挂到临时 mux 上打。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// personalDo 把请求打进注册好 personal 路由的 mux，返回状态码与解码后的 JSON。
func personalDo(t *testing.T, s *Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	s.registerPersonalRoutes(mux)
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON: %d %s", rec.Code, rec.Body.String())
		}
	}
	return rec.Code, out
}

// TestPersonalProjectsAPI 项目端点：创建（空名 400）→ 列表含聚合位 → 改名/改状态
// → 非法状态 400 → 不存在 404。
func TestPersonalProjectsAPI(t *testing.T) {
	s, pg := taskHallTestServer(t)
	// ① 创建：空名拒绝。
	code, _ := personalDo(t, s, http.MethodPost, "/api/personal/projects", map[string]any{"name": ""})
	if code != http.StatusBadRequest {
		t.Fatalf("空名创建应 400，实际 %d", code)
	}
	code, body := personalDo(t, s, http.MethodPost, "/api/personal/projects",
		map[string]any{"name": "J-02 项目", "description": "渗透测试项目"})
	if code != http.StatusOK {
		t.Fatalf("创建应 200，实际 %d %v", code, body)
	}
	projID := int64(body["id"].(float64))
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM objectives WHERE project_id=$1`, projID)
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, projID)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projID)
	})
	// ② 列表：含创建的项目与聚合位（无任务 ⇒ running=0 blocked=0）。
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/projects", nil)
	if code != http.StatusOK {
		t.Fatalf("列表应 200，实际 %d", code)
	}
	projects := body["projects"].([]any)
	var found map[string]any
	for _, raw := range projects {
		p := raw.(map[string]any)
		if int64(p["id"].(float64)) == projID {
			found = p
		}
	}
	if found == nil {
		t.Fatal("列表应包含新建项目")
	}
	stats := found["stats"].(map[string]any)
	if stats["running_tasks"].(float64) != 0 || stats["blocked_tasks"].(float64) != 0 {
		t.Fatalf("无任务项目聚合应为 0: %v", stats)
	}
	// ③ 改名 + 改状态；非法状态拒绝。
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/projects/"+formatID(projID),
		map[string]any{"name": "J-02 项目（改名）", "status": "paused"})
	if code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d", code)
	}
	p, err := pg.GetPersonalProject(projID)
	if err != nil || p == nil || p.Status != "paused" || p.Name != "J-02 项目（改名）" {
		t.Fatalf("PATCH 未生效: %+v %v", p, err)
	}
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/projects/"+formatID(projID),
		map[string]any{"status": "退休"})
	if code != http.StatusBadRequest {
		t.Fatalf("非法状态应 400，实际 %d", code)
	}
	// ④ 空名改名拒绝；不存在 404。
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/projects/"+formatID(projID),
		map[string]any{"name": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("空名改名应 400，实际 %d", code)
	}
	code, _ = personalDo(t, s, http.MethodGet, "/api/personal/projects/99999999", nil)
	if code != http.StatusNotFound {
		t.Fatalf("不存在项目应 404，实际 %d", code)
	}
}

// TestPersonalObjectivesAPIMetGate 目标端点全链路：criterion 必填门 → met 判定
// （无活任务拒绝 → 目标未全达成拒绝 → 全达成放行 + 审计恰一行）→ task_id 联动。
func TestPersonalObjectivesAPIMetGate(t *testing.T) {
	s, pg := taskHallTestServer(t)
	projID, err := pg.CreatePersonalProject("J-02 判定项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM events WHERE project_id=$1`, projID)
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, projID)
		_, _ = pg.Exec(`DELETE FROM objectives WHERE project_id=$1`, projID)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projID)
	})
	// ① criterion 为空建目标 → 400（验收口径）。
	code, _ := personalDo(t, s, http.MethodPost, "/api/personal/objectives",
		map[string]any{"project_id": projID, "title": "拿到域控", "criterion": ""})
	if code != http.StatusBadRequest {
		t.Fatalf("criterion 为空应 400，实际 %d", code)
	}
	code, body := personalDo(t, s, http.MethodPost, "/api/personal/objectives",
		map[string]any{"project_id": projID, "title": "拿到域控", "criterion": "域控凭据落库且复测确认"})
	if code != http.StatusOK {
		t.Fatalf("建目标应 200，实际 %d %v", code, body)
	}
	objID := int64(body["id"].(float64))
	// ② 无活任务：evaluate 不满足，PATCH met 409。
	code, body = personalDo(t, s, http.MethodPost, "/api/personal/objectives/"+formatID(objID)+"/evaluate", nil)
	if code != http.StatusOK || body["satisfied"] != false {
		t.Fatalf("无活任务 evaluate 应 satisfied=false: %d %v", code, body)
	}
	code, body = personalDo(t, s, http.MethodPatch, "/api/personal/objectives/"+formatID(objID),
		map[string]any{"status": "met"})
	if code != http.StatusConflict {
		t.Fatalf("无活任务标 met 应 409，实际 %d %v", code, body)
	}
	// ③ 委派一条活任务、目标 open：仍未满足（goals_met=0/1）。
	task, err := pg.CreateTask("J-02 证据任务", "拿下域控", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	if _, err := pg.CreateDelegation(&projID, &task.ID, nil); err != nil {
		t.Fatal(err)
	}
	goalID, err := pg.Exploration(task.ExplorationID).AddGoal(map[string]any{"text": "拿到域控"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	code, body = personalDo(t, s, http.MethodPatch, "/api/personal/objectives/"+formatID(objID),
		map[string]any{"status": "met"})
	if code != http.StatusConflict {
		t.Fatalf("目标未达成标 met 应 409，实际 %d %v", code, body)
	}
	// ④ 目标全 met：evaluate 放行，PATCH met 成功 + 审计恰一行。
	evidence, err := pg.Exploration(task.ExplorationID).OriginFactID()
	if err != nil || evidence <= 0 {
		evidence = goalID // 无 origin fact 时用 goal 自身 id（evidence 只进 payload）
	}
	if err := pg.Exploration(task.ExplorationID).MarkGoalMet(goalID, evidence, "复现已录证据"); err != nil {
		t.Fatal(err)
	}
	code, body = personalDo(t, s, http.MethodPost, "/api/personal/objectives/"+formatID(objID)+"/evaluate", nil)
	if code != http.StatusOK || body["satisfied"] != true {
		t.Fatalf("全达成 evaluate 应 satisfied=true: %d %v", code, body)
	}
	code, _ = personalDo(t, s, http.MethodPatch, "/api/personal/objectives/"+formatID(objID),
		map[string]any{"status": "met"})
	if code != http.StatusOK {
		t.Fatalf("全达成标 met 应 200，实际 %d", code)
	}
	var hits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='personal_objective'
		AND action='objective_met' AND source='personal'`).Scan(&hits); err != nil || hits != 1 {
		t.Fatalf("objective_met 审计应恰一行: %d %v", hits, err)
	}
	// ⑤ 列表状态过滤 + 任务联动读取（任务 → 委派 → 项目 → 目标）。
	code, body = personalDo(t, s, http.MethodGet,
		"/api/personal/objectives?project_id="+formatID(projID)+"&status=met", nil)
	if code != http.StatusOK {
		t.Fatalf("过滤列表应 200，实际 %d", code)
	}
	if objs := body["objectives"].([]any); len(objs) != 1 {
		t.Fatalf("status=met 过滤应恰 1 条: %v", body)
	}
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/objectives?task_id="+formatID(task.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("task_id 联动应 200，实际 %d", code)
	}
	if objs := body["objectives"].([]any); len(objs) != 1 {
		t.Fatalf("task_id 联动应恰 1 条: %v", body)
	}
	// ⑥ 项目详情：任务摘要 goals_met/goals_total 与判定一致。
	code, body = personalDo(t, s, http.MethodGet, "/api/personal/projects/"+formatID(projID), nil)
	if code != http.StatusOK {
		t.Fatalf("详情应 200，实际 %d", code)
	}
	tasks := body["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("详情应含 1 条任务摘要: %v", body)
	}
	sum := tasks[0].(map[string]any)
	if sum["goals_met"].(float64) != 1 || sum["goals_total"].(float64) != 1 {
		t.Fatalf("任务摘要 goals 计数应 1/1: %v", sum)
	}
}

// formatID 把 int64 id 格式化成路径段（测试内统一入口）。
func formatID(id int64) string {
	return strconv.FormatInt(id, 10)
}
