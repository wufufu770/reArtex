package server

// GOV-VIEW-ERR-1：治理视图 SoD 裁决/改判/事件查询失败必须 500，不得渲染成「暂无」。

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestTaskGovernanceErrorsPropagate(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	s := &Server{m: &Manager{pg: &db.DB{DB: raw}}}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/tasks/1/governance", nil)
	r.SetPathValue("id", "1")
	s.taskGovernance(rec, r)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "读取 SoD 裁决失败") {
		t.Fatalf("裁决读失败应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// 真实库回归：0.18.178 曾因 SQL 仍引用不存在的 note 列导致所有任务治理视图 500。
func TestTaskGovernanceSucceedsOnHealthyDB(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	task, err := m.CreateTask("gov-view-healthy", "治理视图列名回归", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/tasks/"+task.ID+"/governance", bytes.NewReader(nil))
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("正常库治理视图应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["decisions"]; !ok {
		t.Fatalf("缺 decisions 字段: %s", rec.Body.String())
	}
}
