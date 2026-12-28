package db

import (
	"bytes"
	"errors"
	"log"
	"strconv"
	"strings"
	"testing"
)

// P1-12 / P1-13 旧语义开关钉断言：默认仍是架构 1.6 硬拦截 + 90% 执行池 +
// 10% 终态缓冲；仅显式开启 ARTEX_LEGACY_BUDGET_WARN_ONLY=1（或 settings 键）
// 才恢复旧口径：token_budgets 只告警不拦截、群组执行池 100%、终态不另留缓冲；
// 非法值一律 fail-closed 到新语义。

const (
	legacyBudgetWarnOnlyEnvKey     = "ARTEX_LEGACY_BUDGET_WARN_ONLY"
	legacyBudgetWarnOnlySettingKey = "legacy_budget_warn_only"
)

func TestLegacyBudgetTaskBypassWarnOnly(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)

	// 默认新语义：主池 900 用尽后常规执行预扣硬拒绝。
	id, err := d.ReserveTaskBudget(taskID, 900, QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := d.SettleTaskBudget(id, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}
	if _, err := d.ReserveTaskBudget(taskID, 50, QuotaPurposeExecution); !errors.Is(err, ErrTaskBudgetExceeded) {
		t.Fatalf("默认档位主池耗尽必须硬拒绝，got=%v", err)
	}

	t.Setenv(legacyBudgetWarnOnlyEnvKey, "1")
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	// 显式旧语义：token_budgets 耗尽仍放行，只记预警（不预扣、不拦截）。
	legacyID, err := d.ReserveTaskBudget(taskID, 50, QuotaPurposeExecution)
	if err != nil || legacyID != 0 {
		t.Fatalf("旧语义应放行且不留预扣，got id=%d err=%v", legacyID, err)
	}
	warn := buf.String()
	if !strings.Contains(warn, "旧语义") || !strings.Contains(warn, "预警") {
		t.Fatalf("旧语义放行必须记预警日志，got=%q", warn)
	}
	if buf := FinalizationBuffer(1000); buf != 0 {
		t.Fatalf("旧语义不得另留 10%% 终态缓冲，got=%d", buf)
	}
	if avail := AvailableBudget(1000); avail != 1000 {
		t.Fatalf("旧语义可用池应回归 100%%，got=%d", avail)
	}
	lv := BudgetThresholdLevels(1000, 150)
	if containsLevel(lv, "freeze") || !containsLevel(lv, "80") || !containsLevel(lv, "50") {
		t.Fatalf("旧语义阈值应按全量预算报 50/80 且不报 freeze，got=%v", lv)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.BufferTokens != 0 || snap.AvailableTokens != 1000 {
		t.Fatalf("旧语义任务快照应无缓冲且可用池=1000: %+v", snap)
	}
}

func TestLegacyBudgetGroupPoolFullAndNoDrainingBypass(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	gid := quotaTestGroup(t, d)
	if err := d.SetGroupQuotaBudget(gid, 1000); err != nil {
		t.Fatalf("设群组预算: %v", err)
	}
	t.Setenv(legacyBudgetWarnOnlyEnvKey, "1")

	// 旧语义：群组执行池回到 100%，1000 tokens 一次预扣必须成功。
	id, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: "legacy-g-1", Tokens: 1000})
	if err != nil {
		t.Fatalf("旧语义群组执行池应回归 100%%: %v", err)
	}
	if _, err := d.SettleGroupQuota(id, QuotaUsage{TotalTokens: 1000}); err != nil {
		t.Fatalf("结算: %v", err)
	}
	if _, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: "legacy-g-2", Tokens: 1}); !errors.Is(err, ErrQuotaBudgetExceeded) {
		t.Fatalf("100%% 用尽后必须拒绝，got=%v", err)
	}
	// 旧语义没有「draining 收尾缓冲」通道：任意用途都拒绝。
	if err := d.SetGroupQuotaState(gid, QuotaStateDraining); err != nil {
		t.Fatalf("设 draining: %v", err)
	}
	if _, err := d.ReserveGroupQuota(gid, QuotaReservation{
		RequestID: "legacy-g-fin", Tokens: 10, Purpose: QuotaPurposeFinalization,
	}); !errors.Is(err, ErrQuotaStateNotActive) {
		t.Fatalf("旧语义 draining 下终态用途也不得放行，got=%v", err)
	}
}

func TestLegacyBudgetSettingsKeyEnablesAndInvalidValuesFailClosed(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	gid := quotaTestGroup(t, d)
	if err := d.SetGroupQuotaBudget(gid, 1000); err != nil {
		t.Fatalf("设群组预算: %v", err)
	}
	t.Cleanup(func() { _ = d.SetSetting(legacyBudgetWarnOnlySettingKey, "") })

	// settings 显式开启旧语义。
	if err := d.SetSetting(legacyBudgetWarnOnlySettingKey, "1"); err != nil {
		t.Fatalf("写 settings: %v", err)
	}
	id, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: "legacy-s-1", Tokens: 1000})
	if err != nil {
		t.Fatalf("settings=1 应恢复 100%% 执行池: %v", err)
	}
	if _, err := d.SettleGroupQuota(id, QuotaUsage{TotalTokens: 1000}); err != nil {
		t.Fatalf("结算: %v", err)
	}

	// 非法 settings 值：fail-closed 回新语义（90%/10%，draining 收尾缓冲仍在）。
	// 新开一组未消耗的群组，避免上一组的 1000 消耗挤掉收尾缓冲。
	gid2 := quotaTestGroup(t, d)
	if err := d.SetGroupQuotaBudget(gid2, 1000); err != nil {
		t.Fatalf("设群组预算: %v", err)
	}
	if err := d.SetSetting(legacyBudgetWarnOnlySettingKey, "yes"); err != nil {
		t.Fatalf("写非法 settings: %v", err)
	}
	mainID, err := d.ReserveGroupQuota(gid2, QuotaReservation{RequestID: "new-s-main", Tokens: 900})
	if err != nil {
		t.Fatalf("新语义 90%% 主池预扣: %v", err)
	}
	if _, err := d.SettleGroupQuota(mainID, QuotaUsage{TotalTokens: 900}); err != nil {
		t.Fatalf("结算: %v", err)
	}
	if _, err := d.ReserveGroupQuota(gid2, QuotaReservation{RequestID: "new-s-1", Tokens: 50}); !errors.Is(err, ErrQuotaBudgetExceeded) {
		t.Fatalf("非法 settings 必须回新语义硬拦截，got=%v", err)
	}
	if err := d.SetGroupQuotaState(gid2, QuotaStateDraining); err != nil {
		t.Fatalf("设 draining: %v", err)
	}
	finID, err := d.ReserveGroupQuota(gid2, QuotaReservation{
		RequestID: "new-s-fin", Tokens: 60, Purpose: QuotaPurposeFinalization,
	})
	if err != nil {
		t.Fatalf("新语义 draining 收尾缓冲应可用: %v", err)
	}
	if _, err := d.SettleGroupQuota(finID, QuotaUsage{TotalTokens: 45}); err != nil {
		t.Fatalf("收尾结算: %v", err)
	}

	// 非法 env 即使 settings=1 也必须 fail-closed 到新语义。
	if err := d.SetSetting(legacyBudgetWarnOnlySettingKey, "1"); err != nil {
		t.Fatalf("写 settings: %v", err)
	}
	t.Setenv(legacyBudgetWarnOnlyEnvKey, "bogus")
	if _, err := d.ReserveGroupQuota(gid2, QuotaReservation{RequestID: "new-e-1", Tokens: 10}); !errors.Is(err, ErrQuotaStateNotActive) {
		t.Fatalf("非法 env 必须锁死新语义（draining 拒绝常规执行），got=%v", err)
	}
}

func TestLegacyBudgetGlobalExpansionNoFreeze(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	budget := int64(1000)
	if err := d.SetTokenBudget(TokenBudget{
		Scope: BudgetScopeGlobal, TaskID: "", Period: BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设全局预算: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTokenBudget(BudgetScopeGlobal, "", BudgetPeriodPerTask) })
	task, err := d.CreateTask("旧语义全局冻结测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := strconv.FormatInt(task.ID, 10)

	// 默认新语义：消耗 700 后全局可用池剩 200/900 <25% ⇒ 冻结。
	id, err := d.ReserveTaskBudget(taskID, 700, QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("预扣: %v", err)
	}
	if err := d.SettleTaskBudget(id, 700); err != nil {
		t.Fatalf("结算: %v", err)
	}
	if frozen, err := d.GlobalExpansionFrozen(); err != nil || !frozen {
		t.Fatalf("默认档位应冻结二级扩展，frozen=%v err=%v", frozen, err)
	}

	t.Setenv(legacyBudgetWarnOnlyEnvKey, "1")
	g, err := d.GlobalBudgetSnapshot()
	if err != nil {
		t.Fatalf("全局快照: %v", err)
	}
	if g.Buffer != 0 || g.Available != 1000 || g.Frozen {
		t.Fatalf("旧语义全局池应无缓冲/无 25%% 冻结: %+v", g)
	}
	if frozen, err := d.GlobalExpansionFrozen(); err != nil || frozen {
		t.Fatalf("旧语义不应冻结二级扩展，frozen=%v err=%v", frozen, err)
	}
}
