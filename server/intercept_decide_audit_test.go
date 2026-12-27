package server

// FEISHU-APPROVAL-1（0.18.88）：/api/intercept/pending/{id}/decide 的裁决归因
// 必须落审计链（actor 由调用方传入；缺省记 web-ui），且裁决本身语义不变。
// 独立新测试文件，不改任何既有测试。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

func TestInterceptDecideWritesActorAudit(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("no test database configured")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	m := &Manager{pg: d, interceptor: intercept.New(d)}
	s := &Server{m: m, jwtKey: []byte("approval-actor-test-signing-key")}
	h := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}

	id, err := m.pg.CreateInterceptPending(0, 0, "approval-actor", "test", "Write", []byte(`{}`), "[模型] 确认", &db.InterceptAudit{InitialAction: "ask", UserMessage: "actor audit", ExecutionStatus: "not_started"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })

	const actor = "feishu:ou_actor_test"
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/intercept/pending/%d/decide", id),
		strings.NewReader(fmt.Sprintf(`{"decision":"denied","actor":%q}`, actor)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("decide: %d %s", rec.Code, rec.Body.String())
	}

	var gotActor, gotAction string
	if err := d.QueryRow(`SELECT actor, action FROM audit_events WHERE tool_name='intercept_decide' ORDER BY seq DESC LIMIT 1`).Scan(&gotActor, &gotAction); err != nil {
		t.Fatalf("read audit event: %v", err)
	}
	// 权威 actor 由已认证 JWT 派生，客户端自报仅落 payload.reported_actor。
	var payload string
	if err := d.QueryRow(`SELECT payload FROM audit_events WHERE tool_name='intercept_decide' ORDER BY seq DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatalf("read audit payload: %v", err)
	}
	if gotActor != "ARTEX" || gotAction != "denied" || !strings.Contains(payload, `"reported_actor":"`+actor+`"`) {
		t.Fatalf("audit mismatch: actor=%q action=%q payload=%q", gotActor, gotAction, payload)
	}

	// 缺省 actor（网页审批面不带）应记 web-ui。
	id2, err := m.pg.CreateInterceptPending(0, 0, "approval-actor", "test", "Write", []byte(`{}`), "[模型] 确认", &db.InterceptAudit{InitialAction: "ask", UserMessage: "actor default", ExecutionStatus: "not_started"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id2) })
	req2 := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/intercept/pending/%d/decide", id2), strings.NewReader(`{"decision":"allowed"}`))
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("decide2: %d %s", rec2.Code, rec2.Body.String())
	}
	if err := d.QueryRow(`SELECT actor FROM audit_events WHERE tool_name='intercept_decide' ORDER BY seq DESC LIMIT 1`).Scan(&gotActor); err != nil {
		t.Fatalf("read audit event 2: %v", err)
	}
	if gotActor != "ARTEX" {
		t.Fatalf("default actor = %q, want ARTEX", gotActor)
	}
}
