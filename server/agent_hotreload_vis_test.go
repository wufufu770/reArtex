package server

// AGENT-HOTRELOAD-VIS-1：agent 配置已入库但 live 热重建失败时，
// 响应必须带 reload_error，不得静默返回 ok:true。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

func TestAgentConfigSurfacesHotReloadFailure(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	s.llmOn = true
	s.llmCfg = agent.Config{} // 空配置 ⇒ NewProvider 失败
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPut, "/api/agents/planner/config",
		bytes.NewReader([]byte(`{"max_turns":9}`)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("配置已入库应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] != true {
		t.Fatalf("应保留 ok=true（DB 已写入）: %v", out)
	}
	msg, _ := out["reload_error"].(string)
	if msg == "" {
		t.Fatalf("热重载失败必须显式暴露 reload_error: %v", out)
	}
}
