package db

// ask_timeout_min_migration_test.go：0.18.86「ask 超时下界 1..9 → 10」一次性迁移的验收。
//
// 覆盖：
//   - intercept_rules：ask/9/deny、ask/5/allow → 10（timeout_action 原样保留）；
//     ask/0、ask/-1（<=0 运行时兜底 60，不动）、ask/10、非 ask deny/5、
//     ask/5/deny + timeout_enabled=false（无限等待不读超时，不动）；
//   - settings：目标键 llm_judge_ask_timeout_seconds 的 "5"/" 5 "/"+5" → "10"，
//     "0"/"-1"/""/"abc"/"300"/"10" 原样不动；其它 settings 键不被改写；
//   - 守卫键（新键，不复用 SD-2）落 done:<rows> 且重跑 no-op（幂等）。
//
// 数据库副作用如实申报：只使用带前缀的夹具规则（t-askto-min-*，结束时删除）与
// 目标键 llm_judge_ask_timeout_seconds + 一个旁证键 intercept_ask_timeout_seconds
// （结束时按测试前快照恢复/删除）。两个新守卫键保留（与 SD-2 测试同口径：守卫在
// 位即「迁移已完成」，删掉会让下一次启动重新改写历史行）。

import (
	"fmt"
	"testing"
)

const askTimeoutMinTestRulePrefix = "t-askto-min-"

func askTimeoutMinTestInsertRule(t *testing.T, d *DB, suffix, action string, secs int, act string, timeoutEnabled bool) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(
		`INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern,
                                    action, message, timeout_enabled, timeout_seconds, timeout_action)
VALUES ($1, true, 0, 'tool_input', 'string', '0.18.86 迁移夹具', $2, '', $3, $4, $5)
RETURNING id`,
		askTimeoutMinTestRulePrefix+suffix, action, timeoutEnabled, secs, act,
	).Scan(&id); err != nil {
		t.Fatalf("插入夹具规则 %s: %v", suffix, err)
	}
	return id
}

func askTimeoutMinTestRuleState(t *testing.T, d *DB, id int64) (secs int, act string, timeoutEnabled bool) {
	t.Helper()
	if err := d.QueryRow(
		`SELECT timeout_seconds, timeout_action, timeout_enabled FROM intercept_rules WHERE id=$1`, id,
	).Scan(&secs, &act, &timeoutEnabled); err != nil {
		t.Fatalf("读夹具规则 %d: %v", id, err)
	}
	return secs, act, timeoutEnabled
}

func askTimeoutMinTestCountTargets(t *testing.T, d *DB) int64 {
	t.Helper()
	var n int64
	if err := d.QueryRow(
		`SELECT count(*) FROM intercept_rules
 WHERE action='ask' AND timeout_enabled=true AND timeout_seconds > 0 AND timeout_seconds < $1`,
		askTimeoutMinMigrationTargetSeconds,
	).Scan(&n); err != nil {
		t.Fatalf("数迁移目标行: %v", err)
	}
	return n
}

func askTimeoutMinTestGuardValue(t *testing.T, d *DB, key string) string {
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

// askTimeoutMinTestRestoreSetting 按 (原值, 是否存在) 恢复/删除一个设置键。
func askTimeoutMinTestRestoreSetting(t *testing.T, d *DB, key, prev string, prevOK bool) {
	t.Helper()
	if prevOK {
		if err := d.SetSetting(key, prev); err != nil {
			t.Errorf("恢复设置 %s: %v", key, err)
		}
		return
	}
	if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`, key); err != nil {
		t.Errorf("删除设置 %s: %v", key, err)
	}
}

func TestMigrateAskTimeoutMinSecondsRulesAndSettings(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	clearGuards := func() {
		t.Helper()
		if _, err := d.Exec(`DELETE FROM settings WHERE key IN ($1, $2)`,
			askTimeoutMinMigrationRulesGuard, askTimeoutMinMigrationJudgeGuard); err != nil {
			t.Fatalf("清新守卫: %v", err)
		}
	}
	clearGuards()

	prevJudge, prevJudgeOK, err := d.GetSetting(askTimeoutMigrationJudgeKey)
	if err != nil {
		t.Fatalf("读判官键原值: %v", err)
	}
	prevOther, prevOtherOK, err := d.GetSetting("intercept_ask_timeout_seconds")
	if err != nil {
		t.Fatalf("读旁证键原值: %v", err)
	}
	defer func() {
		if _, err := d.Exec(`DELETE FROM intercept_rules WHERE name LIKE $1`,
			askTimeoutMinTestRulePrefix+"%"); err != nil {
			t.Errorf("清理夹具规则: %v", err)
		}
		askTimeoutMinTestRestoreSetting(t, d, askTimeoutMigrationJudgeKey, prevJudge, prevJudgeOK)
		askTimeoutMinTestRestoreSetting(t, d, "intercept_ask_timeout_seconds", prevOther, prevOtherOK)
	}()

	// ---- 规则夹具 ----
	ask9Deny := askTimeoutMinTestInsertRule(t, d, "ask-9-deny", "ask", 9, "deny", true)
	ask5Allow := askTimeoutMinTestInsertRule(t, d, "ask-5-allow", "ask", 5, "allow", true)
	ask0Deny := askTimeoutMinTestInsertRule(t, d, "ask-0-deny", "ask", 0, "deny", true)
	askNegDeny := askTimeoutMinTestInsertRule(t, d, "ask-neg1-deny", "ask", -1, "deny", true)
	ask10Deny := askTimeoutMinTestInsertRule(t, d, "ask-10-deny", "ask", 10, "deny", true)
	deny5 := askTimeoutMinTestInsertRule(t, d, "deny-5", "deny", 5, "deny", true)
	ask5TimeoutOff := askTimeoutMinTestInsertRule(t, d, "ask-5-timeout-off", "ask", 5, "deny", false)

	wantRules := askTimeoutMinTestCountTargets(t, d)
	if wantRules < 2 {
		t.Fatalf("夹具应至少命中 2 条目标行（ask/9 与 ask/5/allow），实测 %d", wantRules)
	}

	if err := d.MigrateAskTimeoutMinSeconds(); err != nil {
		t.Fatalf("迁移: %v", err)
	}

	// 目标行：1..9 收敛到 10；timeout_action 不被改（deny 保持 deny，allow 保持 allow）。
	if secs, act, on := askTimeoutMinTestRuleState(t, d, ask9Deny); secs != 10 || act != "deny" || !on {
		t.Fatalf("ask/9/deny 应迁为 10/deny/true，得到 %d/%q/%v", secs, act, on)
	}
	if secs, act, on := askTimeoutMinTestRuleState(t, d, ask5Allow); secs != 10 || act != "allow" || !on {
		t.Fatalf("ask/5/allow 应迁为 10/allow/true（timeout_action 不动），得到 %d/%q/%v", secs, act, on)
	}
	// <=0 不动（运行时兜底 60，不能反向缩短成 10）。
	if secs, act, _ := askTimeoutMinTestRuleState(t, d, ask0Deny); secs != 0 || act != "deny" {
		t.Fatalf("ask/0/deny 不得被改写，得到 %d/%q", secs, act)
	}
	if secs, act, _ := askTimeoutMinTestRuleState(t, d, askNegDeny); secs != -1 || act != "deny" {
		t.Fatalf("ask/-1/deny 不得被改写，得到 %d/%q", secs, act)
	}
	// 10 与非 ask 不动。
	if secs, act, _ := askTimeoutMinTestRuleState(t, d, ask10Deny); secs != 10 || act != "deny" {
		t.Fatalf("ask/10/deny 应保持 10/deny，得到 %d/%q", secs, act)
	}
	if secs, act, _ := askTimeoutMinTestRuleState(t, d, deny5); secs != 5 || act != "deny" {
		t.Fatalf("非 ask deny/5 不得被改写，得到 %d/%q", secs, act)
	}
	// timeout_enabled=false 不动（无限等待，不读 timeout_seconds）。
	if secs, act, on := askTimeoutMinTestRuleState(t, d, ask5TimeoutOff); secs != 5 || act != "deny" || on {
		t.Fatalf("timeout_enabled=false 的 ask/5 不得被改写，得到 %d/%q/%v", secs, act, on)
	}
	if left := askTimeoutMinTestCountTargets(t, d); left != 0 {
		t.Fatalf("迁移后不应再有 1..9 的生效 ask 行，剩 %d", left)
	}
	if v, want := askTimeoutMinTestGuardValue(t, d, askTimeoutMinMigrationRulesGuard),
		fmt.Sprintf("done:%d", wantRules); v != want {
		t.Fatalf("规则守卫应为 %q，得到 %q", want, v)
	}

	// ---- settings 夹具（逐项重跑，每次清守卫测量迁移本身）----
	settingsCases := []struct {
		name, in, want string
	}{
		{"5 秒钳到 10", "5", "10"},
		{"两侧空白 5 秒钳到 10", " 5 ", "10"},
		{"正号 +5 钳到 10", "+5", "10"},
		{"0 不动（运行时兜底 60）", "0", "0"},
		{"负数 -1 不动（运行时兜底 60）", "-1", "-1"},
		{"空白不动", "", ""},
		{"非数字 abc 不动", "abc", "abc"},
		{"300 不动", "300", "300"},
		{"10 不动", "10", "10"},
	}
	for _, tc := range settingsCases {
		clearGuards()
		if err := d.SetSetting(askTimeoutMigrationJudgeKey, tc.in); err != nil {
			t.Fatalf("%s：预置判官键: %v", tc.name, err)
		}
		if err := d.SetSetting("intercept_ask_timeout_seconds", "5"); err != nil {
			t.Fatalf("%s：预置旁证键: %v", tc.name, err)
		}
		if err := d.MigrateAskTimeoutMinSeconds(); err != nil {
			t.Fatalf("%s：迁移: %v", tc.name, err)
		}
		if got, _, err := d.GetSetting(askTimeoutMigrationJudgeKey); err != nil || got != tc.want {
			t.Fatalf("%s：判官键期望 %q，得到 %q err=%v", tc.name, tc.want, got, err)
		}
		if got, _, err := d.GetSetting("intercept_ask_timeout_seconds"); err != nil || got != "5" {
			t.Fatalf("%s：其他 settings 键不得被改写（期望 \"5\"），得到 %q err=%v", tc.name, got, err)
		}
		if v := askTimeoutMinTestGuardValue(t, d, askTimeoutMinMigrationJudgeGuard); v == "" {
			t.Fatalf("%s：判官守卫未落定", tc.name)
		}
	}
}

// 幂等：新守卫在位时迁移整体 no-op —— 迁移后又出现的 1..9 行/设置绝不被改写。
func TestMigrateAskTimeoutMinSecondsIdempotent(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	if _, err := d.Exec(`DELETE FROM settings WHERE key IN ($1, $2)`,
		askTimeoutMinMigrationRulesGuard, askTimeoutMinMigrationJudgeGuard); err != nil {
		t.Fatalf("清新守卫: %v", err)
	}
	prevJudge, prevJudgeOK, err := d.GetSetting(askTimeoutMigrationJudgeKey)
	if err != nil {
		t.Fatalf("读判官键原值: %v", err)
	}
	defer func() {
		if _, err := d.Exec(`DELETE FROM intercept_rules WHERE name LIKE $1`,
			askTimeoutMinTestRulePrefix+"%"); err != nil {
			t.Errorf("清理夹具规则: %v", err)
		}
		askTimeoutMinTestRestoreSetting(t, d, askTimeoutMigrationJudgeKey, prevJudge, prevJudgeOK)
	}()

	firstID := askTimeoutMinTestInsertRule(t, d, "first", "ask", 5, "deny", true)
	if err := d.SetSetting(askTimeoutMigrationJudgeKey, "5"); err != nil {
		t.Fatalf("预置判官键: %v", err)
	}
	wantRules := askTimeoutMinTestCountTargets(t, d)
	if wantRules < 1 {
		t.Fatalf("夹具应至少命中 1 条目标行，实测 %d", wantRules)
	}
	if err := d.MigrateAskTimeoutMinSeconds(); err != nil {
		t.Fatalf("首次迁移: %v", err)
	}
	if secs, _, _ := askTimeoutMinTestRuleState(t, d, firstID); secs != 10 {
		t.Fatalf("首次迁移后应为 10，得到 %d", secs)
	}
	if v, _, _ := d.GetSetting(askTimeoutMigrationJudgeKey); v != "10" {
		t.Fatalf("首次迁移后判官键应为 \"10\"，得到 %q", v)
	}
	if v, want := askTimeoutMinTestGuardValue(t, d, askTimeoutMinMigrationRulesGuard),
		fmt.Sprintf("done:%d", wantRules); v != want {
		t.Fatalf("规则守卫应为 %q，得到 %q", want, v)
	}
	if v := askTimeoutMinTestGuardValue(t, d, askTimeoutMinMigrationJudgeGuard); v != "done:1" {
		t.Fatalf("判官守卫应为 done:1，得到 %q", v)
	}

	// 守卫在位后新增的 1..9 行 + 写回 "5"：都不许再改，守卫值也不被覆盖。
	lateID := askTimeoutMinTestInsertRule(t, d, "late", "ask", 5, "deny", true)
	if err := d.SetSetting(askTimeoutMigrationJudgeKey, "5"); err != nil {
		t.Fatalf("回写判官键: %v", err)
	}
	if err := d.MigrateAskTimeoutMinSeconds(); err != nil {
		t.Fatalf("重跑迁移: %v", err)
	}
	if secs, _, _ := askTimeoutMinTestRuleState(t, d, lateID); secs != 5 {
		t.Fatalf("守卫在位时新增的 ask/5 行不得被改写，得到 %d", secs)
	}
	if v, _, _ := d.GetSetting(askTimeoutMigrationJudgeKey); v != "5" {
		t.Fatalf("守卫在位时判官键不得被改写，得到 %q", v)
	}
	if v, want := askTimeoutMinTestGuardValue(t, d, askTimeoutMinMigrationRulesGuard),
		fmt.Sprintf("done:%d", wantRules); v != want {
		t.Fatalf("规则守卫值不应被第二次运行覆盖：期望 %q，得到 %q", want, v)
	}
}
