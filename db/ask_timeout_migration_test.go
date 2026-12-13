package db

// ask_timeout_migration_test.go：SD-2（0.18.32）存量 ask 超时 300→60 迁移的验收。
//
// 覆盖：只命中目标行（ask/300/deny）、不误伤 timeout_action='allow' 与非 ask 规则、
// 判官 settings 键改写、守卫键 done:<rows> 生效后不再重复改写（幂等）。
//
// 数据库副作用如实申报：本测试在共享测试库上使用带前缀的夹具规则
// （t-askto-migrate-*，结束时删除）与判官键 llm_judge_ask_timeout_seconds
// （结束时恢复原值）。两个守卫键**保留**（与 config_pooloptin_test.go 的水位键
// 同理：守卫在位即「迁移已完成」，删掉会让下一次启动重新改写历史行）；测试开头
// 会先清守卫以保证测量的是本次迁移。

import (
	"fmt"
	"testing"
)

const askTimeoutMigrationTestRulePrefix = "t-askto-migrate-"

// askTimeoutMigrationInsertRule 插一条夹具规则，返回 id。
func askTimeoutMigrationInsertRule(t *testing.T, d *DB, suffix, action string, secs int, act string, enabled bool) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(
		`INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern,
                                    action, message, timeout_enabled, timeout_seconds, timeout_action)
VALUES ($1, $2, 0, 'tool_input', 'string', 'SD2 迁移夹具', $3, '', true, $4, $5)
RETURNING id`,
		askTimeoutMigrationTestRulePrefix+suffix, enabled, action, secs, act,
	).Scan(&id); err != nil {
		t.Fatalf("插入夹具规则 %s: %v", suffix, err)
	}
	return id
}

// askTimeoutMigrationRuleTimeout 读一条规则的 (timeout_seconds, timeout_action)。
func askTimeoutMigrationRuleTimeout(t *testing.T, d *DB, id int64) (int, string) {
	t.Helper()
	var secs int
	var act string
	if err := d.QueryRow(
		`SELECT timeout_seconds, timeout_action FROM intercept_rules WHERE id=$1`, id,
	).Scan(&secs, &act); err != nil {
		t.Fatalf("读夹具规则 %d: %v", id, err)
	}
	return secs, act
}

// askTimeoutMigrationGuardValue 读守卫键值。
func askTimeoutMigrationGuardValue(t *testing.T, d *DB, key string) string {
	t.Helper()
	v, ok, err := d.GetSetting(key)
	if err != nil {
		t.Fatalf("读守卫 %s: %v", key, err)
	}
	if !ok {
		return ""
	}
	return v
}

// askTimeoutMigrationCountTargets 数当前库里「迁移谓词命中」的规则行（共享测试库
// 可能残留其他夹具，所以守卫里的行数按实测值对照而不是写死）。
func askTimeoutMigrationCountTargets(t *testing.T, d *DB) int64 {
	t.Helper()
	var n int64
	if err := d.QueryRow(
		`SELECT count(*) FROM intercept_rules
 WHERE action='ask' AND timeout_seconds=$1 AND timeout_action='deny'`,
		askTimeoutMigrationLegacySeconds,
	).Scan(&n); err != nil {
		t.Fatalf("数迁移目标行: %v", err)
	}
	return n
}

func TestMigrateAskTimeoutDefaults(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// 测前清守卫（保证本次真的跑一次迁移），并记下判官键原值便于收尾恢复。
	if _, err := d.Exec(`DELETE FROM settings WHERE key IN ($1, $2)`,
		askTimeoutMigrationRulesGuard, askTimeoutMigrationJudgeGuard); err != nil {
		t.Fatalf("清守卫: %v", err)
	}
	prevJudge, prevJudgeOK, err := d.GetSetting(askTimeoutMigrationJudgeKey)
	if err != nil {
		t.Fatalf("读判官键原值: %v", err)
	}
	defer func() {
		if _, err := d.Exec(`DELETE FROM intercept_rules WHERE name LIKE $1`,
			askTimeoutMigrationTestRulePrefix+"%"); err != nil {
			t.Errorf("清理夹具规则: %v", err)
		}
		if prevJudgeOK {
			if err := d.SetSetting(askTimeoutMigrationJudgeKey, prevJudge); err != nil {
				t.Errorf("恢复判官键原值: %v", err)
			}
		} else if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`,
			askTimeoutMigrationJudgeKey); err != nil {
			t.Errorf("删除判官键: %v", err)
		}
	}()

	// 夹具：目标行两条（含一条 enabled=false —— 谓词不看 enabled），
	// 非目标三条（allow 动作 / 非 ask 规则 / 非 300 秒数）。
	targetID := askTimeoutMigrationInsertRule(t, d, "target", "ask", 300, "deny", true)
	targetDisabledID := askTimeoutMigrationInsertRule(t, d, "target-disabled", "ask", 300, "deny", false)
	allowActionID := askTimeoutMigrationInsertRule(t, d, "allow-action", "ask", 300, "allow", true)
	denyRuleID := askTimeoutMigrationInsertRule(t, d, "deny-rule", "deny", 300, "deny", true)
	explicitOtherID := askTimeoutMigrationInsertRule(t, d, "ask-120", "ask", 120, "deny", true)

	// 判官键：目标键写 300；同面的动作键是 allow，迁移不得碰（本卡不改动作）。
	if err := d.SetSetting(askTimeoutMigrationJudgeKey, "300"); err != nil {
		t.Fatalf("预置判官键: %v", err)
	}
	if err := d.SetSetting("llm_judge_ask_timeout_action", "allow"); err != nil {
		t.Fatalf("预置判官动作键: %v", err)
	}

	wantRules := askTimeoutMigrationCountTargets(t, d)
	if wantRules < 2 {
		t.Fatalf("夹具应至少命中 2 条目标行，实测 %d", wantRules)
	}

	if err := d.MigrateAskTimeoutDefaults(); err != nil {
		t.Fatalf("迁移: %v", err)
	}

	// 目标行改成 60/deny。
	for _, c := range []struct {
		id   int64
		name string
	}{{targetID, "ask/300/deny"}, {targetDisabledID, "ask/300/deny(enabled=false)"}} {
		secs, act := askTimeoutMigrationRuleTimeout(t, d, c.id)
		if secs != 60 || act != "deny" {
			t.Fatalf("%s 应迁移为 60/deny，得到 %d/%q", c.name, secs, act)
		}
	}
	// 非目标行原样：动作 allow 不动（本卡不改放行语义）。
	if secs, act := askTimeoutMigrationRuleTimeout(t, d, allowActionID); secs != 300 || act != "allow" {
		t.Fatalf("ask/300/allow 不得被改写，得到 %d/%q", secs, act)
	}
	// 非 ask 规则原样。
	if secs, act := askTimeoutMigrationRuleTimeout(t, d, denyRuleID); secs != 300 || act != "deny" {
		t.Fatalf("deny 规则不得被改写，得到 %d/%q", secs, act)
	}
	// 显式 120 秒原样（只有旧默认 300 才搬）。
	if secs, act := askTimeoutMigrationRuleTimeout(t, d, explicitOtherID); secs != 120 || act != "deny" {
		t.Fatalf("显式 120s 不得被改写，得到 %d/%q", secs, act)
	}

	// 判官键改写为 60；动作键不动。
	if v, _, err := d.GetSetting(askTimeoutMigrationJudgeKey); err != nil || v != "60" {
		t.Fatalf("判官 ask 超时键应改写为 60，得到 %q err=%v", v, err)
	}
	if v, _, err := d.GetSetting("llm_judge_ask_timeout_action"); err != nil || v != "allow" {
		t.Fatalf("判官 ask 超时动作键不得被改写，得到 %q err=%v", v, err)
	}

	if left := askTimeoutMigrationCountTargets(t, d); left != 0 {
		t.Fatalf("迁移后不应再有 ask/300/deny 行，剩 %d", left)
	}

	// 守卫键落定且带行数：实测的规则行数 + 1 项设置。
	if v, want := askTimeoutMigrationGuardValue(t, d, askTimeoutMigrationRulesGuard),
		fmt.Sprintf("done:%d", wantRules); v != want {
		t.Fatalf("规则守卫应为 %q，得到 %q", want, v)
	}
	if v := askTimeoutMigrationGuardValue(t, d, askTimeoutMigrationJudgeGuard); v != "done:1" {
		t.Fatalf("判官守卫应为 done:1，得到 %q", v)
	}
}

// 幂等：守卫在位时迁移整体 no-op —— 迁移后又出现的 300 行绝不被改写
// （否则管理员迁移后特意改回 300 的规则会在每次重启时被反复搬走）。
func TestMigrateAskTimeoutDefaultsIdempotent(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	if _, err := d.Exec(`DELETE FROM settings WHERE key IN ($1, $2)`,
		askTimeoutMigrationRulesGuard, askTimeoutMigrationJudgeGuard); err != nil {
		t.Fatalf("清守卫: %v", err)
	}
	prevJudge, prevJudgeOK, err := d.GetSetting(askTimeoutMigrationJudgeKey)
	if err != nil {
		t.Fatalf("读判官键原值: %v", err)
	}
	defer func() {
		if _, err := d.Exec(`DELETE FROM intercept_rules WHERE name LIKE $1`,
			askTimeoutMigrationTestRulePrefix+"%"); err != nil {
			t.Errorf("清理夹具规则: %v", err)
		}
		if prevJudgeOK {
			if err := d.SetSetting(askTimeoutMigrationJudgeKey, prevJudge); err != nil {
				t.Errorf("恢复判官键原值: %v", err)
			}
		} else if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`,
			askTimeoutMigrationJudgeKey); err != nil {
			t.Errorf("删除判官键: %v", err)
		}
	}()

	firstID := askTimeoutMigrationInsertRule(t, d, "first", "ask", 300, "deny", true)
	if err := d.SetSetting(askTimeoutMigrationJudgeKey, "300"); err != nil {
		t.Fatalf("预置判官键: %v", err)
	}
	wantRules := askTimeoutMigrationCountTargets(t, d)
	if wantRules < 1 {
		t.Fatalf("夹具应至少命中 1 条目标行，实测 %d", wantRules)
	}
	if err := d.MigrateAskTimeoutDefaults(); err != nil {
		t.Fatalf("首次迁移: %v", err)
	}
	if secs, _ := askTimeoutMigrationRuleTimeout(t, d, firstID); secs != 60 {
		t.Fatalf("首次迁移后应为 60，得到 %d", secs)
	}

	// 迁移之后又出现的目标形态行 + 判官键被写回 300：守卫在位 ⇒ 都不许再改。
	firstID2 := askTimeoutMigrationInsertRule(t, d, "late", "ask", 300, "deny", true)
	if err := d.SetSetting(askTimeoutMigrationJudgeKey, "300"); err != nil {
		t.Fatalf("回写判官键: %v", err)
	}
	if err := d.MigrateAskTimeoutDefaults(); err != nil {
		t.Fatalf("重跑迁移: %v", err)
	}
	if secs, _ := askTimeoutMigrationRuleTimeout(t, d, firstID2); secs != 300 {
		t.Fatalf("守卫在位时迁移后新增的 300 行不得被改写，得到 %d", secs)
	}
	if v, _, _ := d.GetSetting(askTimeoutMigrationJudgeKey); v != "300" {
		t.Fatalf("守卫在位时判官键不得被改写，得到 %q", v)
	}
	// 守卫值不被第二次运行覆盖。
	if v, want := askTimeoutMigrationGuardValue(t, d, askTimeoutMigrationRulesGuard),
		fmt.Sprintf("done:%d", wantRules); v != want {
		t.Fatalf("守卫值应保持首次运行的 %q，得到 %q", want, v)
	}
}
