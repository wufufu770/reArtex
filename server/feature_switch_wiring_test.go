package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// setExpansionFeatureSwitchForTest 设置分功能开关并刷新 db 进程内缓存。
// cleanup 先于 t.Setenv 注册，按 LIFO 在环境还原之后再刷新缓存，避免测试值残留。
func setExpansionFeatureSwitchForTest(t *testing.T, feature, value string) {
	t.Helper()
	t.Cleanup(db.RefreshFeatureSwitches)
	t.Setenv("ARTEX_FEATURE_"+strings.ToUpper(feature)+"_ENABLED", value)
	db.RefreshFeatureSwitches()
}

// 卡1/P1-20：peak_search 开关显式 false 时三条 HTTP 路由全部拒绝并落拒绝审计；
// 开关为 true 时回归既有闸门（不再出现 feature_disabled）。
func TestCard1PeakSearchFeatureSwitchGate(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN"))
	if dsn == "" {
		t.Fatal("ARTEX_PG_DSN 未设置：卡1 peak_search 开关测试需要真实审计链")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	s := &Server{m: &Manager{pg: pg}}
	mux := http.NewServeMux()
	s.registerPeakSearchRoutes(mux)

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/peak-search/search", `{"query":"q","task_id":1}`},
		{http.MethodGet, "/api/peak-search/proposals", ""},
		{http.MethodPost, "/api/peak-search/proposals/1/decide", `{"decision":"approve"}`},
	}

	setExpansionFeatureSwitchForTest(t, "peak_search", "false")
	for _, rt := range routes {
		r := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		r.Header.Set(peakSearchUIHeader, "1")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "feature_disabled:peak_search") {
			t.Fatalf("peak_search=false 时 %s %s 必须 403 feature_disabled: got=%d body=%s",
				rt.method, rt.path, w.Code, w.Body.String())
		}
	}
	// 拒绝路径必须仍写审计（fail-closed 不变成无痕拒绝）。
	var found int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='peak_search' AND action='gate_denied'`).Scan(&found); err != nil {
		t.Fatal(err)
	}
	if found < len(routes) {
		t.Fatalf("peak_search=false 拒绝审计缺失: got=%d want>=%d", found, len(routes))
	}

	setExpansionFeatureSwitchForTest(t, "peak_search", "true")
	r := httptest.NewRequest(http.MethodPost, "/api/peak-search/search", strings.NewReader(`{"query":"q","task_id":1}`))
	r.Header.Set(peakSearchUIHeader, "1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "feature_disabled:peak_search") {
		t.Fatalf("peak_search=true 不应再因功能开关拒绝: got=%d body=%s", w.Code, w.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
}

// 卡1/P1-20：validation_worker 双开关 AND——任一 false 即不启动 worker。
func TestCard1ValidationWorkerFeatureSwitchAnd(t *testing.T) {
	// cleanup 先注册，保证 t.Setenv 还原 ARTEX_VALIDATION_WORKER_ENABLED 后再恢复启动快照。
	t.Cleanup(func() { _ = db.InitValidationWorkerSwitch(nil) })

	setExpansionFeatureSwitchForTest(t, "validation_worker", "false")
	_ = db.InitValidationWorkerSwitch(nil)
	if validationWorkerStartEnabled() {
		t.Fatal("ARTEX_FEATURE_VALIDATION_WORKER_ENABLED=false 时 worker 不得启动")
	}
	setExpansionFeatureSwitchForTest(t, "validation_worker", "true")
	if !validationWorkerStartEnabled() {
		t.Fatal("双开关均为 true 时 worker 应启动")
	}
	t.Setenv("ARTEX_VALIDATION_WORKER_ENABLED", "false")
	_ = db.InitValidationWorkerSwitch(nil)
	if validationWorkerStartEnabled() {
		t.Fatal("ARTEX_VALIDATION_WORKER_ENABLED=false 时 worker 不得启动")
	}
}
