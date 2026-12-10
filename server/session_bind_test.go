package server

// 上下文绑定面（0.17.84）的验收用例：会话↔任务绑定的可管理性（bind/unbind/换绑）
// 与任务身份注入的第二级回落（conv → conversations.session_id → sessions.task_id）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestSessionTaskBindUnbindRebind 钉绑定生命周期：绑定成功（首个为准）→ 换绑被拒
// → 解绑幂等 → 换绑成功；会话不存在报错。
func TestSessionTaskBindUnbindRebind(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	pg := m.pg

	sid, err := pg.CreateSession(&db.Session{Name: fmt.Sprintf("绑定-%d", tmpSuffix()), Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteSession(sid) })

	tk1, err := m.CreateTaskWithOptions("绑定任务一", "目标一", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务一失败: %v", err)
	}
	task1, _ := strconvParseTaskID(tk1.ID)
	t.Cleanup(func() { _ = pg.DeleteTask(task1) })
	tk2, err := m.CreateTaskWithOptions("绑定任务二", "目标二", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务二失败: %v", err)
	}
	task2, _ := strconvParseTaskID(tk2.ID)
	t.Cleanup(func() { _ = pg.DeleteTask(task2) })

	if ok, err := pg.BindSessionTask(sid, task1); err != nil || !ok {
		t.Fatalf("绑定任务一应成功: ok=%v err=%v", ok, err)
	}
	// 首个为准：换绑被拒（解绑前不得换马）。
	if ok, _ := pg.BindSessionTask(sid, task2); ok {
		t.Fatalf("已绑任务一，换绑任务二应被拒（首个为准）")
	}
	// 解绑幂等：连解两次都成功。
	if err := pg.UnbindSessionTask(sid); err != nil {
		t.Fatalf("解绑失败: %v", err)
	}
	if err := pg.UnbindSessionTask(sid); err != nil {
		t.Fatalf("重复解绑应幂等: %v", err)
	}
	// 解绑后换绑成功（「首个为准」只管绑定期间不换马）。
	if ok, err := pg.BindSessionTask(sid, task2); err != nil || !ok {
		t.Fatalf("解绑后换绑应成功: ok=%v err=%v", ok, err)
	}
	if got, ok, err := pg.SessionTaskID(sid); err != nil || !ok || got != task2 {
		t.Fatalf("换绑后主绑定应为任务二: got=%d ok=%v err=%v", got, ok, err)
	}
	// 会话不存在：解绑报错。
	if err := pg.UnbindSessionTask(999999999); err == nil {
		t.Fatalf("不存在的会话解绑应报错")
	}
}

// TestSessionBoundTaskForConversation 钉身份注入的第二级回落查询：
// conv → conversations.session_id → sessions.task_id 链（总控/群聊会话绑了任务但
// 唤醒 turn 拿不到任务身份的「缺少任务上下文」缺口即此链断头）。
func TestSessionBoundTaskForConversation(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	pg := m.pg

	sid, err := pg.CreateSession(&db.Session{Name: fmt.Sprintf("回落-%d", tmpSuffix()), Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteSession(sid) })
	tk, err := m.CreateTaskWithOptions("回落任务", "回落目标", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	taskID, _ := strconvParseTaskID(tk.ID)
	t.Cleanup(func() { _ = pg.DeleteTask(taskID) })
	if ok, err := pg.BindSessionTask(sid, taskID); err != nil || !ok {
		t.Fatalf("绑定失败: ok=%v err=%v", ok, err)
	}

	// 会话绑定的任务：建一个 conversation 并挂到会话上（conversations.session_id）。
	var convID int64
	if err := pg.QueryRow(
		`INSERT INTO conversations (agent_key, title, session_id) VALUES ('pentest', $1, $2) RETURNING id`,
		fmt.Sprintf("回落对话-%d", tmpSuffix()), sid,
	).Scan(&convID); err != nil {
		t.Fatalf("建对话失败: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, convID) })

	gotTask, gotExp, ok := s.sessionBoundTaskForConversation(convID)
	if !ok || gotTask != taskID {
		t.Fatalf("应经会话绑定反查到任务 %d: got=%d ok=%v", taskID, gotTask, ok)
	}
	if gotExp <= 0 {
		t.Fatalf("应回填 exploration id: got=%d", gotExp)
	}
	// 无绑定会话（session_id 为空的独立聊天）查不到 ⇒ ok=false。
	var bareConvID int64
	if err := pg.QueryRow(
		`INSERT INTO conversations (agent_key, title) VALUES ('pentest', $1) RETURNING id`,
		fmt.Sprintf("独立对话-%d", tmpSuffix()),
	).Scan(&bareConvID); err != nil {
		t.Fatalf("建独立对话失败: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, bareConvID) })
	if _, _, ok := s.sessionBoundTaskForConversation(bareConvID); ok {
		t.Fatalf("无绑定对话不应反查到任务")
	}
}

// TestSessionPatchBindUnbindHTTP 钉 PATCH 会话的任务绑定面（HTTP 冒烟同款夹具）：
// bind_task 绑定；已绑换绑 409（首个为准）；unbind_task 解绑后换绑成功。
func TestSessionPatchBindUnbindHTTP(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	mux := http.NewServeMux()
	s.RegisterSessionRoutes(mux)
	h := cors(s.requireAuth(mux))

	name := "绑定HTTP-" + strconv.FormatInt(tmpSuffix(), 10)
	code, body := tmpDo(t, h, tok, "POST", "/api/sessions", map[string]any{"name": name})
	if code != 201 {
		t.Fatalf("建会话失败: %d %s", code, body)
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("解析会话响应失败: %v (%s)", err, body)
	}

	tk1, err := m.CreateTaskWithOptions("HTTP任务一", "目标一", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务一失败: %v", err)
	}
	task1, _ := strconvParseTaskID(tk1.ID)
	t.Cleanup(func() { _ = m.pg.DeleteTask(task1) })
	tk2, err := m.CreateTaskWithOptions("HTTP任务二", "目标二", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务二失败: %v", err)
	}
	task2, _ := strconvParseTaskID(tk2.ID)
	t.Cleanup(func() { _ = m.pg.DeleteTask(task2) })

	path := "/api/sessions/" + strconv.FormatInt(created.ID, 10)
	if code, body := tmpDo(t, h, tok, "PATCH", path, map[string]any{"bind_task": task1}); code != 200 {
		t.Fatalf("绑定任务应 200: %d %s", code, body)
	}
	// 首个为准：直接换绑 409。
	if code, body := tmpDo(t, h, tok, "PATCH", path, map[string]any{"bind_task": task2}); code != 409 {
		t.Fatalf("已绑换绑应 409: %d %s", code, body)
	}
	// 解绑 + 换绑成功。
	if code, body := tmpDo(t, h, tok, "PATCH", path, map[string]any{"unbind_task": true}); code != 200 {
		t.Fatalf("解绑应 200: %d %s", code, body)
	}
	if code, body := tmpDo(t, h, tok, "PATCH", path, map[string]any{"bind_task": task2}); code != 200 {
		t.Fatalf("解绑后换绑应 200: %d %s", code, body)
	}
}
