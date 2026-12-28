package agent

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 任务 1.6：全局可用池扣 10% 缓冲后 <25% 冻结二级扩展，但收尾工具仍放行。
func TestBudgetRunnerFreezesSecondaryExpansionWhenGlobalPoolLow(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("DSN: %v", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer pg.Close()
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeGlobal, TaskID: "", Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设全局预算: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTokenBudget(db.BudgetScopeGlobal, "", db.BudgetPeriodPerTask) })
	task, err := pg.CreateTask("二级扩展冻结测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	taskID := strconv.FormatInt(task.ID, 10)
	// 主池 900：消耗 700 ⇒ 可用池剩 200/900 (<25%) ⇒ 冻结二级扩展。
	id, err := pg.ReserveTaskBudget(taskID, 700, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("预扣: %v", err)
	}
	if err := pg.SettleTaskBudget(id, 700); err != nil {
		t.Fatalf("结算: %v", err)
	}

	r := NewBudgetRunner(nil, pg, &IntentBudget{TaskID: taskID, TokenLimit: 1000, WarnRatio: 0.8}, 0, task.CreatedAt)
	block, msg, _ := r.PreToolUse(t.Context(), "add_intent", []byte(`{"summary":"x"}`))
	if !block || !strings.Contains(msg, "二级扩展已冻结") {
		t.Fatalf("全局池不足应冻结 add_intent: block=%v msg=%q", block, msg)
	}
	block, _, _ = r.PreToolUse(t.Context(), "record_fact", []byte(`{"summary":"x"}`))
	if block {
		t.Fatal("收尾/记账工具不应被二级扩展冻结误拦")
	}
}
