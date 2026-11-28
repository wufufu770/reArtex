package server

import (
	"context"
	"strconv"
	"sync"
	"testing"

	pgdb "github.com/Autumn-27/artex/db"
)

// D-01-W2（0.15.131）：五类事件发出点接线的行为测试。
// PG 用例：无库自动跳过。

func newSupervisorEventsTest(t *testing.T) (*Server, *Engine, *Manager, *pgdb.DB) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		t.Skipf("manager 无 PG 句柄 — skipping")
	}
	if err := m.pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	// 事件消费前提：开关打开（个别用例自行关掉）。settings 跨测试共享——
	// 结束时清键还原，其他用例的「默认态」断言不被污染。
	if err := m.pg.SetSetting(SupervisorEnabledSettingKey, "true"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.SetSetting(SupervisorEnabledSettingKey, "") })
	s := New(testServerCtx(t), m, t.TempDir(), t.TempDir(), t.TempDir())
	return s, s.engine, m, m.pg
}

func eventsHistory(t *testing.T, sup *Supervisor, taskID string) []SupRecord {
	t.Helper()
	h, err := sup.History(context.Background(), taskID)
	if err != nil {
		t.Fatalf("读迁移历史: %v", err)
	}
	return h
}

func eventsTask(t *testing.T, s *Server, pg *pgdb.DB, desc string) (*Task, int64, string) {
	t.Helper()
	task, id := concurrencyTestTask(t, s, pg, desc)
	return task, id, strconv.FormatInt(id, 10)
}

// TestSupervisorEventsClaimChain：PREPARING 上认领被拒（转移表：认领只从
// PLANNING 起）；plan_round_done 推进 PLANNING 后认领 → EXECUTING（历史恰好
// 两条迁移）；EXECUTING 中再次认领是 noop 不写历史。
func TestSupervisorEventsClaimChain(t *testing.T) {
	s, e, m, pg := newSupervisorEventsTest(t)
	sup := m.Supervisor()
	task, _, taskID := eventsTask(t, s, pg, "事件链")
	concurrencyTestIntent(t, task, "意图一")
	concurrencyTestIntent(t, task, "意图二")

	// PREPARING 上认领：CAS 成功（意图 running）但监督器拒绝（无迁移、无历史）。
	if e.claimNext(task, "work#1") == nil {
		t.Fatal("认领应成功")
	}
	if st, _ := sup.Current(context.Background(), taskID); st != SupPreparing {
		t.Fatalf("PREPARING 上的认领事件应被转移表拒绝: %s", st)
	}
	if h := eventsHistory(t, sup, taskID); len(h) != 0 {
		t.Fatalf("被拒事件不写历史: %d", len(h))
	}

	// plan_round_done：PREPARING→PLANNING（历史 1）。
	e.superviseEvent(taskID, SupEvent{Kind: SupEventPlanRoundDone})
	// 第二条意图认领：PLANNING→EXECUTING（历史 2）。
	if e.claimNext(task, "work#1") == nil {
		t.Fatal("第二次认领应成功（第二条 open 意图）")
	}
	h := eventsHistory(t, sup, taskID)
	if len(h) != 2 || h[0].Event != SupEventPlanRoundDone || h[1].Event != SupEventIntentClaimed {
		t.Fatalf("迁移链应为 plan_round_done→intent_claimed: %+v", h)
	}
	if h[0].From != SupPreparing || h[0].To != SupPlanning || h[1].To != SupExecuting {
		t.Fatalf("迁移状态不符: %+v", h)
	}

	// EXECUTING 中再次认领（第三条意图）：noop，不写历史。
	concurrencyTestIntent(t, task, "意图三")
	if e.claimNext(task, "work#2") == nil {
		t.Fatal("第三次认领应成功")
	}
	if h := eventsHistory(t, sup, taskID); len(h) != 2 {
		t.Fatalf("EXECUTING 中的认领是 noop 不写历史: %d", len(h))
	}
}

// TestSupervisorEventsSettleToVerifying：EXECUTING 下最后一条意图结算
// （IntentsLeft=0）→ VERIFYING；goal_gate（零目标=达成）→ COMPLETING→DONE，
// 任务行经 OnTerminal 同步为 done——全链走真实事件钩子。
func TestSupervisorEventsSettleToVerifying(t *testing.T) {
	s, e, m, pg := newSupervisorEventsTest(t)
	sup := m.Supervisor()
	task, _, taskID := eventsTask(t, s, pg, "结算进核验")
	intentID := concurrencyTestIntent(t, task, "唯一意图")

	// 推到 EXECUTING：两轮 plan_round_done（PREPARING→PLANNING→EXECUTING）。
	e.superviseEvent(taskID, SupEvent{Kind: SupEventPlanRoundDone})
	e.superviseEvent(taskID, SupEvent{Kind: SupEventPlanRoundDone})
	if st, _ := sup.Current(context.Background(), taskID); st != SupExecuting {
		t.Fatalf("应到 EXECUTING: %s", st)
	}
	if e.claimNext(task, "work#1") == nil {
		t.Fatal("认领应成功")
	}
	if err := transitionIntentState(task.Store, intentID, "running", "done"); err != nil {
		t.Fatalf("结算: %v", err)
	}
	// 结算事件（经 runIntent 尾部的同一 helper）：IntentsLeft=0 → VERIFYING。
	e.superviseIntentSettled(task, intentID, "done")
	h := eventsHistory(t, sup, taskID)
	if len(h) != 3 || h[2].From != SupExecuting || h[2].To != SupVerifying || h[2].Event != SupEventIntentSettled {
		t.Fatalf("历史应 3 条且结算推进 EXECUTING→VERIFYING: %+v", h)
	}

	// goal_gate（零目标=达成）→ COMPLETING→DONE；任务行同步 done。
	if st, err := sup.Apply(context.Background(), taskID, SupEvent{Kind: SupEventGoalGate}); err != nil || st != SupCompleting {
		t.Fatalf("→COMPLETING: %s %v", st, err)
	}
	if st, err := sup.Apply(context.Background(), taskID, SupEvent{Kind: SupEventGoalGate}); err != nil || st != SupDone {
		t.Fatalf("→DONE: %s %v", st, err)
	}
	row, err := pg.GetTask(taskIDOf(t, task))
	if err != nil || row == nil || row.Status != "done" {
		t.Fatalf("任务行应同步 done: %+v err=%v", row, err)
	}
}

// taskIDOf 从任务句柄取数字 id（Task.ID 是字符串形态）。
func taskIDOf(t *testing.T, task *Task) int64 {
	t.Helper()
	id, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatalf("任务 id 解析: %v", err)
	}
	return id
}

// TestSupervisorEventsFlagOff：开关关闭时事件零消费——认领/结算动作照常发生
// （意图状态照旧），但监督器历史零增长。
func TestSupervisorEventsFlagOff(t *testing.T) {
	s, e, m, pg := newSupervisorEventsTest(t)
	if err := m.pg.SetSetting(SupervisorEnabledSettingKey, "false"); err != nil {
		t.Fatal(err)
	}
	sup := m.Supervisor()
	task, _, taskID := eventsTask(t, s, pg, "开关关闭")
	intentID := concurrencyTestIntent(t, task, "关闭期意图")

	if e.claimNext(task, "work#1") == nil {
		t.Fatal("认领应成功（监督器关闭不影响认领）")
	}
	if err := transitionIntentState(task.Store, intentID, "running", "done"); err != nil {
		t.Fatal(err)
	}
	e.superviseIntentSettled(task, intentID, "done")

	if h := eventsHistory(t, sup, taskID); len(h) != 0 {
		t.Fatalf("开关关闭应零历史增长: %d", len(h))
	}
}

// TestSupervisorEventsConcurrentSingleClaim：并发 8 worker 认领同一条意图——
// CAS 只有一个胜者，claim 事件只消费一次。
func TestSupervisorEventsConcurrentSingleClaim(t *testing.T) {
	s, e, m, pg := newSupervisorEventsTest(t)
	sup := m.Supervisor()
	task, _, taskID := eventsTask(t, s, pg, "并发认领")
	concurrencyTestIntent(t, task, "唯一可领意图")

	// 推到 PLANNING：认领事件从 PLANNING→EXECUTING（有历史可数）。
	e.superviseEvent(taskID, SupEvent{Kind: SupEventPlanRoundDone})

	var wg sync.WaitGroup
	winners := make(chan string, 8)
	for i := 0; i < 8; i++ {
		name := "work#" + strconv.Itoa(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e.claimNext(task, name) != nil {
				winners <- name
			}
		}()
	}
	wg.Wait()
	close(winners)
	n := 0
	for range winners {
		n++
	}
	if n != 1 {
		t.Fatalf("并发认领应恰一个胜者: %d", n)
	}
	h := eventsHistory(t, sup, taskID)
	claims := 0
	for _, r := range h {
		if r.Event == SupEventIntentClaimed {
			claims++
		}
	}
	if claims != 1 || len(h) != 2 { // plan_round_done 1 条 + intent_claimed 1 条
		t.Fatalf("认领事件应恰 1 条（总历史 2）: %+v", h)
	}
}

// TestSupervisorEventsTimeoutFailClosed：timeout 事件 fail-closed——EXECUTING
// 上的超时 → PAUSED（永不 DONE）；PAUSED 上再次超时仍 fail-closed（无自愈边）。
func TestSupervisorEventsTimeoutFailClosed(t *testing.T) {
	s, e, m, pg := newSupervisorEventsTest(t)
	sup := m.Supervisor()
	_, _, taskID := eventsTask(t, s, pg, "超时 fail-closed")

	// EXECUTING：plan_round_done ×2。
	e.superviseEvent(taskID, SupEvent{Kind: SupEventPlanRoundDone})
	e.superviseEvent(taskID, SupEvent{Kind: SupEventPlanRoundDone})
	e.superviseEvent(taskID, SupEvent{Kind: SupEventTimeout, Detail: "任务级超时到点"})
	if st, _ := sup.Current(context.Background(), taskID); st != SupPaused {
		t.Fatalf("EXECUTING 超时应 fail-closed 到 PAUSED: %s", st)
	}
	h := eventsHistory(t, sup, taskID)
	if len(h) != 3 || h[2].Event != SupEventTimeout || h[2].To != SupPaused {
		t.Fatalf("历史应 3 条且超时落 PAUSED: %+v", h)
	}

	// human resume 回 EXECUTING 后再超时：仍 fail-closed 到 PAUSED（PAUSED 无
	// 超时自愈边，绝不自动去 DONE）。
	e.superviseEvent(taskID, SupEvent{Kind: SupEventHuman, Detail: SupHumanResume})
	if st, _ := sup.Current(context.Background(), taskID); st != SupExecuting {
		t.Fatalf("resume 应回 EXECUTING: %s", st)
	}
	e.superviseEvent(taskID, SupEvent{Kind: SupEventTimeout})
	if st, _ := sup.Current(context.Background(), taskID); st != SupPaused {
		t.Fatalf("再次超时仍应 fail-closed 到 PAUSED: %s", st)
	}
	h = eventsHistory(t, sup, taskID)
	if len(h) != 5 || h[3].Event != SupEventHuman || h[3].To != SupExecuting || h[4].Event != SupEventTimeout || h[4].To != SupPaused {
		t.Fatalf("resume+再超时后历史应 5 条: %+v", h)
	}
}

// TestSupervisorEventsErrorsAreContained：未知事件被转移表拒绝（SupRejectError）
// 不 panic，主流程照常。
func TestSupervisorEventsErrorsAreContained(t *testing.T) {
	s, e, m, pg := newSupervisorEventsTest(t)
	sup := m.Supervisor()
	task, _, taskID := eventsTask(t, s, pg, "错误包容")
	concurrencyTestIntent(t, task, "认领意图")

	e.superviseEvent(taskID, SupEvent{Kind: "totally_unknown_event"})
	if st, _ := sup.Current(context.Background(), taskID); st != SupPreparing {
		t.Fatalf("未知事件不得改状态: %s", st)
	}
	if e.claimNext(task, "work#1") == nil {
		t.Fatal("主路径照常")
	}
}
