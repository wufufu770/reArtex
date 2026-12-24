package server

// SOD-FEED-ERR-1：SoD 大屏安全计数不得吞错成 0（Tier-0 例外，A-16）。

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestSodFeedStatsNeverSwallowErrors(t *testing.T) {
	b, err := os.ReadFile("sod_feed.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "统计 SoD 指标失败") || strings.Count(src, `sodStat(item.key, item.q)`) != 1 {
		t.Fatal("6 条 SoD 指标必须走统一错误上抛入口")
	}
	for _, key := range []string{"auto_pass_1h", "auditor_deny_1h", "human_1h", "override_1h", "hard_deny_1h", "blocked_intents"} {
		if !strings.Contains(src, `{"`+key+`"`) {
			t.Fatalf("缺少指标 %s", key)
		}
	}

	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	s := &Server{m: &Manager{pg: &db.DB{DB: raw}}}
	rec := httptest.NewRecorder()
	s.sodFeed(rec, httptest.NewRequest(http.MethodGet, "/api/sod/feed", nil))
	if rec.Code != 500 {
		t.Fatalf("DB 不可用应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}
