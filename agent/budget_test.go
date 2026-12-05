package agent

// H-05 每意图软预算测试：预算装载（任务级优先/无预算 nil）、80% 一次提示、
// 100% 冻结+最终综合注入、终态改写、意图窗口用量口径、配置改动即时生效。
// 拦截判定只看 token：夹具不配任何单价——仍被冻结即卡面验收 2（成本 0 不绕过）。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

func budgetTestTokenLimit(v int64) *int64 { return &v }

// insertBudgetUsage 向 llm_usage 插一条指定 exploration 的用量行（ts=now），
// 返回清理函数。exploration_id 直接落列（与 llmrec 的 INSERT 形态一致）。
func insertBudgetUsage(t *testing.T, pg *db.DB, expID int64, inTok, outTok int) func() {
	t.Helper()
	if err := pg.InsertLLMUsage(&db.LLMUsage{TaskID: fmt.Sprintf("budget_%d", expID),
		ExplorationID: expID,
		Worker:        "worker", Model: "m", ProfileName: "budget-test",
		InputTokens: inTok, OutputTokens: outTok, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	return func() {
		pg.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, fmt.Sprintf("budget_%d", expID))
	}
}

func TestIntentUsageSinceWindow(t *testing.T) {
	pg := testDB(t)
	expID := time.Now().UnixNano() % 1_000_000_000
	cleanup := insertBudgetUsage(t, pg, expID, 300, 100) // 总量 400
	defer cleanup()

	used, turns, err := pg.IntentUsageSince(expID, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if used != 400 || turns != 1 {
		t.Fatalf("窗口总量应为 400（input+output，缓存不重复加）1 轮，得到 %d/%d", used, turns)
	}
	// 未来窗口起点 ⇒ 不计（ts >= since）。
	if used, _, _ := pg.IntentUsageSince(expID, time.Now().Add(time.Hour)); used != 0 {
		t.Fatalf("未来起点应为 0，得到 %d", used)
	}
}

func TestLoadIntentBudgetMissingAndConfigured(t *testing.T) {
	pg := testDB(t)
	// 无预算行 ⇒ nil（runner 不挂，零开销）。
	if b := LoadIntentBudget(pg, time.Now().UnixNano()%1_000_000); b != nil {
		t.Fatalf("无预算应返回 nil，得到 %+v", b)
	}
	// 配了任务级预算 ⇒ 读到 limit/warn。
	taskID := time.Now().UnixNano() % 1_000_000
	if err := pg.SetTokenBudget(db.TokenBudget{Scope: "task",
		TaskID:     fmt.Sprintf("%d", taskID),
		Period:     db.BudgetPeriodPerTask,
		TokenLimit: budgetTestTokenLimit(1000), WarnRatio: 0.8}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.DeleteTokenBudget("task", fmt.Sprintf("%d", taskID), db.BudgetPeriodPerTask) })
	b := LoadIntentBudget(pg, taskID)
	if b == nil || b.TokenLimit != 1000 || b.WarnRatio != 0.8 {
		t.Fatalf("应读到预算 1000/0.8，得到 %+v", b)
	}
	// operator 改配置：新意图立即按新值执行（再次 Load 即新值）；旧实例不受影响
	//（卡面验收 3）。
	if err := pg.SetTokenBudget(db.TokenBudget{Scope: "task",
		TaskID: fmt.Sprintf("%d", taskID), Period: db.BudgetPeriodPerTask,
		TokenLimit: budgetTestTokenLimit(2000), WarnRatio: 0.8}); err != nil {
		t.Fatal(err)
	}
	b2 := LoadIntentBudget(pg, taskID)
	if b2 == nil || b2.TokenLimit != 2000 {
		t.Fatalf("配置改动后新意图应按新值执行，得到 %+v", b2)
	}
	if b.TokenLimit != 1000 {
		t.Fatalf("旧意图实例应不受影响（1000），得到 %d", b.TokenLimit)
	}
}

func TestBudgetRunnerWarnFreezeAndSynthesis(t *testing.T) {
	pg := testDB(t)
	expID := time.Now().UnixNano() % 1_000_000_000
	cleanup := insertBudgetUsage(t, pg, expID, 500, 300) // 800
	defer cleanup()

	b := &IntentBudget{TaskID: "t", TokenLimit: 1000, WarnRatio: 0.8}
	inner := &stubHookRunner{}
	r := NewBudgetRunner(inner, pg, b, expID, time.Now().Add(-time.Hour))

	// 80% 线（800/1000，ratio>=warn 含等号）：Stop 边界置位 Warned、不冻结、
	// 不注入（强留只在 100%）。
	prevent, blocking, _ := r.Stop(context.Background(), []llm.Message{})
	if prevent || len(blocking) != 0 {
		t.Fatalf("80%% 只置位不强续: %v %v", prevent, blocking)
	}
	if !b.Warned || b.Frozen {
		t.Fatalf("过 warn 线应置位 Warned 不冻结——Warned=%v Frozen=%v", b.Warned, b.Frozen)
	}
	// 工具边界交付 80% 提示（一次）。
	block, msg, _ := r.PreToolUse(context.Background(), "Bash", nil)
	if !block || !strings.Contains(msg, "80%") {
		t.Fatalf("80%% 提示应在工具边界注入一次: %v %q", block, msg)
	}
	if block, _, _ := r.PreToolUse(context.Background(), "Bash", nil); block {
		t.Fatal("80% 提示只注入一次，第二次应透传")
	}
	if inner.calls != 1 {
		t.Fatalf("第二次应透传内层（calls=%d）", inner.calls)
	}

	// 100%：再插一条用量过线 ⇒ Stop 冻结 + 注入最终综合指令。
	cleanup2 := insertBudgetUsage(t, pg, expID, 500, 300) // 1600 > 1000
	defer cleanup2()
	b.mu.Lock()
	b.Warned = false
	b.mu.Unlock()
	prevent, blocking, _ = r.Stop(context.Background(), []llm.Message{})
	if prevent || len(blocking) != 1 || !strings.Contains(blocking[0], "最终综合") {
		t.Fatalf("100%% 应注入最终综合指令: %v %v", prevent, blocking)
	}
	if !b.Frozen {
		t.Fatal("越线应冻结")
	}
	// 已冻结的后续 Stop 放行自然收场（模型的综合文本就是结果）。
	if prevent, blocking, _ = r.Stop(context.Background(), []llm.Message{}); prevent || len(blocking) != 0 {
		t.Fatalf("已冻结 Stop 应放行: %v %v", prevent, blocking)
	}
	// 冻结后工具调用全拒（拦截判定只看 token——夹具无任何单价行）。
	block, msg, _ = r.PreToolUse(context.Background(), "Bash", nil)
	if !block || !strings.Contains(msg, "不再执行新工具调用") {
		t.Fatalf("冻结后应拒绝新工具调用: %v %q", block, msg)
	}
	// 终态改写：冻结收场的 done ⇒ exhausted；其余终态不动（卡面：不是完成也
	// 不占 timeout 语义）。
	if got := b.SettleState("done"); got != "exhausted" {
		t.Fatalf("冻结 done 应改写 exhausted，得到 %s", got)
	}
	if got := b.SettleState("blocked"); got != "blocked" {
		t.Fatalf("冻结不碰 blocked: %s", got)
	}
	if got := (&IntentBudget{TokenLimit: 10}).SettleState("done"); got != "done" {
		t.Fatalf("未冻结不动 done: %s", got)
	}
}

func TestBudgetRunnerNoBudgetPassthrough(t *testing.T) {
	inner := &stubHookRunner{}
	r := NewBudgetRunner(inner, nil, nil, 1, time.Time{})
	if block, _, _ := r.PreToolUse(context.Background(), "Bash", nil); block {
		t.Fatal("无预算应透传")
	}
	if prevent, _, _ := r.Stop(context.Background(), []llm.Message{}); prevent {
		t.Fatal("无预算 Stop 应透传")
	}
	if r.Frozen() {
		t.Fatal("无预算不冻结")
	}
}
