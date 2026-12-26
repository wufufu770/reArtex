package server

// METRICS-PCTL-SCAN-1：percentile_cont 返回 float64，需 round(...)::bigint 后再 Scan 进 int64。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLLMStatsFractionalPercentile(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	// 两条不同延迟 ⇒ percentile_cont 产出 .5 小数（如 100.5），旧实现 Scan 进 int64 会 500。
	for _, ms := range []int{100, 101} {
		if _, err := m.pg.Exec(`INSERT INTO llm_usage(ts, model, latency_ms, input_tokens, output_tokens, status)
			VALUES (now(), 'pctl-test', $1, 10, 5, 'ok')`, ms); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM llm_usage WHERE model='pctl-test'`) })

	rec := httptest.NewRecorder()
	s.llmStats(rec, httptest.NewRequest(http.MethodGet, "/api/llm/records/stats", nil))
	if rec.Code != 200 {
		t.Fatalf("分数分位延迟应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "latency_p50_ms") {
		t.Fatalf("响应缺 p50: %s", rec.Body.String())
	}
}
