package server

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// SD-1：统一 ask 超时的代码默认必须是 60s / deny —— 单一常量，四类来源共用。
func TestAskTimeoutCodeDefaults(t *testing.T) {
	if askDefaultTimeoutSeconds != 60 {
		t.Fatalf("ask 超时代码默认应为 60s，得到 %d", askDefaultTimeoutSeconds)
	}
	if askDefaultTimeoutAction != "deny" {
		t.Fatalf("ask 超时默认动作应为 deny，得到 %q", askDefaultTimeoutAction)
	}
}

// 优先级：调用方显式意图 > 分来源设置 > 全局设置 > 代码默认。
func TestAskTimeoutPriority(t *testing.T) {
	full := askTimeoutSettings{
		SourceSeconds: "120",
		GlobalSeconds: "300",
		SourceAction:  "deny",
		GlobalAction:  "deny",
	}
	cases := []struct {
		name     string
		intent   askTimeoutIntent
		settings askTimeoutSettings
		wantSecs int
		wantAct  string
	}{
		{"显式意图压过分来源与全局", askTimeoutIntent{Seconds: 200, Action: "deny"}, full, 200, "deny"},
		{"无意图取分来源", askTimeoutIntent{}, full, 120, "deny"},
		{"分来源缺失取全局", askTimeoutIntent{}, askTimeoutSettings{GlobalSeconds: "180", GlobalAction: "deny"}, 180, "deny"},
		{"全空取代码默认", askTimeoutIntent{}, askTimeoutSettings{}, askDefaultTimeoutSeconds, askDefaultTimeoutAction},
		{"显式意图动作压过设置", askTimeoutIntent{Seconds: 30, Action: "deny"}, askTimeoutSettings{GlobalAction: "deny"}, 30, "deny"},
	}
	for _, c := range cases {
		secs, act := resolveAskTimeout(askSourceMergedGate, c.intent, c.settings)
		if secs != c.wantSecs || act != c.wantAct {
			t.Fatalf("%s：期望 %ds/%s，得到 %ds/%s", c.name, c.wantSecs, c.wantAct, secs, act)
		}
	}
}

// 钳制：可配区间 [10, 900]；≤0 与不可解析按代码默认 60。
func TestAskTimeoutClampAndInvalid(t *testing.T) {
	cases := []struct {
		name     string
		intent   askTimeoutIntent
		settings askTimeoutSettings
		wantSecs int
	}{
		{"意图过短夹到下限", askTimeoutIntent{Seconds: 5}, askTimeoutSettings{}, 10},
		{"意图过长夹到上限", askTimeoutIntent{Seconds: 5000}, askTimeoutSettings{}, 900},
		{"设置过短夹到下限", askTimeoutIntent{}, askTimeoutSettings{SourceSeconds: "7"}, 10},
		{"设置过长夹到上限", askTimeoutIntent{}, askTimeoutSettings{GlobalSeconds: "9999"}, 900},
		{"设置为零按默认", askTimeoutIntent{}, askTimeoutSettings{SourceSeconds: "0"}, 60},
		{"设置为负数按默认", askTimeoutIntent{}, askTimeoutSettings{GlobalSeconds: "-5"}, 60},
		{"设置不可解析按默认", askTimeoutIntent{}, askTimeoutSettings{SourceSeconds: "abc"}, 60},
		{"分来源非法不回落全局", askTimeoutIntent{}, askTimeoutSettings{SourceSeconds: "abc", GlobalSeconds: "120"}, 60},
		{"全局非法按默认", askTimeoutIntent{}, askTimeoutSettings{GlobalSeconds: "12x"}, 60},
	}
	for _, c := range cases {
		secs, _ := resolveAskTimeout(askSourceMergedGate, c.intent, c.settings)
		if secs != c.wantSecs {
			t.Fatalf("%s：期望 %ds，得到 %ds", c.name, c.wantSecs, secs)
		}
	}
}

// 动作白名单只有 deny|allow；非法值一律 deny（默认安全语义不动）。
func TestAskTimeoutActionWhitelist(t *testing.T) {
	cases := []struct {
		name     string
		intent   askTimeoutIntent
		settings askTimeoutSettings
		wantAct  string
	}{
		{"非法意图动作按 deny", askTimeoutIntent{Action: "block"}, askTimeoutSettings{}, "deny"},
		{"非法设置动作按 deny", askTimeoutIntent{}, askTimeoutSettings{SourceAction: "pass"}, "deny"},
		{"非法全局动作按 deny", askTimeoutIntent{}, askTimeoutSettings{GlobalAction: "what"}, "deny"},
		{"显式 deny 保留", askTimeoutIntent{Action: "deny"}, askTimeoutSettings{}, "deny"},
	}
	for _, c := range cases {
		_, act := resolveAskTimeout(askSourceMergedGate, c.intent, c.settings)
		if act != c.wantAct {
			t.Fatalf("%s：期望 %q，得到 %q", c.name, c.wantAct, act)
		}
	}
}

// allow 需要一次性确认标记；未确认时按 deny 执行（Audit #42 同形态）。
func TestAskTimeoutAllowNeedsConfirmation(t *testing.T) {
	secs, act := resolveAskTimeout(askSourceMergedGate, askTimeoutIntent{}, askTimeoutSettings{GlobalAction: "allow"})
	if act != "deny" {
		t.Fatalf("未确认的 allow 必须降级为 deny，得到 %q", act)
	}
	if secs != askDefaultTimeoutSeconds {
		t.Fatalf("降级不影响秒数，期望 %d，得到 %d", askDefaultTimeoutSeconds, secs)
	}
	_, act = resolveAskTimeout(askSourceMergedGate, askTimeoutIntent{}, askTimeoutSettings{GlobalAction: "allow", AllowConfirmed: true})
	if act != "allow" {
		t.Fatalf("已确认的 allow 应生效，得到 %q", act)
	}
	_, act = resolveAskTimeout(askSourceMergedGate, askTimeoutIntent{}, askTimeoutSettings{SourceAction: "allow", AllowConfirmed: true})
	if act != "allow" {
		t.Fatalf("分来源 allow（已确认）应生效，得到 %q", act)
	}
	// 大小写不敏感，仍需确认。
	_, act = resolveAskTimeout(askSourceMergedGate, askTimeoutIntent{}, askTimeoutSettings{GlobalAction: "ALLOW"})
	if act != "deny" {
		t.Fatalf("大写 ALLOW 未确认也必须降级为 deny，得到 %q", act)
	}
}

// 合并闸接入后不得再出现硬编码的 300 / deny 超时动作（卡面静态验收同口径）。
func TestMergedGateAskTimeoutNotHardcoded(t *testing.T) {
	raw, err := os.ReadFile("merged_gate_wiring.go")
	if err != nil {
		t.Fatalf("读 merged_gate_wiring.go 失败：%v", err)
	}
	src := string(raw)
	for _, bad := range []string{"askRuleDefaultTimeoutSeconds", "TimeoutAction: " + strconv.Quote("deny")} {
		if strings.Contains(src, bad) {
			t.Fatalf("合并闸装配不应再出现硬编码超时片段：%s", bad)
		}
	}
}
