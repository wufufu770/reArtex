package agent

// G-02（0.15.187）prompt 缓存稳定/动态分离的纯逻辑测试：
//   - splitStableDynamic 的切分契约（末段才许 {{.Now}}、无 {{.Now}} 全稳定、中段违规）；
//   - renderSystemSplit 的降级链（违规不拒绝会话、稳定段去 Now 行、告警钩子留痕、
//     动态段渲染失败只丢动态段）；
//   - 稳定段跨调用逐字节不变（缓存前提）+ 动态段每次新鲜；
//   - renderSystem 兼容包装 = 两段按原序拼回。
//
// 注意告警去重（warnSeen 同 key|原因 1 小时一次）：每个用例用独立 agentKey。

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func clearWarnSeen(t *testing.T) {
	t.Helper()
	warnSeen = sync.Map{}
}

func withOverride(t *testing.T, fn func(key string) (string, bool)) {
	t.Helper()
	prev := PromptOverride
	PromptOverride = fn
	t.Cleanup(func() { PromptOverride = prev })
	clearWarnSeen(t)
}

func TestSplitStableDynamic(t *testing.T) {
	// 末段 {{.Now}}：合法切分。
	stable, dyn, err := splitStableDynamic("角色规则一。\n\n角色规则二。\n\n当前时间：{{.Now}}")
	if err != nil || stable != "角色规则一。\n\n角色规则二。" || dyn != "当前时间：{{.Now}}" {
		t.Fatalf("末段切分: stable=%q dyn=%q err=%v", stable, dyn, err)
	}
	// 单段且含 {{.Now}}：整段即动态段，稳定段为空。
	stable, dyn, err = splitStableDynamic("当前时间：{{.Now}}")
	if err != nil || stable != "" || dyn != "当前时间：{{.Now}}" {
		t.Fatalf("单段切分: stable=%q dyn=%q err=%v", stable, dyn, err)
	}
	// 无 {{.Now}}：整段稳定。
	stable, dyn, err = splitStableDynamic("只有静态规则")
	if err != nil || stable != "只有静态规则" || dyn != "" {
		t.Fatalf("无 Now 切分: stable=%q dyn=%q err=%v", stable, dyn, err)
	}
	// 中段 {{.Now}}：违规。
	if _, _, err := splitStableDynamic("时间：{{.Now}}\n\n规则\n\n尾部"); !errors.Is(err, errNowNotInTail) {
		t.Fatalf("中段应报 errNowNotInTail, got %v", err)
	}
	// 空模板。
	if _, _, err := splitStableDynamic("  \n\n  "); !errors.Is(err, errEmptyPrompt) {
		t.Fatalf("空模板应报 errEmptyPrompt, got %v", err)
	}
}

func TestStripNowLines(t *testing.T) {
	got := stripNowLines("第一行\n当前时间：{{.Now}}\n第三行")
	if got != "第一行\n第三行" {
		t.Fatalf("stripNowLines: %q", got)
	}
}

func TestRenderSystemSplitTailNow(t *testing.T) {
	withOverride(t, func(k string) (string, bool) {
		if k == "split-tail" {
			return "静态规则 {{.Goal}}。\n\n当前时间：{{.Now}}", true
		}
		return "", false
	})
	stable, dyn, warn := renderSystemSplit("split-tail", "DEF", PlannerVars{Goal: "拿下X"})
	if warn != nil {
		t.Fatalf("合规模板不应降级: %v", warn)
	}
	if !strings.Contains(stable, "静态规则 拿下X。") || strings.Contains(stable, "当前时间") {
		t.Fatalf("稳定段形状不对: %q", stable)
	}
	if !regexp.MustCompile(`当前时间：\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`).MatchString(dyn) {
		t.Fatalf("动态段应是新鲜时间行: %q", dyn)
	}
}

func TestRenderSystemSplitDegradeMidNow(t *testing.T) {
	withOverride(t, func(k string) (string, bool) {
		if k == "split-mid" {
			return "时间在中间：{{.Now}}\n\n真正的规则 {{.Goal}}", true
		}
		return "", false
	})
	var fired []string
	prev := PromptSplitWarn
	PromptSplitWarn = func(key, reason string) { fired = append(fired, key+"|"+reason) }
	t.Cleanup(func() { PromptSplitWarn = prev; clearWarnSeen(t) })

	stable, dyn, warn := renderSystemSplit("split-mid", "DEF", PlannerVars{Goal: "拿下X"})
	if !errors.Is(warn, errNowNotInTail) {
		t.Fatalf("应返回 errNowNotInTail, got %v", warn)
	}
	if dyn != "" {
		t.Fatalf("降级时动态段应为空: %q", dyn)
	}
	if strings.Contains(stable, "{{.Now}}") || strings.Contains(stable, "时间在中间") {
		t.Fatalf("降级稳定段不得残留 {{.Now}} 行: %q", stable)
	}
	if !strings.Contains(stable, "真正的规则 拿下X") {
		t.Fatalf("降级稳定段应保留其余内容: %q", stable)
	}
	if len(fired) != 1 || !strings.Contains(fired[0], "split-mid") {
		t.Fatalf("应恰好留痕一次: %v", fired)
	}
}

func TestRenderSystemSplitDynamicRenderFail(t *testing.T) {
	// 动态段引用了非 Now 变量（renderNowLine 只注入 Now）→ 只丢动态段，稳定段完好。
	withOverride(t, func(k string) (string, bool) {
		if k == "split-dynbad" {
			return "静态规则 {{.Goal}}\n\n时间 {{.Now}} 目标 {{.Goal}}", true
		}
		return "", false
	})
	prev := PromptSplitWarn
	var fired int
	PromptSplitWarn = func(key, reason string) { fired++ }
	t.Cleanup(func() { PromptSplitWarn = prev; clearWarnSeen(t) })

	stable, dyn, warn := renderSystemSplit("split-dynbad", "DEF", PlannerVars{Goal: "拿下X"})
	if warn == nil {
		t.Fatal("动态段渲染失败应返回 warn")
	}
	if dyn != "" {
		t.Fatalf("失败的动态段应被丢弃: %q", dyn)
	}
	if !strings.Contains(stable, "静态规则 拿下X") {
		t.Fatalf("稳定段不受动态段失败影响: %q", stable)
	}
	if fired != 1 {
		t.Fatalf("应留痕一次, got %d", fired)
	}
}

func TestRenderSystemSplitStableByteStable(t *testing.T) {
	// 同一 agentKey + 同一模板 ⇒ 稳定段逐字节不变；动态段各自新鲜。
	// （时间戳只允许出现在动态段——稳定段进了时间戳，provider 缓存每轮必 miss。）
	withOverride(t, func(k string) (string, bool) {
		if k == "split-stable-check" {
			return "规则 A {{.Goal}}。\n\n当前时间：{{.Now}}", true
		}
		return "", false
	})
	s1, d1, _ := renderSystemSplit("split-stable-check", "DEF", PlannerVars{Goal: "G"})
	s2, d2, _ := renderSystemSplit("split-stable-check", "DEF", PlannerVars{Goal: "G"})
	if s1 != s2 {
		t.Fatalf("稳定段两次渲染应逐字节相同:\n%q\n%q", s1, s2)
	}
	for _, d := range []string{d1, d2} {
		if !regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`).MatchString(d) {
			t.Fatalf("动态段应带新鲜时间: %q", d)
		}
	}
	// 内置默认模板（无 {{.Now}}）：两段中稳定段=渲染结果，动态段空。
	s3, d3, warn := renderSystemSplit("split-builtin", "默认正文 {{.Goal}}", PlannerVars{Goal: "X"})
	if warn != nil || d3 != "" || s3 != "默认正文 X" {
		t.Fatalf("内置无 Now 模板: stable=%q dyn=%q warn=%v", s3, d3, warn)
	}
}

func TestRenderSystemCompatWrapper(t *testing.T) {
	withOverride(t, func(k string) (string, bool) {
		if k == "split-wrap" {
			return "正文 {{.Goal}}\n\n当前时间：{{.Now}}", true
		}
		return "", false
	})
	out := renderSystem("split-wrap", "DEF", PlannerVars{Goal: "G"})
	if !strings.Contains(out, "正文 G") || !regexp.MustCompile(`当前时间：\d{4}`).MatchString(out) {
		t.Fatalf("兼容包装应拼回两段: %q", out)
	}
}

// G-02 与 deferredSystem 的衔接契约：dynamic 追加在 deferredSystem 之后 ⇒
// boundary（deferredSystem 内按 stable 段数取值）< len(system)，即时间行在
// 缓存边界之外；seedUnlockFromHistory 不受影响（无 Skill 面不展开）。
func TestDynamicSegmentOutsideCacheBoundary(t *testing.T) {
	for _, tc := range []struct{ name, sysText string }{
		{"no-block", "纯稳定段"},
		{"with-block", "稳定段"},
	} {
		var def DeferredInfo
		if tc.name == "with-block" {
			def.GlobalNames = []string{"mcp__x__probe"}
		}
		system, boundary := deferredSystem(tc.sysText, def)
		if len(system) == 0 {
			t.Fatalf("%s: system 为空", tc.name)
		}
		// 动态段（时间行）追加后 boundary 不变 ⇒ 末段在边界之外。
		system = append(system, "当前时间：2026-01-01 00:00:00 CST")
		if boundary >= len(system) {
			t.Fatalf("%s: 动态段应落在边界之外 boundary=%d len=%d", tc.name, boundary, len(system))
		}
	}
}
