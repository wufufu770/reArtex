package server

// AUDIT-TOTAL-ERR-1：审计明细分页 total 读失败必须 500，不得返回 total:0 锁死分页。

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestAuditEventsTotalErrorReturns500(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	s := &Server{m: &Manager{pg: &db.DB{DB: raw}}}
	rec := httptest.NewRecorder()
	s.auditEvents(rec, httptest.NewRequest(http.MethodGet, "/api/audit/events?page=1&size=50", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "统计审计事件失败") {
		t.Fatalf("total 读失败应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}
