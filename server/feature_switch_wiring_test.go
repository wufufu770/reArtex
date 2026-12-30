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

// resetFeatureSwitchesForTest 在每个用例开头只调用一次：注册单个 cleanup，
// 恢复所有已知功能开关的 env 后再刷新 db 进程内缓存。多次切换开关时不再
// 交错注册 t.Setenv/Refresh（LIFO 会把 Refresh 落在 env 还原之前，污染后续用例）。
func resetFeatureSwitchesForTest(t *testing.T) {
	t.Helper()
	prev := make(map[string]*string, len(db.KnownExpansionFeatures))
	for _, f := range db.KnownExpansionFeatures {
		key := db.FeatureSwitchEnvPrefix + strings.ToUpper(f) + db.FeatureSwitchEnvSuffix
		if raw, ok := os.LookupEnv(key); ok {
			v := raw
			prev[key] = &v
		} else {
			prev[key] = nil
		}
	}
	t.Cleanup(func() {
		for key, v := range prev {
			if v == nil {
				_ = os.Unsetenv(key)
			} else {
				_ = os.Setenv(key, *v)
			}
		}
		db.RefreshFeatureSwitches()
	})
}

// setExpansionFeatureSwitchForTest 设置分功能开关并刷新缓存；调用前须先
// resetFeatureSwitchesForTest(t) 以登记唯一的还原 cleanup。
func setExpansionFeatureSwitchForTest(t *testing.T, feature, value string) {
	t.Helper()
	key := db.FeatureSwitchEnvPrefix + strings.ToUpper(feature) + db.FeatureSwitchEnvSuffix
	if err := os.Setenv(key, value); err != nil {
		t.Fatal(err)
	}
	db.RefreshFeatureSwitches()
}

// 卡1/P1-20：peak_search 开关显式 false 时三条 HTTP 路由全部拒绝并落拒绝审计；
// 开关为 true 时回归既有闸门（不再出现 feature_disabled）。
func TestCard1PeakSearchFeatureSwitchGate(t *testing.T) {
	// 先于 resetFeatureSwitchesForTest 注册 ⇒ LIFO 下在 env 还原+Refresh 之后执行。
	t.Cleanup(func() {
		if !db.FeatureEnabled("peak_search") {
			t.Error("卡1 测试结束后 peak_search 功能开关缓存未恢复为默认 true")
		}
	})
	resetFeatureSwitchesForTest(t)
	// db.DSN() 优先取启动期缓存（其他用例可能已 os.Unsetenv ARTEX_PG_DSN）。
	dsn, _, dsnErr := db.DSN()
	if dsnErr != nil || strings.TrimSpace(dsn) == "" {
		dsn = strings.TrimSpace(os.Getenv("ARTEX_PG_DSN"))
	}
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

	// 审计链 append-only，不能用全表 count 断言（其他用例的 gate_denied 单调累积会
	// 造成假绿）；用本用例执行前后的增量断言。
	const deniedAuditSQL = `SELECT count(*) FROM audit_events WHERE tool_name='peak_search' AND action='gate_denied'`
	var before int
	if err := pg.QueryRow(deniedAuditSQL).Scan(&before); err != nil {
		t.Fatal(err)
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
	// 拒绝路径必须仍写审计（fail-closed 不变成无痕拒绝）：仅看本用例的增量。
	var after int
	if err := pg.QueryRow(deniedAuditSQL).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if delta := after - before; delta < len(routes) {
		t.Fatalf("peak_search=false 拒绝审计缺失: 增量=%d want>=%d (before=%d after=%d)", delta, len(routes), before, after)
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
	resetFeatureSwitchesForTest(t)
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
