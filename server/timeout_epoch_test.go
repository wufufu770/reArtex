package server

// TIMEOUT-EPOCH-1（0.18.135）：复活时清理引擎收尾门。独立新文件。
//
// 条件放宽（任何终态复活都清）由既有准入/截止时间测试套件回归覆盖；
// 这里钉住清理函数的语义本身（四道门全清、不影响其它任务）。

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestResetRevivalGatesClearsAll(t *testing.T) {
	e := NewEngine(nil)
	const id = "7"
	e.settling.Store(id, true)
	e.deadline.Store(id, true)
	e.stamped.Store(id, true)
	e.coordStarted.Store(id, true)
	e.settling.Store("8", true) // 其它任务不受影响

	e.resetTimeoutRevival(id)

	if _, ok := e.settling.Load(id); ok {
		t.Fatal("settling 应被清除")
	}
	if _, ok := e.deadline.Load(id); ok {
		t.Fatal("deadline 应被清除")
	}
	if _, ok := e.stamped.Load(id); ok {
		t.Fatal("stamped 应被清除")
	}
	if _, ok := e.coordStarted.Load(id); ok {
		t.Fatal("coordStarted 应被清除")
	}
	if _, ok := e.settling.Load("8"); !ok {
		t.Fatal("其它任务的收尾门不得被清除")
	}
}

// F2A-1：终局 met=true 但额度守卫拦 done 时，settleTask 提前 return，
// 不得泄漏 e.settling=true（否则补额度后恢复的任务永久无法继续）；
// 转自动暂停、不落 done/failed 的语义保持不变。
func TestSettleTaskQuotaBlockedClearsSettling(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	created, err := m.CreateTaskWithOptions("f2a settle quota "+rngSuffix(), "测试目标", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.ID
	t.Cleanup(func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) })
	tsk, ok := m.Task(taskID)
	if !ok || tsk == nil {
		t.Fatal("新建任务不在内存注册表")
	}
	intentID, err := tsk.Store.AddIntent(map[string]any{"action": "blocked by quota"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := tsk.Store.SetIntentBlockedReason(intentID, db.IntentBlockedLLMQuota); err != nil {
		t.Fatal(err)
	}
	if n := eQuotaBlocked(tsk); n != 1 {
		t.Fatalf("额度阻塞意图数 = %d, want 1", n)
	}

	orig := finalPlannerRoundOf
	finalPlannerRoundOf = func(_ *Engine, _ context.Context, _ *Task) bool { return true }
	t.Cleanup(func() { finalPlannerRoundOf = orig })

	e := NewEngine(m)
	paused := make(chan string, 1)
	e.OnLLMQuotaExhausted = func(id string) {
		_ = m.SetTaskPaused(id, true)
		paused <- id
	}

	e.settleTask(context.Background(), tsk)

	if e.isSettling(taskID) {
		t.Fatal("额度拦 done 提前返回后 e.settling 仍为 true（恢复后任务将永久停摆）")
	}
	if n := e.inflightCount(taskID); n != 0 {
		t.Fatalf("收尾退出后 inflight 应归零, got %d", n)
	}
	select {
	case id := <-paused:
		if id != taskID {
			t.Fatalf("自动暂停回调任务号不符: %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("额度阻塞应触发自动暂停回调")
	}
	if status := m.TaskStatus(taskID); status == "done" || status == "failed" || status == "timeout" {
		t.Fatalf("额度阻塞不得落终态, got %q", status)
	}
}

func eQuotaBlocked(t *Task) int {
	n, err := t.Store.CountIntentsBlockedByReason(db.IntentBlockedLLMQuota)
	if err != nil {
		return -1
	}
	return n
}
