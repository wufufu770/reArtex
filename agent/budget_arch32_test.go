package agent

// ARCH-3.2 红断言（Agent 层）：三档门槛在二级扩展工具边界逐级放宽，
// 始终不削弱 1.6 全局冻结与意图 token 预算 fail-closed。

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func arch32TestBudgetSetup(t *testing.T) (*db.DB, string) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("DSN: %v", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	prev, had := os.LookupEnv(db.ExpansionTierEnvKey)
	_ = os.Unsetenv(db.ExpansionTierEnvKey)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(db.ExpansionTierEnvKey, prev)
		} else {
			_ = os.Unsetenv(db.ExpansionTierEnvKey)
		}
	})
	keyPrev, keyHad, err := pg.GetSetting(db.ExpansionTierSettingKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if keyHad {
			_ = pg.SetSetting(db.ExpansionTierSettingKey, keyPrev)
		} else {
			_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, db.ExpansionTierSettingKey)
		}
		_, _, _ = db.RefreshExpansionTier(nil)
	})
	_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, db.ExpansionTierSettingKey)
	if _, _, err := db.InitExpansionTier(pg); err != nil {
		t.Fatal(err)
	}
	// 隔离全局预算：避免同包既有 1.6 冻结用例残留影响当前档位断言（不改变其判定）。
	_ = pg.DeleteTokenBudget(db.BudgetScopeGlobal, "", db.BudgetPeriodPerTask)
	t.Cleanup(func() {
		_ = pg.DeleteTokenBudget(db.BudgetScopeGlobal, "", db.BudgetPeriodPerTask)
	})
	return pg, "arch32-agent"
}

func TestArch32StrictManualBlocksSecondaryExpansionOnly(t *testing.T) {
	pg, taskID := arch32TestBudgetSetup(t)
	if got := db.CachedExpansionTier(); got != db.ExpansionTierStrictManual {
		t.Fatalf("缺省应 strict_manual，得到 %q", got)
	}
	r := NewBudgetRunner(nil, pg, &IntentBudget{TaskID: taskID, TokenLimit: 1000}, 0, time.Now())
	block, msg, _ := r.PreToolUse(t.Context(), "add_intent", []byte(`{"summary":"派生新意图"}`))
	if !block || !strings.Contains(msg, "strict_manual") {
		t.Fatalf("strict_manual 必须拦自动二级扩展: block=%v msg=%q", block, msg)
	}
	block, msg, _ = r.PreToolUse(t.Context(), "record_fact", []byte(`{"summary":"记账"}`))
	if block {
		t.Fatalf("非二级扩展工具不应被拦: %q", msg)
	}
}

func TestArch32GuardedAutoRequiresAllFourConditions(t *testing.T) {
	pg, taskID := arch32TestBudgetSetup(t)
	if _, err := db.SetExpansionTier(pg, db.ExpansionTierGuardedAuto); err != nil {
		t.Fatal(err)
	}
	in := []byte(`{"request":"POST /api/login HTTP/1.1\r\nHost: x\r\n\r\npassword=1"}`)
	noProgress := false
	r := NewBudgetRunner(nil, pg, &IntentBudget{TaskID: taskID, TokenLimit: 1000}, 0, time.Now())
	r.NoProgress = func() bool { return noProgress }

	// 缺无进展门槛 → 拒绝。
	block, msg, _ := r.PreToolUse(t.Context(), "webfuzz_replay", in)
	if !block || !strings.Contains(msg, "progress_stall_required") {
		t.Fatalf("guarded_auto 缺无进展门槛应拒绝: block=%v msg=%q", block, msg)
	}
	// 满足无进展 + 高价值 + 预算充足 + 共享缓存未命中 → 放行。
	noProgress = true
	block, msg, _ = r.PreToolUse(t.Context(), "webfuzz_replay", in)
	if block {
		t.Fatalf("guarded_auto 四条件满足应放行: %q", msg)
	}
	// 非高价值接口 → 拒绝。
	block, msg, _ = r.PreToolUse(t.Context(), "webfuzz_replay", []byte(`{"request":"GET /static/a.html HTTP/1.1\r\nHost: x\r\n\r\n"}`))
	if !block || !strings.Contains(msg, "high_value_required") {
		t.Fatalf("guarded_auto 缺高价值门应拒绝: block=%v msg=%q", block, msg)
	}
}

func TestArch32FullAutoStillRespectsFreezeAndTokenBudget(t *testing.T) {
	pg, taskID := arch32TestBudgetSetup(t)
	if _, err := db.SetExpansionTier(pg, db.ExpansionTierFullAuto); err != nil {
		t.Fatal(err)
	}
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeGlobal, TaskID: "", Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTokenBudget(db.BudgetScopeGlobal, "", db.BudgetPeriodPerTask) })
	task, err := pg.CreateTask("arch32 full_auto 冻结测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	rid, err := pg.ReserveTaskBudget(strconv.FormatInt(task.ID, 10), 700, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SettleTaskBudget(rid, 700); err != nil {
		t.Fatal(err)
	}
	r := NewBudgetRunner(nil, pg, &IntentBudget{TaskID: taskID, TokenLimit: 1000}, 0, time.Now())
	globalFrozen, err := pg.GlobalExpansionFrozen()
	if err != nil || !globalFrozen {
		t.Fatalf("全局池应冻结: %v %v", globalFrozen, err)
	}
	block, msg, _ := r.PreToolUse(t.Context(), "add_intent", []byte(`{"summary":"x"}`))
	if !block || !strings.Contains(msg, "二级扩展已冻结") {
		t.Fatalf("full_auto 不得放宽 1.6 冻结: block=%v msg=%q", block, msg)
	}

	// 全局预算恢复但本意图 token 耗尽 → 仍按 1.6/H-05 冻结。
	_ = pg.DeleteTokenBudget(db.BudgetScopeGlobal, "", db.BudgetPeriodPerTask)
	frozenRunner := NewBudgetRunner(nil, pg,
		&IntentBudget{TaskID: taskID, TokenLimit: 100, WarnRatio: 0.8, UsedTokens: 120, Frozen: true}, 0, time.Now())
	block, msg, _ = frozenRunner.PreToolUse(t.Context(), "record_fact", nil)
	if !block || !strings.Contains(msg, "预算已耗尽") {
		t.Fatalf("意图预算冻结不得放宽: block=%v msg=%q", block, msg)
	}
}

func TestArch32InvalidTierFailClosesToStrictManual(t *testing.T) {
	pg, taskID := arch32TestBudgetSetup(t)
	if err := pg.SetSetting(db.ExpansionTierSettingKey, "everything_goes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.InitExpansionTier(pg); err != nil {
		t.Fatal(err)
	}
	r := NewBudgetRunner(nil, pg, &IntentBudget{TaskID: taskID, TokenLimit: 1000}, 0, time.Now())
	block, msg, _ := r.PreToolUse(t.Context(), "edge_dispatch", []byte(`{"cell":"c1"}`))
	if !block || !strings.Contains(msg, "strict_manual") {
		t.Fatalf("非法档位必须 fail-closed 到 strict_manual: block=%v msg=%q", block, msg)
	}
}
