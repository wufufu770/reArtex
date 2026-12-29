package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// 红断言：小程序 token 工具强制按 RunInfo.TaskID 归属，杜绝跨任务明文凭据读/写/枚举；
// REST 删除必须声明 task_id 并按 (id, task_id) 条件删除。
func TestMpTokenToolsEnforceTaskOwnership(t *testing.T) {
	s, pg := taskHallTestServer(t)
	taskA := taskHallCreateTask(t, pg, "mp-scope-a")
	taskB := taskHallCreateTask(t, pg, "mp-scope-b")
	ctxA := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskA.ID}), "worker")
	ctxB := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskB.ID}), "worker")

	save, _ := json.Marshal(map[string]any{
		"task_id": taskA.ID, "app_id": "wxscope", "label": "admin", "value": "secret-value",
	})
	if r, err := s.toolMpTokenSave().Call(ctxA, save, nil); err != nil || r.IsError {
		t.Fatalf("task A 保存自身 token 应通过: err=%v res=%s", err, r.Flatten())
	}
	tokens, err := pg.ListMiniprogramTokens(taskA.ID, "wxscope")
	if err != nil || len(tokens) != 1 {
		t.Fatalf("应落一条 token: n=%d err=%v", len(tokens), err)
	}
	id := tokens[0].ID

	// 跨任务保存 / 枚举 / reveal 一律拒绝。
	crossSave, _ := json.Marshal(map[string]any{
		"task_id": taskA.ID, "app_id": "wxscope", "label": "admin", "value": "poison",
	})
	if r, err := s.toolMpTokenSave().Call(ctxB, crossSave, nil); err != nil || !r.IsError {
		t.Fatalf("跨任务保存必须拒绝: err=%v res=%s", err, r.Flatten())
	}
	crossList, _ := json.Marshal(map[string]any{"task_id": taskA.ID})
	if r, err := s.toolMpTokenList().Call(ctxB, crossList, nil); err != nil || !r.IsError {
		t.Fatalf("跨任务枚举必须拒绝: err=%v res=%s", err, r.Flatten())
	}
	reveal, _ := json.Marshal(map[string]any{"id": id, "reveal": true})
	if r, err := s.toolMpTokenGet().Call(ctxB, reveal, nil); err != nil || !r.IsError {
		t.Fatalf("跨任务明文读取必须拒绝: err=%v res=%s", err, r.Flatten())
	}
	// 同任务 reveal 应通过且不泄露给 B。
	if r, err := s.toolMpTokenGet().Call(ctxA, reveal, nil); err != nil || r.IsError || !strings.Contains(r.Flatten(), "secret-value") {
		t.Fatalf("同任务明文读取应通过: err=%v res=%s", err, r.Flatten())
	}
	// REST 删除缺 task_id 或任务错配不得删除。
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/miniprogram/tokens/{id}", s.mpTokenDeleteHandler)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/miniprogram/tokens/"+itoa(id), nil))
	if rec.Code != 400 {
		t.Fatalf("缺 task_id 的删除应 400: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/miniprogram/tokens/"+itoa(id)+"?task_id="+strconv.FormatInt(taskB.ID, 10), nil))
	if rec.Code != 200 {
		t.Fatalf("错配 task_id 的删除自身返回 %d（不得删行）", rec.Code)
	}
	if _, err := pg.MiniprogramTokenMeta(id); err != nil {
		t.Fatalf("错配删除不得删掉他任务 token: %v", err)
	}
}
