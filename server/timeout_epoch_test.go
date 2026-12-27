package server

// TIMEOUT-EPOCH-1（0.18.135）：复活时清理引擎收尾门。独立新文件。
//
// 条件放宽（任何终态复活都清）由既有准入/截止时间测试套件回归覆盖；
// 这里钉住清理函数的语义本身（四道门全清、不影响其它任务）。

import (
	"context"
	"errors"
	"strings"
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

// P1-8 残留 1：终态 CAS 落库报错不得 fail-open 把 settled 置 true 后直接退出；
// 必须 fail-closed 补落 failed + 留痕 + 清残留意图，确保非终态不留白。
func TestSettleTaskTerminalWriteFailureFailsClosed(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	created, err := m.CreateTaskWithOptions("p1-8 settle write failure "+rngSuffix(), "测试目标", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.ID
	t.Cleanup(func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) })
	tsk, ok := m.Task(taskID)
	if !ok || tsk == nil {
		t.Fatal("新建任务不在内存注册表")
	}
	intentID, err := tsk.Store.AddIntent(map[string]any{"action": "pending before settle failure"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}

	orig := finalPlannerRoundOf
	finalPlannerRoundOf = func(_ *Engine, _ context.Context, _ *Task) bool { return false }
	t.Cleanup(func() { finalPlannerRoundOf = orig })

	e := NewEngine(m)
	var calls []string
	e.setTerminalStatusGuardedFn = func(id, status string) (bool, error) {
		calls = append(calls, status)
		if status == "timeout" {
			return false, errors.New("injected terminal write failure")
		}
		return m.SetTaskStatusGuarded(id, status)
	}

	e.settleTask(context.Background(), tsk)

	if status := m.TaskStatus(taskID); status != "failed" {
		t.Fatalf("终态落库失败应 fail-closed 补落 failed，got %q (calls=%v)", status, calls)
	}
	if len(calls) != 2 || calls[0] != "timeout" || calls[1] != "failed" {
		t.Fatalf("应依次尝试 timeout 与 failed，got %v", calls)
	}
	if state, err := tsk.Store.IntentState(intentID); err != nil || state != "stopped" {
		t.Fatalf("fail-closed 应清残留非终态意图: state=%q err=%v", state, err)
	}
	acts, _, err := tsk.Store.ActivityList(nil, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range acts {
		if a.IsError && strings.Contains(a.Summary, "failed") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("fail-closed 补落 failed 应留 IsError 活动记录")
	}
	if e.isSettling(taskID) || e.inflightCount(taskID) != 0 {
		t.Fatal("收尾退出后 settling/inflight 必须归零")
	}
}

// P1-8 残留 2：settleTask 额度拦截必须先完成同步 pause 落库才清 settling，
// 否则异步 pause 未落库期间 planner/worker 可与收尾双跑；同步 pause 失败则 fail-closed。
func TestSettleTaskQuotaPauseSyncBeforeClearingSettling(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	setupQuotaTask := func(t *testing.T) *Task {
		t.Helper()
		created, err := m.CreateTaskWithOptions("p1-8 quota pause sync "+rngSuffix(), "测试目标", db.TaskCreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = m.DeleteTask(created.ID, DeleteTaskOptions{}) })
		tsk, ok := m.Task(created.ID)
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
		return tsk
	}

	orig := finalPlannerRoundOf
	finalPlannerRoundOf = func(_ *Engine, _ context.Context, _ *Task) bool { return true }
	t.Cleanup(func() { finalPlannerRoundOf = orig })

	t.Run("settling_until_pause_committed", func(t *testing.T) {
		tsk := setupQuotaTask(t)
		e := NewEngine(m)
		pauseEntered := make(chan struct{})
		releasePause := make(chan struct{})
		e.SetOnLLMQuotaExhaustedSync(func(id string) error {
			close(pauseEntered)
			<-releasePause
			return m.SetTaskPaused(id, true)
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			e.settleTask(context.Background(), tsk)
		}()

		select {
		case <-pauseEntered:
		case <-time.After(3 * time.Second):
			close(releasePause)
			<-done
			t.Fatal("额度拦 done 未走同步 pause 钩子")
		}
		// 此刻同步 pause 仍卡在未落库：settling 不得被提前清除，也不得落终态。
		if !e.isSettling(tsk.ID) {
			t.Fatal("同步 pause 完成前 settling 已被清除（planner/worker 可与收尾双跑）")
		}
		if status := m.TaskStatus(tsk.ID); status == "done" || status == "failed" || status == "timeout" {
			t.Fatalf("额度阻塞不得落终态, got %q", status)
		}
		if tsk.lifecycleSnapshot().Paused {
			t.Fatal("同步 pause 尚未返回时不应已落暂停位")
		}

		close(releasePause)
		<-done
		if e.isSettling(tsk.ID) {
			t.Fatal("同步 pause 完成后 settling 应清除")
		}
		if status := m.TaskStatus(tsk.ID); status == "done" || status == "failed" || status == "timeout" {
			t.Fatalf("额度阻塞不得落终态, got %q", status)
		}
		if !tsk.lifecycleSnapshot().Paused {
			t.Fatal("同步 pause 成功后应落 paused 位")
		}
		if n := e.inflightCount(tsk.ID); n != 0 {
			t.Fatalf("收尾退出后 inflight 应归零, got %d", n)
		}
	})

	t.Run("pause_failure_fails_closed", func(t *testing.T) {
		tsk := setupQuotaTask(t)
		e := NewEngine(m)
		e.SetOnLLMQuotaExhaustedSync(func(string) error {
			return errors.New("injected sync quota pause failure")
		})

		e.settleTask(context.Background(), tsk)

		if status := m.TaskStatus(tsk.ID); status != "failed" {
			t.Fatalf("同步 pause 失败应 fail-closed 落 failed，got %q", status)
		}
		if e.isSettling(tsk.ID) || e.inflightCount(tsk.ID) != 0 {
			t.Fatal("收尾退出后 settling/inflight 必须归零")
		}
	})
}
