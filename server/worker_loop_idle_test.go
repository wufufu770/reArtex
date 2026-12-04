package server

import (
	"context"
	"errors"
	"iter"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// D-06（0.15.132）：worker 事件驱动化——空闲挂起等 workerWake 广播，有界兜底
// 防广播丢失。PG 用例：无库自动跳过。

// idleStubProvider 是测试桩：任何调用立即报错（worker 认领后 Execute 快速失败，
// 意图干净结算，不产生真实 LLM 调用）。
type idleStubProvider struct{}

func (idleStubProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("stub: no provider"))
	}
}

func (idleStubProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("stub: no provider")
}

func newWorkerLoopTest(t *testing.T) (*Server, *Engine, *pgdb.DB) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	// resolver 注入：worker 非空（authoritative，nil planner 不回落全局）——
	// workerLoop 才会走到认领分支；provider 是桩（Execute 快速失败）。
	dir := t.TempDir()
	s.engine.SetAuthoritativeAgentResolver(func(tk *Task) (*agent.Planner, *agent.Worker) {
		return nil, agent.NewWorker(idleStubProvider{}, "stub-model", dir, nil, 0, 0)
	})
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return s, s.engine, pg
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("条件在 %v 内未满足", timeout)
}

func intentState(t *testing.T, task *Task, intentID int64) string {
	t.Helper()
	st, err := task.Store.IntentState(intentID)
	if err != nil {
		t.Fatalf("读意图状态: %v", err)
	}
	return st
}

// TestWorkerLoopWakeClaimsIntent：挂起中的 worker 收到广播后立即认领新意图
// （唤醒延迟 ≤2s——广播是即时的，2s 窗口已含 stub Execute 的失败路径）。
func TestWorkerLoopWakeClaimsIntent(t *testing.T) {
	s, e, pg := newWorkerLoopTest(t)
	task, _ := concurrencyTestTask(t, s, pg, "广播唤醒")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")

	// 空闲挂起：无意图时 worker 应挂在广播/兜底上（先睡一小段确认无异常空转）。
	time.Sleep(300 * time.Millisecond)

	intentID := concurrencyTestIntent(t, task, "广播后才存在的意图")
	task.NotifyWorkers()
	waitFor(t, 2*time.Second, func() bool { return intentState(t, task, intentID) != "open" })
}

// TestWorkerLoopFallbackClaimsLostNotify：广播丢失（故意不调用 NotifyWorkers）
// 时，兜底轮询仍能把意图领走——事件驱动是主路径、轮询是兜底，两者都不丢活。
func TestWorkerLoopFallbackClaimsLostNotify(t *testing.T) {
	s, e, pg := newWorkerLoopTest(t)
	e.workerIdleFallback = 300 * time.Millisecond
	task, _ := concurrencyTestTask(t, s, pg, "兜底领活")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")

	// 不广播：故意丢通知。
	intentID := concurrencyTestIntent(t, task, "丢了通知的意图")
	waitFor(t, 3*time.Second, func() bool { return intentState(t, task, intentID) != "open" })
}

// TestWorkerLoopParallelBroadcast：一次广播唤醒全部空闲 worker——3 条意图 +
// 3 个 worker，3s 内全部离开 open（并行认领，不是单 worker 串行排空）。
func TestWorkerLoopParallelBroadcast(t *testing.T) {
	s, e, pg := newWorkerLoopTest(t)
	task, _ := concurrencyTestTask(t, s, pg, "并行广播")
	ids := make([]int64, 3)
	for i := range ids {
		ids[i] = concurrencyTestIntent(t, task, "并行意图")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 3; i++ {
		go e.workerLoop(ctx, task, "work#"+strconv.Itoa(i))
	}

	task.NotifyWorkers()
	waitFor(t, 3*time.Second, func() bool {
		for _, id := range ids {
			if intentState(t, task, id) == "open" {
				return false
			}
		}
		return true
	})
}

// TestWorkerLoopPauseGatesClaim：暂停挡住认领（广播也不领）；恢复后广播唤醒
// 继续认领——暂停语义不因事件驱动化而放松。
func TestWorkerLoopPauseGatesClaim(t *testing.T) {
	s, e, pg := newWorkerLoopTest(t)
	task, id := concurrencyTestTask(t, s, pg, "暂停闸")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")

	e.Pause(strconv.FormatInt(id, 10), errors.New("test pause"))
	intentID := concurrencyTestIntent(t, task, "暂停期意图")
	task.NotifyWorkers()
	time.Sleep(700 * time.Millisecond)
	if intentState(t, task, intentID) != "open" {
		t.Fatal("暂停期广播不得触发认领")
	}

	e.Resume(task)
	waitFor(t, 2*time.Second, func() bool { return intentState(t, task, intentID) != "open" })
}

// TestWorkerLoopCtxCancelExits：ctx 取消必须解除挂起并退出循环（无泄漏）。
func TestWorkerLoopCtxCancelExits(t *testing.T) {
	s, e, pg := newWorkerLoopTest(t)
	task, _ := concurrencyTestTask(t, s, pg, "ctx 退出")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.workerLoop(ctx, task, "work#1")
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 workerLoop 未退出")
	}
}
