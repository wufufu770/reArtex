package intercept

// INTERCEPT-EPOCH-1 集成测试（需要测试库）：外部直接改库、不经 Invalidate，
// 缓存也应在节流窗口（1s）后按 epoch 变化重载。
//
// 时钟注入假实现，避免真的 sleep；数据库是真实的派生测试库。

import (
	"fmt"
	"testing"
	"time"
)

// 直接改 settings.intercept_enabled_tools（不经 ic.Invalidate）：
// 1 秒节流窗口内仍用旧缓存，推进 1 秒后按新值重载。
func TestRuleEpochReloadsEnabledToolsAfterDirectDBWrite(t *testing.T) {
	d := openTestDB(t)
	ic := New(d)
	clk := newEpochFakeClock()
	ic.epoch.now = clk.now

	orig, had, err := d.GetSetting("intercept_enabled_tools")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = d.SetSetting("intercept_enabled_tools", orig)
		} else {
			_, _ = d.Exec(`DELETE FROM settings WHERE key='intercept_enabled_tools'`)
		}
		ic.Invalidate()
	})

	probe := fmt.Sprintf("epoch-probe-tool-%d", time.Now().UnixNano())
	if err := d.SetSetting("intercept_enabled_tools", `["Bash"]`); err != nil {
		t.Fatal(err)
	}
	// 装载缓存（同时完成首次 epoch 读）。
	if ok, err := ic.IsToolEnabled("Bash"); err != nil || !ok {
		t.Fatalf("Bash 应在名单内: ok=%v err=%v", ok, err)
	}

	// 直接改库：把 probe 加进名单，不调用 ic.Invalidate。
	if err := d.SetSetting("intercept_enabled_tools", `["Bash","`+probe+`"]`); err != nil {
		t.Fatal(err)
	}
	if ok, err := ic.IsToolEnabled(probe); err != nil || ok {
		t.Fatalf("1 秒节流窗口内不应重载: ok=%v err=%v", ok, err)
	}

	clk.advance(time.Second)
	if ok, err := ic.IsToolEnabled(probe); err != nil || !ok {
		t.Fatalf("epoch 变化后应重载缓存: ok=%v err=%v", ok, err)
	}
}

// 直接 INSERT intercept_rules（不经 ic.Invalidate）：1 秒节流窗口内匹配不到
// 新规则，推进 1 秒后按 epoch 变化重载。
func TestRuleEpochReloadsRulesAfterDirectDBInsert(t *testing.T) {
	d := openTestDB(t)
	ic := New(d)
	clk := newEpochFakeClock()
	ic.epoch.now = clk.now

	probe := fmt.Sprintf("epoch-rule-probe-%d", time.Now().UnixNano())
	// 装载缓存（同时完成首次 epoch 读）。
	if _, _, err := ic.Match(probe, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}

	r, err := d.CreateInterceptRule(probe, "tool_name", "string", probe, "deny", "epoch probe", 0, true, false, 0, "deny", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteInterceptRule(r.ID) })

	if _, hit, err := ic.Match(probe, []byte(`{}`)); err != nil || hit {
		t.Fatalf("1 秒节流窗口内不应看到新规则: hit=%v err=%v", hit, err)
	}

	clk.advance(time.Second)
	dec, hit, err := ic.Match(probe, []byte(`{}`))
	if err != nil || !hit {
		t.Fatalf("epoch 变化后应重载规则: hit=%v err=%v", hit, err)
	}
	if dec.Action != "deny" {
		t.Fatalf("命中的应是新规则（deny），得到 %q", dec.Action)
	}
}
