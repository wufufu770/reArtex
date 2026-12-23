package db

// INTERCEPT-EPOCH-1：规则版本 epoch 的 DDL 幂等性与递增口径。

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// DDL 幂等：重复应用不递增版本、不重复建触发器、种子行始终只有一行。
func TestInterceptRuleEpochSchemaIdempotent(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	if err := d.EnsureInterceptRuleEpochSchema(); err != nil {
		t.Fatal(err)
	}
	e0, err := d.InterceptRuleEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// 直接重放 SQL（绕过 memo）：表/种子/函数/触发器全部幂等。
	for i := 0; i < 2; i++ {
		if _, err := d.Exec(interceptRuleEpochSchemaSQL); err != nil {
			t.Fatalf("第 %d 次重放 DDL 失败: %v", i+1, err)
		}
	}
	e1, err := d.InterceptRuleEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e1 != e0 {
		t.Fatalf("重放 DDL 不应递增版本: %d -> %d", e0, e1)
	}

	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM intercept_rule_epoch`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("单行表应恰好一行，实际 %d", rows)
	}

	for _, tc := range []struct{ table, trigger string }{
		{"intercept_rules", "trg_intercept_rules_epoch"},
		{"settings", "trg_settings_intercept_epoch"},
	} {
		var n int
		err := d.QueryRow(`SELECT count(*) FROM pg_trigger
			WHERE tgrelid = $1::regclass AND tgname = $2 AND NOT tgisinternal`, tc.table, tc.trigger).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("%s 上触发器 %s 应恰好一个，实际 %d", tc.table, tc.trigger, n)
		}
	}
}

// intercept_rules 的 INSERT / UPDATE / DELETE 都递增版本。
func TestInterceptRuleEpochBumpsOnRuleWrites(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	epoch := func() int64 {
		t.Helper()
		v, err := d.InterceptRuleEpoch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	e0 := epoch()
	r, err := d.CreateInterceptRule("epoch-test-rule", "tool_name", "string", "epoch-test-pattern", "deny", "", 0, true, false, 0, "deny", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteInterceptRule(r.ID) })
	e1 := epoch()
	if e1 <= e0 {
		t.Fatalf("INSERT 应递增版本: %d -> %d", e0, e1)
	}

	if _, err := d.UpdateInterceptRule(r.ID, "epoch-test-rule-2", "tool_name", "string", "epoch-test-pattern", "deny", "", 0, false, false, 0, "deny", nil); err != nil {
		t.Fatal(err)
	}
	e2 := epoch()
	if e2 <= e1 {
		t.Fatalf("UPDATE 应递增版本: %d -> %d", e1, e2)
	}

	if err := d.DeleteInterceptRule(r.ID); err != nil {
		t.Fatal(err)
	}
	e3 := epoch()
	if e3 <= e2 {
		t.Fatalf("DELETE 应递增版本: %d -> %d", e2, e3)
	}
}

// 无关 settings 键（INSERT / 同键更新 / DELETE）不改变版本。
func TestInterceptRuleEpochIgnoresUnrelatedSettings(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	key := fmt.Sprintf("epoch-unrelated-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key) })

	e0, err := d.InterceptRuleEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting(key, "a"); err != nil {
		t.Fatal(err)
	}
	if e1, _ := d.InterceptRuleEpoch(ctx); e1 != e0 {
		t.Fatalf("无关键 INSERT 不应递增版本: %d -> %d", e0, e1)
	}
	if err := d.SetSetting(key, "b"); err != nil {
		t.Fatal(err)
	}
	if e2, _ := d.InterceptRuleEpoch(ctx); e2 != e0 {
		t.Fatalf("无关键 UPDATE 不应递增版本: %d -> %d", e0, e2)
	}
	if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`, key); err != nil {
		t.Fatal(err)
	}
	if e3, _ := d.InterceptRuleEpoch(ctx); e3 != e0 {
		t.Fatalf("无关键 DELETE 不应递增版本: %d -> %d", e0, e3)
	}
}

// intercept_enabled_tools 即使写成同值也递增（不做值相等优化：宁可多失效一次）。
func TestInterceptRuleEpochBumpsOnSameValueEnabledTools(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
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
	})

	const val = `["Bash"]`
	if err := d.SetSetting("intercept_enabled_tools", val); err != nil {
		t.Fatal(err)
	}
	e0, err := d.InterceptRuleEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("intercept_enabled_tools", val); err != nil {
		t.Fatal(err)
	}
	e1, err := d.InterceptRuleEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e1 <= e0 {
		t.Fatalf("同值写 intercept_enabled_tools 也应递增版本: %d -> %d", e0, e1)
	}
}
