package server

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestSupervisorPersistsAcrossReopen(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	ctx := context.Background()
	created, err := m.CreateTaskWithOptions("监督器重启", "状态还在", db.TaskCreateOptions{})
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	n, err := strconv.ParseInt(created.ID, 10, 64)
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	sup, err := NewPGSupervisor(m.pg)
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	got, err := sup.Apply(ctx, created.ID, SupEvent{Kind: SupEventPlanRoundDone, Detail: "一轮规划"})
	if err != nil || got != SupPlanning {
		m.Close()
		t.Fatalf("第一轮应进入 PLANNING，得到 %s %v", got, err)
	}
	got, err = sup.Apply(ctx, created.ID, SupEvent{Kind: SupEventIntentClaimed, IntentID: 1})
	if err != nil || got != SupExecuting {
		m.Close()
		t.Fatalf("认领应进入 EXECUTING，得到 %s %v", got, err)
	}
	if _, err := sup.Apply(ctx, created.ID, SupEvent{Kind: SupEventGoalGate, Detail: "我宣布任务完成"}); err == nil {
		m.Close()
		t.Fatal("未过闸门不应进入完成")
	}
	if cur, _ := sup.Current(ctx, created.ID); cur != SupExecuting {
		m.Close()
		t.Fatalf("拒绝后应仍是 EXECUTING，得到 %s", cur)
	}
	m.Close()

	m2, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	t.Cleanup(func() { _ = m2.pg.DeleteTask(n) })
	sup2, err := NewPGSupervisor(m2.pg)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := sup2.Current(ctx, created.ID)
	if err != nil || cur != SupExecuting {
		t.Fatalf("重开后应为 EXECUTING，得到 %s %v", cur, err)
	}
	entered, err := sup2.EnteredAt(ctx, created.ID)
	if err != nil || entered.IsZero() {
		t.Fatalf("重开后应读到进入时间: %v %v", entered, err)
	}
	hist, err := sup2.History(ctx, created.ID)
	if err != nil || len(hist) != 2 {
		t.Fatalf("重开后应有两条历史: %+v %v", hist, err)
	}
	if hist[0].From != SupPreparing || hist[0].To != SupPlanning || hist[1].From != SupPlanning || hist[1].To != SupExecuting {
		t.Fatalf("迁移链应为 PREPARING→PLANNING→EXECUTING: %+v", hist)
	}
	on, err := m2.pg.TaskSupervisorEnabled(ctx, n)
	if err != nil || on {
		t.Fatalf("落库本身不应把监督器打开，得到 %v %v", on, err)
	}
	_, err = sup2.Current(ctx, "999999991")
	if !errors.Is(err, db.ErrSupervisorNotFound) {
		t.Fatalf("不存在的任务应找不到，得到 %v", err)
	}
}
