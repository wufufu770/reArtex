package server

// 本文件是 SD-7（0.18.37）的验收用例：/api/intercept/judge 上承载的 ask 超时与
// auditor 兜底配置面（读生效值 / 写入面校验）。
//
// 全部用例走**真实路由表 + 真 JWT**：本卡新增的写入面就挂在既有 judge 路由上，
// 只在 handler 上直调就测不出「请求进不来 / 鉴权没盖住」这类回归。
// 数据面用本包的派生测试库（testmain_test.go 的 testdb.Setup("server") ⇒
// artex_test_server），**不碰现役库 artex**。
//
// 禁止任何真实 LLM 请求：本文件的用例只读写 settings KV。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sod"
)

// askTimeoutConfigKeys 是本卡会写到的全部 settings 键。用例开始与结束都清空：
// 同包的合并闸 e2e 用例会读这些键，留下值会串味（尤其 allow 的确认标记）。
var askTimeoutConfigKeys = []string{
	"intercept_ask_timeout_seconds",
	"intercept_ask_timeout_action",
	"intercept_ask_timeout_seconds.rule",
	"intercept_ask_timeout_action.rule",
	"intercept_ask_timeout_seconds.merged_gate",
	"intercept_ask_timeout_action.merged_gate",
	"intercept_ask_timeout_allow_confirmed",
	"sod.auditor_fail_action",
	"sod.auditor_lowrisk_pass_confirmed",
}

// askTimeoutConfigClear 把本卡的键写成空串（= 未配置；解析器把空串当「未配置」）。
func askTimeoutConfigClear(t *testing.T, pg *db.DB) {
	t.Helper()
	for _, key := range askTimeoutConfigKeys {
		if err := pg.SetSetting(key, ""); err != nil {
			t.Fatalf("清空 %s 失败: %v", key, err)
		}
	}
}

// askTimeoutConfigServer 起一个带真实路由表的服务。
//
// SoD 链是进程级单例：装两次会让 server.New 走 log.Fatalf ⇒ 整个测试二进制当场
// 退出。因此进出都复位（形态照 sod_api_test.go 的 sodAPIResetSoDSlot）。
func askTimeoutConfigServer(t *testing.T) (*db.DB, *Server, http.Handler, string) {
	t.Helper()
	resetSlot := func() {
		sodChainSlot.mu.Lock()
		sodChainSlot.chain = nil
		sodChainSlot.mu.Unlock()
		sod.ResetExecutorTokensForTest()
	}
	resetSlot()
	t.Cleanup(resetSlot)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable — skipping ask 超时配置用例")
	}
	askTimeoutConfigClear(t, m.pg)
	t.Cleanup(func() {
		for _, key := range askTimeoutConfigKeys {
			_ = m.pg.SetSetting(key, "")
		}
	})
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return m.pg, s, s.Handler(), tok
}

// askTimeoutConfigDo 发一个带令牌的请求，回传状态码与解析后的 JSON 体。
func askTimeoutConfigDo(t *testing.T, h http.Handler, tok, method string, body any) (int, map[string]any) {
	t.Helper()
	var req *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		req = httptest.NewRequest(method, "/api/intercept/judge", bytes.NewReader(b))
	} else {
		req = httptest.NewRequest(method, "/api/intercept/judge", nil)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// askTimeoutConfigViewOf 取 GET 响应里的 ask_timeout_config 段。
func askTimeoutConfigViewOf(t *testing.T, h http.Handler, tok string) map[string]any {
	t.Helper()
	code, out := askTimeoutConfigDo(t, h, tok, "GET", nil)
	if code != 200 {
		t.Fatalf("GET /api/intercept/judge 期望 200，得到 %d：%v", code, out)
	}
	view, ok := out["ask_timeout_config"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 ask_timeout_config 段：%v", out)
	}
	return view
}

// askTimeoutLevelViewOf 取某一档（source 为空 = 全局档）。
func askTimeoutLevelViewOf(t *testing.T, view map[string]any, source string) map[string]any {
	t.Helper()
	if source == "" {
		global, ok := view["global"].(map[string]any)
		if !ok {
			t.Fatalf("响应缺少 global 段：%v", view)
		}
		return global
	}
	sources, ok := view["sources"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 sources 段：%v", view)
	}
	lv, ok := sources[source].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少来源 %s 的档位：%v", source, sources)
	}
	return lv
}

func askTimeoutNum(t *testing.T, m map[string]any, key string) int {
	t.Helper()
	f, ok := m[key].(float64)
	if !ok {
		t.Fatalf("字段 %s 缺失或不是数字：%v", key, m)
	}
	return int(f)
}

func askTimeoutStr(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	s, ok := m[key].(string)
	if !ok {
		t.Fatalf("字段 %s 缺失或不是字符串：%v", key, m)
	}
	return s
}

func askTimeoutBool(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	b, ok := m[key].(bool)
	if !ok {
		t.Fatalf("字段 %s 缺失或不是布尔：%v", key, m)
	}
	return b
}

func askTimeoutMust400(t *testing.T, h http.Handler, tok string, body map[string]any, wantSubstr string) {
	t.Helper()
	code, out := askTimeoutConfigDo(t, h, tok, "PUT", body)
	if code != 400 {
		t.Fatalf("期望 400，得到 %d：%v（body=%v）", code, out, body)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, wantSubstr) {
		t.Fatalf("400 文案缺少 %q：%q", wantSubstr, msg)
	}
}

func askTimeoutMust200(t *testing.T, h http.Handler, tok string, body map[string]any) {
	t.Helper()
	code, out := askTimeoutConfigDo(t, h, tok, "PUT", body)
	if code != 200 {
		t.Fatalf("期望 200，得到 %d：%v（body=%v）", code, out, body)
	}
}

func askTimeoutSection(t *testing.T, view map[string]any, key string) map[string]any {
	t.Helper()
	sec, ok := view[key].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 %s 段：%v", key, view)
	}
	return sec
}

// TestAskTimeoutConfigDefaultsAreSixtyDeny 是「默认值回落」的守门人：一切未配置时
// GET 必须显示 60s/deny，并把代码默认值与钳制边界一起报出来。
func TestAskTimeoutConfigDefaultsAreSixtyDeny(t *testing.T) {
	_, s, h, tok := askTimeoutConfigServer(t)
	view := askTimeoutConfigViewOf(t, h, tok)

	defaults := askTimeoutSection(t, view, "defaults")
	if got := askTimeoutNum(t, defaults, "seconds"); got != 60 {
		t.Fatalf("代码默认秒数应为 60，得到 %d", got)
	}
	if got := askTimeoutStr(t, defaults, "action"); got != "deny" {
		t.Fatalf("代码默认动作应为 deny，得到 %q", got)
	}
	if got := askTimeoutNum(t, defaults, "min_seconds"); got != 10 {
		t.Fatalf("钳制下界应为 10，得到 %d", got)
	}
	if got := askTimeoutNum(t, defaults, "max_seconds"); got != 900 {
		t.Fatalf("钳制上界应为 900，得到 %d", got)
	}

	global := askTimeoutLevelViewOf(t, view, "")
	if got := askTimeoutNum(t, global, "seconds"); got != 60 {
		t.Fatalf("未配置时全局生效秒数应为 60，得到 %d", got)
	}
	if got := askTimeoutStr(t, global, "action"); got != "deny" {
		t.Fatalf("未配置时全局生效动作应为 deny，得到 %q", got)
	}
	if askTimeoutBool(t, global, "configured") {
		t.Fatal("未配置时 configured 必须是 false（否则页面上的 60 会被当成「有人配过」）")
	}
	if askTimeoutBool(t, global, "allow_unconfirmed") {
		t.Fatal("没写过 allow 时不应报「未确认」")
	}

	// 合并闸是当前唯一真正读 settings 的通路。
	merged := askTimeoutLevelViewOf(t, view, "merged_gate")
	if !askTimeoutBool(t, merged, "settings_applied") {
		t.Fatal("merged_gate 档的设置必须被运行时读取（server/merged_gate_wiring.go 的 elevateAsk）")
	}
	if got := askTimeoutStr(t, merged, "runtime_source"); got != "settings" {
		t.Fatalf("merged_gate 档 runtime_source 应为 settings，得到 %q", got)
	}

	// 其余三档的等待时长由各自来源决定：接口必须如实说明「键目前不参与判定」。
	for _, tc := range []struct{ source, runtimeSource string }{
		{"rule", "rule_row"},
		{"shortcircuit", "short_circuit_table"},
		{"model", "judge_config"},
	} {
		lv := askTimeoutLevelViewOf(t, view, tc.source)
		if askTimeoutBool(t, lv, "settings_applied") {
			t.Fatalf("%s 档的设置当前没有运行时读者，settings_applied 必须是 false", tc.source)
		}
		if got := askTimeoutStr(t, lv, "runtime_source"); got != tc.runtimeSource {
			t.Fatalf("%s 档 runtime_source 应为 %q，得到 %q", tc.source, tc.runtimeSource, got)
		}
		if got := askTimeoutNum(t, lv, "seconds"); got != 60 {
			t.Fatalf("%s 档未配置时应解析为 60，得到 %d", tc.source, got)
		}
	}

	if askTimeoutBool(t, view, "allow_confirmed") {
		t.Fatal("没有确认标记时 allow_confirmed 必须是 false")
	}

	judge := askTimeoutSection(t, view, "judge")
	cfg := s.m.interceptor.GetJudgeConfig()
	if got := askTimeoutNum(t, judge, "ask_timeout_seconds"); got != cfg.AskTimeoutSeconds {
		t.Fatalf("判官 ask 超时生效值应与 judge 配置一致：%d != %d", got, cfg.AskTimeoutSeconds)
	}
	if got := askTimeoutStr(t, judge, "ask_timeout_action"); got != cfg.AskTimeoutAction {
		t.Fatalf("判官 ask 超时动作应与 judge 配置一致：%q != %q", got, cfg.AskTimeoutAction)
	}

	auditor := askTimeoutSection(t, view, "auditor")
	if got := askTimeoutStr(t, auditor, "fail_action"); got != "retry_ask" {
		t.Fatalf("auditor 失败动作默认必须是 retry_ask（本卡不放宽），得到 %q", got)
	}
	if askTimeoutBool(t, auditor, "lowrisk_pass_confirmed") {
		t.Fatal("低风险放行默认必须是未确认（第二档默认关）")
	}
	if askTimeoutBool(t, auditor, "lowrisk_unconfirmed") {
		t.Fatal("没写过第二档时不应报「未确认」")
	}
}

// TestAskTimeoutConfigAllowNeedsExplicitConfirm 是「放行必须显式确认」的守门人：
// action=allow 而本次请求没带 allow_confirmed=true ⇒ 400，且不落库。
func TestAskTimeoutConfigAllowNeedsExplicitConfirm(t *testing.T) {
	_, _, h, tok := askTimeoutConfigServer(t)

	askTimeoutMust400(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"global": map[string]any{"action": "allow"},
	}}, "allow_confirmed")

	// 显式 false 也不行（指针 bool：「明确不确认」不是「没给」）。
	askTimeoutMust400(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"global":          map[string]any{"action": "allow"},
		"allow_confirmed": false,
	}}, "allow_confirmed")

	// 分来源写 allow 同样要确认。
	askTimeoutMust400(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"sources": map[string]any{"merged_gate": map[string]any{"action": "allow"}},
	}}, "allow_confirmed")

	// 以上全部被拒 ⇒ 生效值仍是 deny（没有半写）。
	view := askTimeoutConfigViewOf(t, h, tok)
	if got := askTimeoutStr(t, askTimeoutLevelViewOf(t, view, ""), "action"); got != "deny" {
		t.Fatalf("被拒的写入不得落库：全局动作仍是 %q", got)
	}
	if got := askTimeoutStr(t, askTimeoutLevelViewOf(t, view, "merged_gate"), "action"); got != "deny" {
		t.Fatalf("被拒的写入不得落库：merged_gate 动作仍是 %q", got)
	}

	// 带确认 ⇒ 200，且生效值变成 allow。
	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"global":          map[string]any{"action": "allow"},
		"allow_confirmed": true,
	}})
	view = askTimeoutConfigViewOf(t, h, tok)
	global := askTimeoutLevelViewOf(t, view, "")
	if got := askTimeoutStr(t, global, "action"); got != "allow" {
		t.Fatalf("确认后全局超时动作应为 allow，得到 %q", got)
	}
	if askTimeoutBool(t, global, "allow_unconfirmed") {
		t.Fatal("已确认的 allow 不应报「未确认」")
	}
	if !askTimeoutBool(t, view, "allow_confirmed") {
		t.Fatal("确认标记应已落库")
	}
}

// TestAskTimeoutConfigAuditorLowriskNeedsExplicitConfirm 是 auditor 第二档的写入面：
// retry_pass_lowrisk 必须同时带确认，否则 400；离开第二档要清确认标记。
func TestAskTimeoutConfigAuditorLowriskNeedsExplicitConfirm(t *testing.T) {
	_, _, h, tok := askTimeoutConfigServer(t)

	askTimeoutMust400(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"auditor": map[string]any{"fail_action": "retry_pass_lowrisk"},
	}}, "lowrisk_pass_confirmed")

	view := askTimeoutConfigViewOf(t, h, tok)
	auditor := askTimeoutSection(t, view, "auditor")
	if got := askTimeoutStr(t, auditor, "fail_action"); got != "retry_ask" {
		t.Fatalf("未确认的第二档不得生效，得到 %q", got)
	}

	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"auditor": map[string]any{"fail_action": "retry_pass_lowrisk", "lowrisk_pass_confirmed": true},
	}})
	view = askTimeoutConfigViewOf(t, h, tok)
	auditor = askTimeoutSection(t, view, "auditor")
	if got := askTimeoutStr(t, auditor, "fail_action"); got != "retry_pass_lowrisk" {
		t.Fatalf("带确认后第二档应生效，得到 %q", got)
	}
	if got := askTimeoutStr(t, auditor, "fail_action_stored"); got != "retry_pass_lowrisk" {
		t.Fatalf("settings 原值应保留第二档，得到 %q", got)
	}
	if !askTimeoutBool(t, auditor, "lowrisk_pass_confirmed") {
		t.Fatal("确认标记应已落库")
	}
	if askTimeoutBool(t, auditor, "lowrisk_unconfirmed") {
		t.Fatal("已确认时不应报「未确认」")
	}

	// 回到 retry_ask ⇒ 确认标记被清（形态照 Audit #42：离开 allow 清确认）。
	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"auditor": map[string]any{"fail_action": "retry_ask"},
	}})
	view = askTimeoutConfigViewOf(t, h, tok)
	auditor = askTimeoutSection(t, view, "auditor")
	if got := askTimeoutStr(t, auditor, "fail_action"); got != "retry_ask" {
		t.Fatalf("回到默认动作后应生效为 retry_ask，得到 %q", got)
	}
	if askTimeoutBool(t, auditor, "lowrisk_pass_confirmed") {
		t.Fatal("离开第二档必须清掉确认标记")
	}

	// 自相矛盾的请求 ⇒ 400。
	askTimeoutMust400(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"auditor": map[string]any{"fail_action": "retry_ask", "lowrisk_pass_confirmed": true},
	}}, "矛盾")
}

// TestAskTimeoutConfigRejectsInvalidValues 是写入面的输入校验：非法值一律 400，
// 不静默写入（写坏的键会把等待窗口拉长，或让页面看起来「已经配好」）。
func TestAskTimeoutConfigRejectsInvalidValues(t *testing.T) {
	_, _, h, tok := askTimeoutConfigServer(t)

	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{
			"秒数低于钳制下界",
			map[string]any{"ask_timeout_config": map[string]any{"global": map[string]any{"seconds": 5}}},
			"[10, 900]",
		},
		{
			"秒数高于钳制上界",
			map[string]any{"ask_timeout_config": map[string]any{"global": map[string]any{"seconds": 5000}}},
			"[10, 900]",
		},
		{
			"秒数为 0",
			map[string]any{"ask_timeout_config": map[string]any{"global": map[string]any{"seconds": 0}}},
			"[10, 900]",
		},
		{
			"动作不在白名单",
			map[string]any{"ask_timeout_config": map[string]any{"global": map[string]any{"action": "maybe"}}},
			"allow 或 deny",
		},
		{
			"未知来源",
			map[string]any{"ask_timeout_config": map[string]any{"sources": map[string]any{"bogus": map[string]any{"seconds": 120}}}},
			"未知的 ask 超时来源",
		},
		{
			"auditor 动作不在白名单",
			map[string]any{"ask_timeout_config": map[string]any{"auditor": map[string]any{"fail_action": "pass"}}},
			"retry_ask 或 retry_pass_lowrisk",
		},
		{
			"clear 与显式值同时给出",
			map[string]any{"ask_timeout_config": map[string]any{"global": map[string]any{"clear": true, "seconds": 120}}},
			"clear 不能与",
		},
		{
			"空请求",
			map[string]any{"ask_timeout_config": map[string]any{}},
			"没有可写入的配置项",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			askTimeoutMust400(t, h, tok, tc.body, tc.want)
		})
	}

	// 全部被拒之后：库里什么都没写。
	view := askTimeoutConfigViewOf(t, h, tok)
	global := askTimeoutLevelViewOf(t, view, "")
	if got := askTimeoutNum(t, global, "seconds"); got != 60 {
		t.Fatalf("被拒的写入不得落库：全局秒数仍是 %d", got)
	}
	if got := askTimeoutStr(t, global, "action"); got != "deny" {
		t.Fatalf("被拒的写入不得落库：全局动作仍是 %q", got)
	}
	if askTimeoutBool(t, global, "configured") {
		t.Fatal("全部请求被拒后不应出现「已配置」的档")
	}
	if got := askTimeoutStr(t, askTimeoutSection(t, view, "auditor"), "fail_action"); got != "retry_ask" {
		t.Fatalf("被拒的写入不得落库：auditor 仍是 %q", got)
	}
}

// TestAskTimeoutConfigWritesEffectiveValues 覆盖「写入 → 生效值 → 清空回落」闭环，
// 以及分来源覆盖全局的优先级（与 resolveAskTimeout 同口径）。
func TestAskTimeoutConfigWritesEffectiveValues(t *testing.T) {
	_, _, h, tok := askTimeoutConfigServer(t)

	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"global": map[string]any{"seconds": 120, "action": "deny"},
	}})
	view := askTimeoutConfigViewOf(t, h, tok)
	global := askTimeoutLevelViewOf(t, view, "")
	if got := askTimeoutNum(t, global, "seconds"); got != 120 {
		t.Fatalf("写入 120 秒后生效值应为 120，得到 %d", got)
	}
	if !askTimeoutBool(t, global, "configured") {
		t.Fatal("写过的档必须报 configured=true")
	}

	// 分来源覆盖全局。
	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"sources": map[string]any{"merged_gate": map[string]any{"seconds": 30}},
	}})
	view = askTimeoutConfigViewOf(t, h, tok)
	if got := askTimeoutNum(t, askTimeoutLevelViewOf(t, view, "merged_gate"), "seconds"); got != 30 {
		t.Fatalf("merged_gate 分来源设置应覆盖全局：得到 %d", got)
	}
	if got := askTimeoutNum(t, askTimeoutLevelViewOf(t, view, ""), "seconds"); got != 120 {
		t.Fatalf("分来源覆盖不得改动全局档：得到 %d", got)
	}

	// 清空分来源 ⇒ 回落全局 120。
	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"sources": map[string]any{"merged_gate": map[string]any{"clear": true}},
	}})
	view = askTimeoutConfigViewOf(t, h, tok)
	merged := askTimeoutLevelViewOf(t, view, "merged_gate")
	if got := askTimeoutNum(t, merged, "seconds"); got != 120 {
		t.Fatalf("清空分来源后应继承全局 120，得到 %d", got)
	}
	if askTimeoutBool(t, merged, "configured") {
		t.Fatal("清空后不应再报 configured=true")
	}

	// 再清空全局 ⇒ 代码默认 60。
	askTimeoutMust200(t, h, tok, map[string]any{"ask_timeout_config": map[string]any{
		"global": map[string]any{"clear": true},
	}})
	view = askTimeoutConfigViewOf(t, h, tok)
	global = askTimeoutLevelViewOf(t, view, "")
	if got := askTimeoutNum(t, global, "seconds"); got != 60 {
		t.Fatalf("清空全局后应回落到代码默认 60，得到 %d", got)
	}
	if askTimeoutBool(t, global, "configured") {
		t.Fatal("清空全局后不应再报 configured=true")
	}
}

// TestAuditorFailActionViewMirrorsTier0 锁住 internal/sod 的换算口径（那边是 Tier-0
// 且未导出，这里必然有一份重复实现）：默认 retry_ask，第二档必须带确认标记。
func TestAuditorFailActionViewMirrorsTier0(t *testing.T) {
	cases := []struct {
		stored, confirmed string
		want              string
		wantUnconfirmed   bool
	}{
		{"", "", "retry_ask", false},
		{"retry_ask", "", "retry_ask", false},
		{"retry_pass_lowrisk", "", "retry_ask", true},
		{"retry_pass_lowrisk", "0", "retry_ask", true},
		{"retry_pass_lowrisk", "1", "retry_pass_lowrisk", false},
		{"  retry_pass_lowrisk  ", " 1 ", "retry_pass_lowrisk", false},
		{"pass", "1", "retry_ask", false},
	}
	for _, tc := range cases {
		got, unconfirmed := auditorFailActionView(tc.stored, tc.confirmed)
		if got != tc.want || unconfirmed != tc.wantUnconfirmed {
			t.Fatalf("auditorFailActionView(%q, %q) = (%q, %v)，期望 (%q, %v)",
				tc.stored, tc.confirmed, got, unconfirmed, tc.want, tc.wantUnconfirmed)
		}
	}
}

// TestJudgeConfigGetKeepsFlatShape 防「搭车」把既有形状改坏：老 UI 直接读扁平字段。
func TestJudgeConfigGetKeepsFlatShape(t *testing.T) {
	_, _, h, tok := askTimeoutConfigServer(t)
	code, out := askTimeoutConfigDo(t, h, tok, "GET", nil)
	if code != 200 {
		t.Fatalf("GET /api/intercept/judge 期望 200，得到 %d：%v", code, out)
	}
	for _, key := range []string{
		"enabled", "profile_id", "prompt", "timeout_seconds",
		"fail_action", "ask_timeout_seconds", "ask_timeout_action",
	} {
		if _, ok := out[key]; !ok {
			t.Fatalf("judge GET 丢了既有扁平字段 %q：%v", key, out)
		}
	}
	if _, ok := out["ask_timeout_config"].(map[string]any); !ok {
		t.Fatal("响应必须带上 ask_timeout_config 段")
	}
}

// TestAskTimeoutWriteLeavesJudgeConfigAlone 防「一次请求写两类配置」：请求里同时带
// ask_timeout_config 与 judge 字段时，judge 字段必须被忽略 —— 否则「只改超时」
// 的请求会把 JudgeConfig 的零值写库，静默把判官关掉。
func TestAskTimeoutWriteLeavesJudgeConfigAlone(t *testing.T) {
	_, s, h, tok := askTimeoutConfigServer(t)
	before := s.m.interceptor.GetJudgeConfig()

	askTimeoutMust200(t, h, tok, map[string]any{
		"enabled":            true, // 必须被忽略
		"ask_timeout_config": map[string]any{"global": map[string]any{"seconds": 90}},
	})
	after := s.m.interceptor.GetJudgeConfig()
	if after != before {
		t.Fatalf("带 ask_timeout_config 的请求不得改判官配置：%+v → %+v", before, after)
	}
	if got := askTimeoutNum(t, askTimeoutLevelViewOf(t, askTimeoutConfigViewOf(t, h, tok), ""), "seconds"); got != 90 {
		t.Fatalf("全局秒数应已写入 90，得到 %d", got)
	}
}
