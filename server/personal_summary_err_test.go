package server

// PERSONAL-SUMMARY-ERR-1：个人任务摘要的三条计数 SQL 失败不得伪装成 0。

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestPersonalSummaryFailsLoudlyOnDBError(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	closed := &db.DB{DB: raw}
	if _, ok, err := personalSummaryRow(closed, 1); err == nil {
		t.Fatalf("DB 不可用时应报错，不得返回伪 0 摘要（ok=%v）", ok)
	}
	s := &Server{m: &Manager{pg: closed}}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/personal/summaries/1", nil)
	r.SetPathValue("task_id", "1")
	s.personalGetSummary(rec, r)
	if rec.Code != 500 {
		t.Fatalf("DB 不可用时应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}
