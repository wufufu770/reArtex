package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

// L-01：decision_kind 三档词表校验——空与三值接受，非法值拒绝。
func TestInterceptFilterParamsAcceptsDecisionKind(t *testing.T) {
	for _, kind := range []string{"", "human", "auto", "ai"} {
		if _, err := interceptFilterParams(url.Values{"decision_kind": {kind}}); err != nil {
			t.Errorf("decision_kind=%q 应被接受，却报错：%v", kind, err)
		}
	}
	if _, err := interceptFilterParams(url.Values{"decision_kind": {"bogus"}}); err == nil {
		t.Error("非法 decision_kind 应被拒绝")
	}
}

// 真路由表端到端：三条路径各产一档（人工批准/超时策略/模型兜底），三档筛选
// 各能筛出对应记录；ai 档与 model 细分叠加有结果；非法档位 400。
func TestInterceptDecisionKindHTTP(t *testing.T) {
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
	s := &Server{m: m, jwtKey: []byte("decision-kind-test-key")}
	h := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	scope := "decision-kind-http"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, scope) })
	rule, err := d.CreateInterceptRule("kind http fixture", "tool_name", "string", "Bash", "deny", "fixture", 1, true, false, 0, "deny", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_rules WHERE id=$1`, rule.ID) })

	// 人工批准一档。
	idHuman, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批", &db.InterceptAudit{RuleName: "kind http fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idHuman, "allowed", "allow", "人工允许执行"); err != nil || !ok {
		t.Fatalf("human resolve: ok=%v err=%v", ok, err)
	}
	// 超时策略一档。
	idTimeout, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批", &db.InterceptAudit{RuleName: "kind http fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idTimeout, "timeout", "deny", "审批超时，按超时策略处理"); err != nil || !ok {
		t.Fatalf("timeout resolve: ok=%v err=%v", ok, err)
	}
	// 模型兜底一档（[模型] 前缀 → ai）。
	if _, err := d.CreateDecidedIntercept(0, 0, scope, "worker", "Bash", []byte(`{}`), "allowed", "[模型] 可以执行"); err != nil {
		t.Fatal(err)
	}

	do := func(path string, auth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if auth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	var body struct {
		Items []db.InterceptApprovalRow `json:"items"`
		Total int                       `json:"total"`
	}
	for _, base := range []string{"/api/intercept/history", "/api/intercept/task/" + scope} {
		// 无 token 一律 401。
		if rec := do(base+"?decision_kind=human", false); rec.Code != 401 {
			t.Fatalf("unprotected list: %d", rec.Code)
		}
		// 非法档位 400（卡面验收）。
		for _, query := range []string{"?decision_kind=bogus", "?decision_kind=HUMAN", "?decision_kind=ai&decision_source=bad"} {
			if rec := do(base+query, true); rec.Code != 400 {
				t.Fatalf("invalid kind filter %s: %d %s", query, rec.Code, rec.Body.String())
			}
		}
		// 三档筛选各归其位（卡面验收：三条路径各能筛出对应记录）。
		for kind, want := range map[string]int{"human": 1, "auto": 1, "ai": 1} {
			rec := do(base+"?decision_kind="+kind, true)
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
				t.Fatalf("kind=%s: %d %s", kind, rec.Code, rec.Body.String())
			}
			if body.Total != want || len(body.Items) != want {
				t.Fatalf("kind=%s total=%d want=%d", kind, body.Total, want)
			}
			for _, r := range body.Items {
				if r.DecisionKind != kind {
					t.Fatalf("kind=%s got row kind=%q", kind, r.DecisionKind)
				}
			}
		}
		// 叠加过滤有结果（卡面验收：?decision_kind=ai&decision_source=model）。
		rec := do(base+"?decision_kind=ai&decision_source=model", true)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Total != 1 {
			t.Fatalf("stacked filter: %d %s", rec.Code, rec.Body.String())
		}
		if len(body.Items) == 1 && (body.Items[0].DecisionKind != "ai" || body.Items[0].DecisionSource != "model") {
			t.Fatalf("stacked item mismatched: %+v", body.Items[0])
		}
		// 档位+状态叠加：human 且 allowed 命中人工行，human 且 timeout 为空。
		rec = do(base+"?decision_kind=human&status=allowed", true)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Total != 1 {
			t.Fatalf("human+allowed: %d %s", rec.Code, rec.Body.String())
		}
		rec = do(base+"?decision_kind=human&status=timeout", true)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Total != 0 {
			t.Fatalf("human+timeout: %d %s", rec.Code, rec.Body.String())
		}
	}
}
