package db

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// 任务 1.6 钉断言：任务级 reserve_budget 三段式 + 10% 收尾缓冲 + 全局扩展冻结。

func taskBudgetTestSetup(t *testing.T, budget int64) (string, *DB) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTask("任务预算测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := fmt.Sprintf("%d", task.ID)
	if err := d.SetTokenBudget(TokenBudget{
		Scope: BudgetScopeTask, TaskID: taskID, Period: BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设任务预算: %v", err)
	}
	return taskID, d
}

func TestReserveTaskBudgetConcurrentNeverExceedsMainPool(t *testing.T) {
	const budget = int64(1000)
	taskID, d := taskBudgetTestSetup(t, budget)
	if avail := AvailableBudget(budget); avail != 900 || FinalizationBuffer(budget) != 100 {
		t.Fatalf("10%% 缓冲口径不对: avail=%d buffer=%d", avail, FinalizationBuffer(budget))
	}

	const workers = 10
	const each = int64(200)
	var wg sync.WaitGroup
	okCount := 0
	var mu sync.Mutex
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, err := d.ReserveTaskBudget(taskID, each, QuotaPurposeExecution)
			errs[i] = err
			if err == nil {
				mu.Lock()
				okCount++
				mu.Unlock()
				if id <= 0 {
					t.Errorf("成功预扣必须返回 id")
				}
			}
		}(i)
	}
	wg.Wait()
	if int64(okCount)*each > AvailableBudget(budget) {
		t.Fatalf("并发预扣击穿主池: 成功 %d × %d = %d > %d", okCount, each, int64(okCount)*each, AvailableBudget(budget))
	}
	if okCount < 4 {
		t.Fatalf("并发预扣应至少放进 4 个（主池 900 可容纳 4×200）: got %d, errs=%v", okCount, errs)
	}
}

func TestReserveTaskBudgetSettleReconcilesActual(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	id, err := d.ReserveTaskBudget(taskID, 500, QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("预扣: %v", err)
	}
	if err := d.SettleTaskBudget(id, 120); err != nil {
		t.Fatalf("按真实消耗结算（小于估算）: %v", err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 120 || snap.ReservedTokens != 0 {
		t.Fatalf("退多补少不对: consumed=%d reserved=%d", snap.ConsumedTokens, snap.ReservedTokens)
	}
	// 实际大于估算也要照记，不裁剪。
	id2, err := d.ReserveTaskBudget(taskID, 100, QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("二次预扣: %v", err)
	}
	if err := d.SettleTaskBudget(id2, 300); err != nil {
		t.Fatalf("超估算结算: %v", err)
	}
	snap, err = d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 420 || snap.ReservedTokens != 0 {
		t.Fatalf("超估算不得裁剪: consumed=%d reserved=%d", snap.ConsumedTokens, snap.ReservedTokens)
	}
}

func TestReserveTaskBudgetFinalizationUsesBufferWhenMainExhausted(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	// 用满主池 90%（900），预算耗尽 ⇒ 常规执行预扣必须拒绝。
	id, err := d.ReserveTaskBudget(taskID, 900, QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := d.SettleTaskBudget(id, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}
	if _, err := d.ReserveTaskBudget(taskID, 50, QuotaPurposeExecution); !errors.Is(err, ErrTaskBudgetExceeded) {
		t.Fatalf("主池耗尽应拒绝常规执行预扣，got=%v", err)
	}
	// 10% 收尾缓冲（100）仍能支撑终态总结/证据整理/报告导出。
	finID, err := d.ReserveTaskBudget(taskID, 60, QuotaPurposeFinalization)
	if err != nil {
		t.Fatalf("预算耗尽时收尾缓冲应可用: %v", err)
	}
	if err := d.SettleTaskBudget(finID, 45); err != nil {
		t.Fatalf("收尾结算: %v", err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 900 || snap.BufferConsumedTokens != 45 {
		t.Fatalf("缓冲与执行账目必须分离: consumed=%d bufferConsumed=%d", snap.ConsumedTokens, snap.BufferConsumedTokens)
	}
}

func TestSweepExpiredTaskBudgetReservations(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	if _, err := d.ReserveTaskBudget(taskID, 100, QuotaPurposeExecution); err != nil {
		t.Fatalf("预扣: %v", err)
	}
	// 过期未结 ⇒ 清扫器释放。
	n, err := d.SweepExpiredTaskBudgetReservations(time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("清扫: %v", err)
	}
	if n < 1 {
		t.Fatalf("应至少清扫 1 条过期预扣，got=%d", n)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 0 || snap.ConsumedTokens != 0 {
		t.Fatalf("未派发预扣清扫后应整块释放: %+v", snap)
	}
}

func TestGlobalExpansionFrozenAfterBufferDeduction(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	budget := int64(1000)
	if err := d.SetTokenBudget(TokenBudget{
		Scope: BudgetScopeGlobal, TaskID: "", Period: BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设全局预算: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTokenBudget(BudgetScopeGlobal, "", BudgetPeriodPerTask) })

	task, err := d.CreateTask("全局冻结测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := fmt.Sprintf("%d", task.ID)

	// 扣 10% 缓冲后可用池 900；消耗 ≥75% 可用池（剩余 <25%）即冻结二级扩展。
	id, err := d.ReserveTaskBudget(taskID, 700, QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("预扣: %v", err)
	}
	if err := d.SettleTaskBudget(id, 700); err != nil {
		t.Fatalf("结算: %v", err)
	}
	frozen, err := d.GlobalExpansionFrozen()
	if err != nil {
		t.Fatalf("全局冻结判定: %v", err)
	}
	if !frozen {
		t.Fatal("可用池剩余 200/900 (<25%) 应冻结二级扩展")
	}
	// 50%/80% 预警与冻结同一口径（基于扣缓冲后的可用池）。
	levels := BudgetThresholdLevels(budget, budget-700)
	if !strings.Contains(strings.Join(levels, ","), "50") {
		t.Fatalf("消耗 700/900 应触发 50%% 预警档: %v", levels)
	}
}

func TestGroupQuotaFinalizationUsesBufferWhenMainExhausted(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	gid := quotaTestGroup(t, d)
	if err := d.SetGroupQuotaBudget(gid, 1000); err != nil {
		t.Fatalf("设群组预算: %v", err)
	}
	id, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: "g-main-1", Tokens: 900})
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if _, err := d.SettleGroupQuota(id, QuotaUsage{TotalTokens: 900}); err != nil {
		t.Fatalf("主池结算: %v", err)
	}
	if _, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: "g-main-2", Tokens: 50}); !errors.Is(err, ErrQuotaBudgetExceeded) {
		t.Fatalf("主池耗尽后常规预扣应拒绝: %v", err)
	}
	finID, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: "g-fin-1", Tokens: 60, Purpose: QuotaPurposeFinalization})
	if err != nil {
		t.Fatalf("收尾缓冲应可用: %v", err)
	}
	if _, err := d.SettleGroupQuota(finID, QuotaUsage{TotalTokens: 45}); err != nil {
		t.Fatalf("收尾结算: %v", err)
	}
}

func TestBudgetThresholdLevelsUnified(t *testing.T) {
	// budget=1000 ⇒ buffer=100, 可用池=900；剩余 ≤450 ⇒ 50%，≤180 ⇒ 80%，<225 ⇒ freeze。
	lv := BudgetThresholdLevels(1000, 1000-500) // 可用池剩 400（消耗 55.6%）
	if len(lv) != 1 || !containsLevel(lv, "50") {
		t.Fatalf("剩余 400/900 档位不对: %v", lv)
	}
	lv2 := BudgetThresholdLevels(1000, 1000-850) // 可用池剩 50（消耗 94.4%）
	if !containsLevel(lv2, "50") || !containsLevel(lv2, "80") || !containsLevel(lv2, "freeze") {
		t.Fatalf("剩余 50/900 应同时触发 50/80/freeze: %v", lv2)
	}
}

func containsLevel(levels []string, want string) bool {
	for _, l := range levels {
		if l == want {
			return true
		}
	}
	return false
}
