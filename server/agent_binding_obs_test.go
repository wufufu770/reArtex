package server

// AGENT-BINDING-OBS-1：/api/agents 返回 binding_counts_error 字段显式暴露绑定
// 计数降级，不再把查询失败静默伪装成全 0。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAgentsListExposesBindingCountsErrorField(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("/api/agents 应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["binding_counts_error"]; !ok {
		t.Fatalf("响应缺 binding_counts_error 可见性字段: %s", rec.Body.String())
	}
	if out["binding_counts_error"] != "" {
		t.Fatalf("正常测试库不应有绑定计数降级错误: %v", out["binding_counts_error"])
	}
}
