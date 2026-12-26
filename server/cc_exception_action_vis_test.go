package server

// CC-EXCEPTION-ACTION-VIS-1：异常已结算但自动动作失败时回执必须如实带 action_error。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestControlCenterExceptionActionFailureVisible(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	task, err := m.CreateTask("cc-exception-vis", "测试异常动作失败回执", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	eid, err := m.pg.RaiseException(task.ExpID, db.ExceptionEnvFailure, json.RawMessage(`{"detail":"x"}`), "system")
	if err != nil {
		t.Fatal(err)
	}
	// 让自动执行面不可用（PG 未装配），模拟动作失败。
	prev := sharedExceptionCenter
	_ = s.exceptionCenter() // 先让包级 sync.Once 完成，避免随后覆盖测试桩
	stub := &ExceptionCenter{}
	sharedExceptionCenter = stub
	defer func() { sharedExceptionCenter = prev }()
	if got := s.exceptionCenter(); got != stub {
		t.Fatalf("exceptionCenter 未使用 test stub（got %p want %p）", got, stub)
	}

	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/control-center/tasks/" + task.ID + "/exceptions/" + strconv.FormatInt(eid, 10) + "/resolve"
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{"action":"pause_task"}`)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("异常已结算应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var out ccExceptionResolveReceipt
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ActionError == "" {
		t.Fatalf("动作失败必须回显 action_error，不得谎报成功: %s", rec.Body.String())
	}

	// Tier≤2 但不在旧三分支 switch 内的动作（switch_model）同样不得谎报成功。
	eid2, err := m.pg.RaiseException(task.ExpID, db.ExceptionEnvFailure, json.RawMessage(`{"detail":"y"}`), "system")
	if err != nil {
		t.Fatal(err)
	}
	path2 := "/api/control-center/tasks/" + task.ID + "/exceptions/" + strconv.FormatInt(eid2, 10) + "/resolve"
	r2 := httptest.NewRequest(http.MethodPost, path2, bytes.NewReader([]byte(`{"action":"switch_model"}`)))
	r2.Header.Set("Content-Type", "application/json")
	r2.Header.Set("Authorization", "Bearer "+tok)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, r2)
	var out2 ccExceptionResolveReceipt
	if err := json.Unmarshal(rec2.Body.Bytes(), &out2); err != nil {
		t.Fatal(err)
	}
	if out2.ActionError == "" {
		t.Fatalf("Tier≤2 未装配动作 switch_model 必须回显 action_error: %s", rec2.Body.String())
	}
}
