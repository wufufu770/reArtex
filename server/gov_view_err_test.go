package server

// GOV-VIEW-ERR-1：治理视图 SoD 裁决/改判/事件查询失败必须 500，不得渲染成「暂无」。

import (
	"database/sql"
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
