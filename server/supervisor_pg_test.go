package server

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 监督器 PG 持久化（D-01B）。PG 用例：无库自动跳过。

func newSupervisorPGTest(t *testing.T) (*db.DB, *Supervisor, string) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	created, err := pg.CreateTaskWithOptions("sup-pg", "监督器持久化", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	sup := NewDatabaseSupervisor(pg)
	return pg, sup, strconv.FormatInt(created.ID, 10)
}

// TestSupervisorPGHistoryAndRestart：PREPARING→PLANNING→EXECUTING 的迁移链落库；
// 「重启」（新 store 实例）后状态与历史不丢；终态只进不出。
func TestSupervisorPGHistoryAndRestart(t *testing.T) {
	pg, sup, taskID := newSupervisorPGTest(t)
	ctx := context.Background()

	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventPlanRoundDone}); err != nil || st != SupPlanning {
		t.Fatalf("PREPARING→PLANNING: %s %v", st, err)
	}
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventIntentClaimed, Detail: "claim 1"}); err != nil || st != SupExecuting {
		t.Fatalf("PLANNING→EXECUTING: %s %v", st, err)
	}

	hist, err := sup.History(ctx, taskID)
	if err != nil || len(hist) != 2 {
		t.Fatalf("迁移链应有两条: %v %d", err, len(hist))
	}
	if hist[0].From != SupPreparing || hist[0].To != SupPlanning || hist[1].To != SupExecuting {
		t.Fatalf("迁移链不符: %+v", hist)
	}
	if hist[1].Event != SupEventIntentClaimed || hist[1].Actor != SupActorSystem {
		t.Fatalf("事件/执行者不符: %+v", hist[1])
	}
	entered, err := sup.EnteredAt(ctx, taskID)
	if err != nil || entered.IsZero() {
		t.Fatalf("进入时间应落库: %v %v", entered, err)
	}

	// 「重启」：新实例按库内状态恢复——状态、进入时间、历史全不丢。
	reborn := NewDatabaseSupervisor(pg)
	if st, err := reborn.Current(ctx, taskID); err != nil || st != SupExecuting {
		t.Fatalf("重启后应恢复 EXECUTING: %s %v", st, err)
	}
	if at2, _ := reborn.EnteredAt(ctx, taskID); !at2.Equal(entered) {
		t.Fatalf("重启后进入时间应一致: %v vs %v", at2, entered)
	}
	if h2, _ := reborn.History(ctx, taskID); len(h2) != 2 {
		t.Fatalf("重启后历史应保留 2 条: %d", len(h2))
	}

	// Noop（执行中再次认领）不写历史。
	before, _ := reborn.History(ctx, taskID)
	if _, err := reborn.Apply(ctx, taskID, SupEvent{Kind: SupEventIntentClaimed}); err != nil {
		t.Fatalf("noop 事件不应报错: %v", err)
	}
	after, _ := reborn.History(ctx, taskID)
	if len(after) != len(before) {
		t.Fatalf("noop 不应写历史: %d → %d", len(before), len(after))
	}
}

// TestSupervisorPGRejectAndTerminal：非法迁移拒绝且状态不变（拒绝不写历史）；
// goal_met 闸门通过后 EXECUTING→COMPLETING→DONE 落库；终态收到任何事件拒绝。
func TestSupervisorPGRejectAndTerminal(t *testing.T) {
	_, sup, taskID := newSupervisorPGTest(t)
	ctx := context.Background()
	sup.GoalsMet = func(context.Context, string) (bool, error) { return true, nil }

	// 非法迁移提议：PREPARING→DONE 被拒，状态不变，历史不写。
	out, err := sup.Propose(ctx, taskID, ProposedTransition{To: SupDone, Reason: "模型宣布完成"})
	if err != nil || out.Accepted {
		t.Fatalf("PREPARING→DONE 应被拒: %+v %v", out, err)
	}
	if st, _ := sup.Current(ctx, taskID); st != SupPreparing {
		t.Fatalf("被拒后应停在 PREPARING: %s", st)
	}
	if h, _ := sup.History(ctx, taskID); len(h) != 0 {
		t.Fatalf("被拒不写历史: %d", len(h))
	}

	// 过闸门：EXECUTING→COMPLETING→DONE。
	if _, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventPlanRoundDone}); err != nil {
		t.Fatalf("→PLANNING: %v", err)
	}
	if _, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventIntentClaimed}); err != nil {
		t.Fatalf("→EXECUTING: %v", err)
	}
	out, err = sup.Propose(ctx, taskID, ProposedTransition{To: SupCompleting, Reason: "目标达成，收尾"})
	if err != nil || !out.Accepted || out.State != SupCompleting {
		t.Fatalf("过闸门提议应进 COMPLETING: %+v %v", out, err)
	}
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventGoalGate}); err != nil || st != SupDone {
		t.Fatalf("goal_gate→DONE: %s %v", st, err)
	}

	// 终态只进不出：任何事件都拒绝且状态不变。
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventTimeout}); err == nil || st != SupDone {
		t.Fatalf("终态应拒绝事件: %s %v", st, err)
	}
	if h, _ := sup.History(ctx, taskID); len(h) != 4 {
		t.Fatalf("终态拒绝不写历史（4 条）: %d", len(h))
	}
}

// TestSupervisorPGMutateFailure：任务不存在时 mutate 报错（fail-closed，不猜）。
func TestSupervisorPGMutateFailure(t *testing.T) {
	_, sup, _ := newSupervisorPGTest(t)
	if _, err := sup.Apply(context.Background(), "999999", SupEvent{Kind: SupEventTimeout}); err == nil {
		t.Fatal("不存在的任务应报错而非静默")
	}
	if _, err := sup.Apply(context.Background(), "not-a-number", SupEvent{Kind: SupEventTimeout}); err == nil {
		t.Fatal("不可解析的任务 id 应报错")
	}
}

// TestSupervisorPGStaleEnteredAt：MaxStay 口径——进入时间随迁移刷新。
func TestSupervisorPGStaleEnteredAt(t *testing.T) {
	_, sup, taskID := newSupervisorPGTest(t)
	ctx := context.Background()
	time.Sleep(10 * time.Millisecond)
	if _, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventPlanRoundDone}); err != nil {
		t.Fatal(err)
	}
	first, _ := sup.EnteredAt(ctx, taskID)
	time.Sleep(10 * time.Millisecond)
	if _, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventIntentClaimed}); err != nil {
		t.Fatal(err)
	}
	second, _ := sup.EnteredAt(ctx, taskID)
	if !second.After(first) {
		t.Fatalf("迁移后进入时间应刷新: %v → %v", first, second)
	}
}
