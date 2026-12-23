package server

// intercept_timeout_clamp_test.go：0.18.86「ask 超时写入面下界钳制」验收。
//
// 覆盖：
//   - normalizeAskTimeout：1..9 → 10；0 → 60（绝不能钳成 10）；300/900/901/5000
//     原样保留（既有 >900 行为不变）；
//   - PUT /api/intercept/judge：AskTimeoutSeconds 同口径（1..9→10、<=0→60、>=10 原样）；
//   - POST /api/intercept/rules：ask 规则 timeout_seconds=5 → 10（含 timeout_enabled
//     强制开启），0 → 60，300/allow 原样，非 ask 不碰；
//   - RunInterceptRuleCacheRefresh：未装配 / nil ctx / ctx 取消时都及时返回，不 panic。
//
// 走真实路由表 + 真 JWT（复用 askTimeoutConfigServer 夹具）；只读写 settings / rules，
// 不触碰任何 LLM。测试结束按快照恢复 llm_judge_* 设置并删除夹具规则。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

// TestNormalizeAskTimeoutClampsLowerBound 钉写入面钳制口径。
func TestNormalizeAskTimeoutClampsLowerBound(t *testing.T) {
	// 1..9 全部钳到 10。
	for secs := 1; secs <= 9; secs++ {
		req := interceptRuleReq{Action: "ask", TimeoutSeconds: secs}
		normalizeAskTimeout(&req)
		if req.TimeoutSeconds != askTimeoutMinSeconds {
			t.Fatalf("ask/%ds 应钳到 %d，得到 %d", secs, askTimeoutMinSeconds, req.TimeoutSeconds)
		}
		if !req.TimeoutEnabled {
			t.Fatalf("ask/%ds 的 timeout_enabled 必须为 true", secs)
		}
		if req.TimeoutAction != "deny" {
			t.Fatalf("ask/%ds 未配动作时应补 deny，得到 %q", secs, req.TimeoutAction)
		}
	}

	cases := []struct {
		name     string
		in       int
		wantSecs int
	}{
		{"0 仍是默认 60（不钳成 10）", 0, askRuleDefaultTimeoutSeconds},
		{"负值按默认 60", -1, askRuleDefaultTimeoutSeconds},
		{"10 原样", 10, 10},
		{"300 原样", 300, 300},
		{"900 原样", 900, 900},
		{"901 原样（本卡不改既有上界行为）", 901, 901},
		{"5000 原样（本卡不改既有上界行为）", 5000, 5000},
	}
	for _, tc := range cases {
		req := interceptRuleReq{Action: "ask", TimeoutSeconds: tc.in}
		normalizeAskTimeout(&req)
		if req.TimeoutSeconds != tc.wantSecs {
			t.Fatalf("%s：期望 %d，得到 %d", tc.name, tc.wantSecs, req.TimeoutSeconds)
		}
	}
}

var judgeSettingsKeys = []string{
	"llm_judge_enabled",
	"llm_judge_profile_id",
	"llm_judge_prompt",
	"llm_judge_timeout_seconds",
	"llm_judge_fail_action",
	"llm_judge_fail_open_confirmed",
	"llm_judge_ask_timeout_seconds",
	"llm_judge_ask_timeout_action",
}

// snapshotSettingKeys 记录若干 settings 键当前值，返回恢复函数（不存在则删除）。
func snapshotSettingKeys(t *testing.T, pg *db.DB, keys []string) func() {
	t.Helper()
	type savedSetting struct {
		value string
		ok    bool
	}
	saved := make(map[string]savedSetting, len(keys))
	for _, k := range keys {
		v, ok, err := pg.GetSetting(k)
		if err != nil {
			t.Fatalf("读设置 %s 原值: %v", k, err)
		}
		saved[k] = savedSetting{value: v, ok: ok}
	}
	return func() {
		for _, k := range keys {
			s := saved[k]
			if s.ok {
				if err := pg.SetSetting(k, s.value); err != nil {
					t.Errorf("恢复设置 %s: %v", k, err)
				}
				continue
			}
			if _, err := pg.Exec(`DELETE FROM settings WHERE key=$1`, k); err != nil {
				t.Errorf("删除设置 %s: %v", k, err)
			}
		}
	}
}

// TestInterceptSetJudgeConfigClampsAskTimeout 钉判官写入口径（PUT /api/intercept/judge）。
func TestInterceptSetJudgeConfigClampsAskTimeout(t *testing.T) {
	pg, _, h, tok := askTimeoutConfigServer(t)
	t.Cleanup(snapshotSettingKeys(t, pg, judgeSettingsKeys))

	cases := []struct {
		name string
		in   int
		want string
	}{
		{"5 钳到 10", 5, "10"},
		{"9 钳到 10", 9, "10"},
		{"0 仍是默认 60", 0, "60"},
		{"负值按默认 60", -3, "60"},
		{"10 原样", 10, "10"},
		{"300 原样", 300, "300"},
		{"900 原样", 900, "900"},
		{"5000 原样（既有 >900 行为不变）", 5000, "5000"},
	}
	for _, tc := range cases {
		code, out := askTimeoutConfigDo(t, h, tok, "PUT", map[string]any{
			"enabled":             false,
			"profile_id":          0,
			"prompt":              "",
			"timeout_seconds":     15,
			"fail_action":         "deny",
			"ask_timeout_seconds": tc.in,
			"ask_timeout_action":  "deny",
		})
		if code != 200 {
			t.Fatalf("%s：PUT /api/intercept/judge 期望 200，得到 %d：%v", tc.name, code, out)
		}
		got, ok, err := pg.GetSetting("llm_judge_ask_timeout_seconds")
		if err != nil || !ok {
			t.Fatalf("%s：读 llm_judge_ask_timeout_seconds 失败：ok=%v err=%v", tc.name, ok, err)
		}
		if got != tc.want {
			t.Fatalf("%s：落库值期望 %q，得到 %q", tc.name, tc.want, got)
		}
	}
}

// TestInterceptCreateRuleClampsAskTimeoutViaAPI 钉规则写入口径（POST /api/intercept/rules）。
func TestInterceptCreateRuleClampsAskTimeoutViaAPI(t *testing.T) {
	pg, _, h, tok := askTimeoutConfigServer(t)
	const prefix = "t-askto-clamp-"
	if _, err := pg.Exec(`DELETE FROM intercept_rules WHERE name LIKE $1`, prefix+"%"); err != nil {
		t.Fatalf("清残留夹具规则: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pg.Exec(`DELETE FROM intercept_rules WHERE name LIKE $1`, prefix+"%"); err != nil {
			t.Errorf("清理夹具规则: %v", err)
		}
	})

	cases := []struct {
		name           string
		action         string
		timeoutAction  string
		timeoutEnabled bool
		inSecs         int
		wantSecs       int
		wantAction     string
		wantTimeoutOn  bool
	}{
		{"ask/5/deny 钳到 10", "ask", "deny", false, 5, 10, "deny", true},
		{"ask/0/deny 补默认 60", "ask", "deny", false, 0, 60, "deny", true},
		{"ask/300/allow 原样", "ask", "allow", true, 300, 300, "allow", true},
		{"deny/5 非 ask 不碰", "deny", "deny", true, 5, 5, "deny", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := prefix + tc.name
			body, _ := json.Marshal(map[string]any{
				"name":            name,
				"enabled":         true,
				"priority":        0,
				"match_target":    "tool_input",
				"match_type":      "string",
				"pattern":         "clamp-probe",
				"action":          tc.action,
				"message":         "",
				"timeout_enabled": tc.timeoutEnabled,
				"timeout_seconds": tc.inSecs,
				"timeout_action":  tc.timeoutAction,
			})
			req := httptest.NewRequest("POST", "/api/intercept/rules", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("POST /api/intercept/rules 期望 200，得到 %d：%s", rec.Code, rec.Body.String())
			}
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("解析响应: %v", err)
			}
			idFloat, _ := out["id"].(float64)
			if idFloat <= 0 {
				t.Fatalf("响应缺少有效 rule id：%v", out)
			}
			id := int64(idFloat)

			var secs int
			var timeoutEnabled bool
			var timeoutAction string
			if err := pg.QueryRow(
				`SELECT timeout_seconds, timeout_enabled, timeout_action FROM intercept_rules WHERE id=$1`, id,
			).Scan(&secs, &timeoutEnabled, &timeoutAction); err != nil {
				t.Fatalf("读回规则 %d: %v", id, err)
			}
			if secs != tc.wantSecs {
				t.Fatalf("落库 timeout_seconds 期望 %d，得到 %d", tc.wantSecs, secs)
			}
			if timeoutAction != tc.wantAction {
				t.Fatalf("落库 timeout_action 期望 %q，得到 %q", tc.wantAction, timeoutAction)
			}
			if timeoutEnabled != tc.wantTimeoutOn {
				t.Fatalf("落库 timeout_enabled 期望 %v，得到 %v", tc.wantTimeoutOn, timeoutEnabled)
			}
		})
	}
}

// TestInterceptRuleCacheRefreshLifecycle 钉缓存刷新循环的防御与生命周期：
// 未装配 / nil ctx / ctx 已取消都应立即返回，不 panic、不忙等。
func TestInterceptRuleCacheRefreshLifecycle(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	runAndWait := func(name string, s *Server, ctx context.Context) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.RunInterceptRuleCacheRefresh(ctx)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s：RunInterceptRuleCacheRefresh 未及时返回", name)
		}
	}

	var nilServer *Server
	runAndWait("nil server", nilServer, canceled)
	runAndWait("nil manager", &Server{}, canceled)
	runAndWait("nil interceptor", &Server{m: &Manager{}}, canceled)
	runAndWait("nil ctx", &Server{m: &Manager{interceptor: intercept.New(nil)}}, nil)
	runAndWait("canceled ctx", &Server{m: &Manager{interceptor: intercept.New(nil)}}, canceled)
}
