package server

// G-06 Token 预算——调度器小时告警作业（卡面验收 2）：限额 1000 跑满 800 出现
// 80% 告警、跑满 1000 出现 100% 严重告警；同档去重（warn 已报不再报）、
// warn→critical 升档再报。告警落审计链（audit_events）+ 日志。

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
)

var budgetSweepSeq atomic.Int64

func TestTokenBudgetSweepWarnThenCritical(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("llm_usage: %v", err)
	}
	if err := pg.EnsureTokenBudgetSchema(); err != nil {
		t.Fatalf("token_budgets: %v", err)
	}
	// 测试隔离：清全局行（兜底路径会把无关任务卷进来）。
	_, _ = pg.Exec(`DELETE FROM token_budgets WHERE scope='global'`)
	t.Cleanup(func() { pg.Exec(`DELETE FROM token_budgets WHERE scope='global'`) })

	taskID := strconv.FormatInt(96_000_000_0000+budgetSweepSeq.Add(1), 10)
	t.Cleanup(func() {
		pg.Exec(`DELETE FROM token_budgets WHERE task_id=$1`, taskID)
		pg.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, taskID)
		pg.Exec(`DELETE FROM sched_state WHERE key=$1`, budgetAlertStateKey("task", taskID, "per_task"))
	})

	// 预算：任务级 per_task 限额 1000（告警线默认 0.8）。
	lim := int64(1000)
	if err := pg.SetTokenBudget(pgdb.TokenBudget{Scope: pgdb.BudgetScopeTask, TaskID: taskID, TokenLimit: &lim}); err != nil {
		t.Fatalf("set budget: %v", err)
	}

	// 跑满 800（4×(150+50)）→ sweep → budget.warn 恰好 1 条。
	for i := 0; i < 4; i++ {
		if err := pg.InsertLLMUsage(&pgdb.LLMUsage{TaskID: taskID, Worker: "worker", Model: "m",
			ProfileName: "p", InputTokens: 150, OutputTokens: 50, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	sc := newScheduler(s)
	_ = pg.SetSchedState(schedKeyTokenBudgetSweep, "0")
	sc.sweepTokenBudgets()
	if got := countBudgetAlerts(t, pg, taskID, "budget.warn"); got != 1 {
		t.Fatalf("跑满 800 应发 1 条 budget.warn: %d", got)
	}

	// 同档重复：水位清零再跑（绕过节流）→ 不再重复告警。
	_ = pg.SetSchedState(schedKeyTokenBudgetSweep, "0")
	sc.sweepTokenBudgets()
	if got := countBudgetAlerts(t, pg, taskID, "budget.warn"); got != 1 {
		t.Fatalf("同档应去重（仍 1 条 warn）: %d", got)
	}

	// 节流：水位拨到「刚跑过」→ 零动作；拨远 → 跑但同档仍去重。
	sc.now = func() time.Time { return time.Now().Add(-2 * time.Hour) } // 水位刚写过 → 节流
	sc.sweepTokenBudgets()
	if got := countBudgetAlerts(t, pg, taskID, "budget.warn"); got != 1 {
		t.Fatalf("节流窗口内不应有动作: %d", got)
	}
	sc.now = func() time.Time { return time.Now().Add(2 * time.Hour) } // 到点 → 跑但同档去重
	sc.sweepTokenBudgets()
	if got := countBudgetAlerts(t, pg, taskID, "budget.warn"); got != 1 {
		t.Fatalf("节流窗口外同档仍应去重: %d", got)
	}

	// 跑满 1000（再 +200）→ 升档 critical。
	if err := pg.InsertLLMUsage(&pgdb.LLMUsage{TaskID: taskID, Worker: "worker", Model: "m",
		ProfileName: "p", InputTokens: 100, OutputTokens: 100, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	_ = pg.SetSchedState(schedKeyTokenBudgetSweep, "0")
	sc.sweepTokenBudgets()
	if got := countBudgetAlerts(t, pg, taskID, "budget.critical"); got != 1 {
		t.Fatalf("跑满 1000 应升档 1 条 budget.critical: %d", got)
	}

	// 回落：清用量与告警水位 → 下轮 ok 清水位，不再发新告警
	//（warn/critical 各保持历史 1 条）。
	pg.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, taskID)
	pg.Exec(`DELETE FROM sched_state WHERE key=$1`, budgetAlertStateKey("task", taskID, "per_task"))
	_ = pg.SetSchedState(schedKeyTokenBudgetSweep, "0")
	sc.sweepTokenBudgets()
	if got := countBudgetAlerts(t, pg, taskID, "budget.warn"); got != 1 {
		t.Fatalf("回落后 warn 应保持 1 条: %d", got)
	}
	if got := countBudgetAlerts(t, pg, taskID, "budget.critical"); got != 1 {
		t.Fatalf("回落后 critical 应保持 1 条: %d", got)
	}
}

// countBudgetAlerts 数某任务某档位的审计链告警（reason 含任务 id；audit_events
// 直查是仓内测试惯例——breaker_test/chat_group_state_test 同款）。
func countBudgetAlerts(t *testing.T, pg *pgdb.DB, taskID, action string) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE action=$1 AND tool_name='token-budget' AND reason LIKE '%'||$2||'%'`, action, taskID).Scan(&n); err != nil {
		t.Fatalf("读审计链: %v", err)
	}
	return n
}
