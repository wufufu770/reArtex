package server

// ASK-TIMEOUT-CONFIRM-STALE-1：清空/改 deny 后不得保留陈旧 allow 确认位。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAskTimeoutAllowConfirmedClearedWhenNoAllowRemains(t *testing.T) {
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
	put := func(body string) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/intercept/judge", bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatalf("PUT 期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Code
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM settings WHERE key LIKE 'intercept_ask_timeout%' OR key='llm_judge_enabled' OR key='llm_judge_ask_timeout_action'`)
	})

	put(`{"ask_timeout_config":{"sources":{"merged_gate":{"seconds":60,"action":"allow"}},"allow_confirmed":true}}`)
	if !m.pg.GetBool(askTimeoutAllowConfirmedSetting, false) {
		t.Fatal("显式确认后确认位应为 1")
	}
	// 恢复继承（clear）且不带 allow_confirmed：已无任何 allow 档 ⇒ 陈旧确认位必须清掉。
	put(`{"ask_timeout_config":{"sources":{"merged_gate":{"clear":true}}}}`)
	if m.pg.GetBool(askTimeoutAllowConfirmedSetting, false) {
		t.Fatal("已无 allow 档时陈旧确认位必须清空，否则下次启用 allow 会绕过显式确认")
	}

	// 若全局档仍为 allow，则清 merged_gate 不应误清确认位。
	put(`{"ask_timeout_config":{"global":{"seconds":60,"action":"allow"},"allow_confirmed":true}}`)
	put(`{"ask_timeout_config":{"sources":{"merged_gate":{"clear":true}}}}`)
	if !m.pg.GetBool(askTimeoutAllowConfirmedSetting, false) {
		t.Fatal("全局档仍 allow 时不得误清确认位")
	}

	// 判官启用（SetBool 落库 "true"）+ judge ask allow：清某个超时档不得误清确认位。
	put(`{"ask_timeout_config":{"global":{"clear":true},"allow_confirmed":true}}`)
	if err := m.pg.SetBool("llm_judge_enabled", true); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetSetting("llm_judge_ask_timeout_action", "allow"); err != nil {
		t.Fatal(err)
	}
	put(`{"ask_timeout_config":{"sources":{"merged_gate":{"clear":true}}}}`)
	if !m.pg.GetBool(askTimeoutAllowConfirmedSetting, false) {
		t.Fatal("判官 ask allow 已启用（llm_judge_enabled=true）时不得误清确认位")
	}
}
