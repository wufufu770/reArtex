package server

import (
	"context"
	"errors"
	"strconv"
	"testing"

	pgdb "github.com/Autumn-27/artex/db"
)

// D-01-W1（0.15.130）：Supervisor 装配 + 总开关 + OnTerminal 终态映射。
// PG 用例：无库自动跳过。

func newSupervisorWiringTest(t *testing.T) *Manager {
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
	return m
}

func wiringTestTask(t *testing.T, m *Manager, desc string) (int64, string) {
	t.Helper()
	pt, err := m.pg.CreateTaskWithOptions(desc, "监督器装配", pgdb.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteTask(pt.ID) })
	return pt.ID, strconv.FormatInt(pt.ID, 10)
}

func wiringTaskStatus(t *testing.T, m *Manager, id int64) string {
	t.Helper()
	row, err := m.pg.GetTask(id)
	if err != nil || row == nil {
		t.Fatalf("读任务行: %v", err)
	}
	return row.Status
}

// TestSupervisorEnabledFlag：settings 键默认关；仅 "true"（去空白、大小写不敏感）
// 视为开；读失败按关。
func TestSupervisorEnabledFlag(t *testing.T) {
	m := newSupervisorWiringTest(t)

	// settings 表跨测试共享（events 用例会写 true）——先清键还原「未设置」默认态，
	// 断言才与测试顺序无关。
	if err := m.pg.SetSetting(SupervisorEnabledSettingKey, ""); err != nil {
		t.Fatal(err)
	}
	if m.supervisorEnabled() {
		t.Fatal("默认必须关闭")
	}
	if err := m.pg.SetSetting(SupervisorEnabledSettingKey, "true"); err != nil {
		t.Fatal(err)
	}
	if !m.supervisorEnabled() {
		t.Fatal("true 应开启")
	}
	if err := m.pg.SetSetting(SupervisorEnabledSettingKey, "  TRUE  "); err != nil {
		t.Fatal(err)
	}
	if !m.supervisorEnabled() {
		t.Fatal("去空白大小写不敏感的 TRUE 应开启")
	}
	for _, v := range []string{"false", "on", "1", "yes", ""} {
		if err := m.pg.SetSetting(SupervisorEnabledSettingKey, v); err != nil {
			t.Fatal(err)
		}
		if m.supervisorEnabled() {
			t.Fatalf("值 %q 不得开启开关", v)
		}
	}
	// 装配与开关无关：关着也能拿到监督器实例（事件面才受开关管）。
	if m.Supervisor() == nil {
		t.Fatal("监督器应已装配")
	}
}

// TestSupervisorWiringTerminalSync：无目标任务（GoalsMet=true 的零目标口径）走
// PREPARING→PLANNING→EXECUTING→COMPLETING→DONE；DONE 终态经 OnTerminal 同步到
// 任务行（status=done）；ABORTED 在另一任务上验证不同步任务行。
func TestSupervisorWiringTerminalSync(t *testing.T) {
	m := newSupervisorWiringTest(t)
	ctx := context.Background()
	id, taskID := wiringTestTask(t, m, "终态同步")
	sup := m.Supervisor()

	// 无目标任务：unmet==0 → DONE 闸门放行（与引擎 goalless 分支同口径）。
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventPlanRoundDone}); err != nil || st != SupPlanning {
		t.Fatalf("→PLANNING: %s %v", st, err)
	}
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventIntentClaimed}); err != nil || st != SupExecuting {
		t.Fatalf("→EXECUTING: %s %v", st, err)
	}
	out, err := sup.Propose(ctx, taskID, ProposedTransition{To: SupCompleting, Reason: "目标达成收尾"})
	if err != nil || !out.Accepted {
		t.Fatalf("→COMPLETING 提议: %+v %v", out, err)
	}
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventGoalGate}); err != nil || st != SupDone {
		t.Fatalf("goal_gate→DONE: %s %v", st, err)
	}
	if got := wiringTaskStatus(t, m, id); got != "done" {
		t.Fatalf("OnTerminal 应把任务行同步为 done，得到 %s", got)
	}

	// ABORTED 不同步任务行：另一任务走到 PAUSED（预算耗尽 fail-closed）再人工中止。
	id2, taskID2 := wiringTestTask(t, m, "ABORTED 不同步")
	sup2 := m.Supervisor()
	if st, err := sup2.Apply(ctx, taskID2, SupEvent{Kind: SupEventPlanRoundDone}); err != nil || st != SupPlanning {
		t.Fatalf("任务2 →PLANNING: %s %v", st, err)
	}
	if st, err := sup2.Apply(ctx, taskID2, SupEvent{Kind: SupEventIntentClaimed}); err != nil || st != SupExecuting {
		t.Fatalf("任务2 →EXECUTING: %s %v", st, err)
	}
	if st, err := sup2.Apply(ctx, taskID2, SupEvent{Kind: SupEventBudgetExhausted}); err != nil || st != SupPaused {
		t.Fatalf("预算耗尽→PAUSED: %s %v", st, err)
	}
	if st, err := sup2.Apply(ctx, taskID2, SupEvent{Kind: SupEventHuman, Detail: SupHumanAbort}); err != nil || st != SupAborted {
		t.Fatalf("人工中止→ABORTED: %s %v", st, err)
	}
	if got := wiringTaskStatus(t, m, id2); got != "created" {
		t.Fatalf("ABORTED 不得二次落任务行（人工中止有自己的路径），得到 %s", got)
	}

	// 重启视角：重新装配的监督器（同库）读到的状态与迁移历史一致——落库版装配的
	// 语义由 supervisor_pg 测试覆盖，这里只断言装配稳定（两次调用同一实例）。
	if m.Supervisor() != sup {
		t.Fatal("Supervisor() 应返回同一懒装配实例")
	}
}

// TestSupervisorWiringGoalsMetUnmetBlock：有未达成目标任务（unmet>0）的 DONE
// 提议被闸门拒绝且任务行不动——GoalsMet 接线走的是 C-05 同一口径。
func TestSupervisorWiringGoalsMetUnmetBlock(t *testing.T) {
	m := newSupervisorWiringTest(t)
	ctx := context.Background()
	id, taskID := wiringTestTask(t, m, "未达成拦 done")
	sup := m.Supervisor()

	// 造一个 open 目标（unmet>0）。
	expID := createdExploration(t, m, id)
	goalID, err := m.pg.Exploration(expID).AddNode(pgdb.KindGoal, map[string]any{"text": "拿域控", "criteria": "拿到域管会话"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.Exploration(expID).SetNodeState(goalID, "abandoned") })

	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventPlanRoundDone}); err != nil || st != SupPlanning {
		t.Fatalf("→PLANNING: %s %v", st, err)
	}
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventIntentClaimed}); err != nil || st != SupExecuting {
		t.Fatalf("→EXECUTING: %s %v", st, err)
	}

	// unmet>0：进 COMPLETING 的收尾提议不拦（收尾态允许），但 goal_gate 的 DONE
	// 迁移被闸门拒绝且原地不动（eventTarget：goal_met 闸门未通过）。
	out, err := sup.Propose(ctx, taskID, ProposedTransition{To: SupCompleting, Reason: "模型宣布完成"})
	if err != nil || !out.Accepted || out.State != SupCompleting {
		t.Fatalf("收尾提议应被允许进 COMPLETING: %+v %v", out, err)
	}
	st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventGoalGate})
	var rej *SupRejectError
	if !errors.As(err, &rej) || st != SupCompleting {
		t.Fatalf("unmet>0 时 goal_gate 应拒绝（SupRejectError）且原地不动: %s %v", st, err)
	}
	if got := wiringTaskStatus(t, m, id); got != "created" {
		t.Fatalf("闸门拒绝后任务行不得变化: %s", got)
	}

	// 目标真实达成（活闸门：GoalsMet 接线按 UnmetGoalsByTask 现读）→ 同一事件重试
	// DONE 成功，任务行经 OnTerminal 同步为 done——端到端证明接线读的是权威目标态。
	if err := m.pg.Exploration(expID).SetNodeState(goalID, "met"); err != nil {
		t.Fatal(err)
	}
	if st, err := sup.Apply(ctx, taskID, SupEvent{Kind: SupEventGoalGate}); err != nil || st != SupDone {
		t.Fatalf("目标 met 后 goal_gate→DONE: %s %v", st, err)
	}
	if got := wiringTaskStatus(t, m, id); got != "done" {
		t.Fatalf("OnTerminal 应同步任务行为 done，得到 %s", got)
	}
}

// createdExploration 取任务对应的探索 id（测试辅助）。
func createdExploration(t *testing.T, m *Manager, taskID int64) int64 {
	t.Helper()
	row, err := m.pg.GetTask(taskID)
	if err != nil || row == nil {
		t.Fatalf("读任务: %v", err)
	}
	return row.ExplorationID
}
