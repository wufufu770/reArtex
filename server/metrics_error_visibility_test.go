package server

// METRICS-ERR-VIS-1：度量 SQL 失败必须显式报错/标记降级，不得用 0 冒充真实值。

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func closedMetricDB(t *testing.T) *db.DB {
	t.Helper()
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	return &db.DB{DB: raw}
}

func TestLLMMetricsFailLoudlyWhenDBDown(t *testing.T) {
	s := &Server{m: &Manager{pg: closedMetricDB(t)}}
	rec := httptest.NewRecorder()
	s.llmStats(rec, httptest.NewRequest(http.MethodGet, "/api/llm/records/stats", nil))
	if rec.Code != 500 {
		t.Fatalf("DB 不可用时 /api/llm/records/stats 应 500（不能返回全 0），实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "LLM 用量聚合失败") {
		t.Fatalf("错误文案应点名聚合失败: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.loopMetrics(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/loop", nil))
	if rec.Code != 500 {
		t.Fatalf("DB 不可用时 /api/metrics/loop 应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSupervisionSnapshotMarksDegradedWhenDBDown(t *testing.T) {
	t.Setenv("ARTEX_PG_DSN", "")
	s := &Server{m: &Manager{pg: closedMetricDB(t)}}
	s.m.tasks = map[string]*Task{
		"9": {ID: "9", CategoryName: "test", Goal: "g", ExpID: 1, Store: &db.ExplorationStore{}},
	}
	snapshot := s.buildSupervisionSnapshot("9")
	if snapshot == "" {
		t.Fatal("快照不应为空")
	}
	if !strings.Contains(snapshot, "数据读取降级") || !strings.Contains(snapshot, "不是真实值") {
		t.Fatalf("监督快照必须显式标记降级，禁止把 DB 错误伪装成 0: %s", snapshot)
	}
}
