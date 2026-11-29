package server

import (
	"context"
	"database/sql"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// D-04-W2（0.15.134）：能力注册表 + claimNext 能力匹配。PG 用例：无库自动跳过。
//
// 口径（卡面明示）：意图 kind ∈ worker 能力集才 CAS；无注册 = 全放行（兼容）；
// 全 worker 不匹配 → 谁都能领（防饿死）。匹配失败不记 outcomes。
//
// 确定性设计：意图在【两个 worker 都完成注册之后】才创建——否则启动窗口里
// 防饿死反查会看到「尚无人注册」而让 exploit-only worker 领走 recon 意图
// （生产语义正确：启动瞬间确实没人注册；测试要测的是注册齐备后的门控）。

// capabilityBlockingProvider 是阻塞桩：Execute 挂到 ctx 取消——意图保持
// running，claimed_by 稳定可见，不产生真实 LLM 调用、不触发结算竞态。
type capabilityBlockingProvider struct{}

func (capabilityBlockingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		<-ctx.Done()
		yield(llm.StreamEvent{}, ctx.Err())
	}
}

func (capabilityBlockingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	<-ctx.Done()
	return llm.Message{}, "", llm.Usage{}, ctx.Err()
}

func newCapabilityTest(t *testing.T) (*Server, *Engine, *pgdb.DB, *Task, int64) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("plan dag schema: %v", err)
	}
	if err := pg.EnsureWorkerCapabilitiesSchema(); err != nil {
		t.Fatalf("worker capabilities schema: %v", err)
	}
	dir := t.TempDir()
	s.engine.SetAuthoritativeAgentResolver(func(tk *Task) (*agent.Planner, *agent.Worker) {
		return nil, agent.NewWorker(capabilityBlockingProvider{}, "stub-model", dir, nil, 0, 0)
	})
	task, _ := concurrencyTestTask(t, s, pg, "能力门控")
	tid, ok := s.engine.taskNumericID(task)
	if !ok {
		t.Fatalf("任务 id 不是数字: %q", task.ID)
	}
	return s, s.engine, pg, task, tid
}

func capabilityIntentWithKind(t *testing.T, task *Task, kind string) int64 {
	t.Helper()
	id, err := task.Store.AddIntent(map[string]any{"text": "能力测试意图", "kind": kind}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// claimedBy 读意图的认领者（未认领 = ""）。
func claimedBy(t *testing.T, pg *pgdb.DB, intentID int64) string {
	t.Helper()
	var owner sql.NullString
	if err := pg.QueryRow(`SELECT claimed_by FROM exploration_nodes WHERE id=$1`, intentID).Scan(&owner); err != nil {
		t.Fatalf("读意图 #%d 认领者: %v", intentID, err)
	}
	return owner.String
}

// waitForRegistrations 轮询等全部 worker 的注册行可见（消除启动窗口竞态）。
func waitForRegistrations(t *testing.T, pg *pgdb.DB, taskID int64, names ...string) {
	t.Helper()
	waitFor(t, 2*time.Second, func() bool {
		for _, n := range names {
			caps, err := pg.WorkerCapabilities(taskID, n)
			if err != nil || len(caps) == 0 {
				return false
			}
		}
		return true
	})
}

// TestWorkerCapabilityGatingSplit：A 只 recon / B 只 exploit，双意图各归其主、
// 互不越界；意图总数不变（能力门只影响谁领，不增删意图）。
func TestWorkerCapabilityGatingSplit(t *testing.T) {
	s, e, pg, task, tid := newCapabilityTest(t)
	s.engine.WorkerCapabilitySource = func(tk *Task, workerName string) []string {
		switch workerName {
		case "work#1":
			return []string{"recon"}
		case "work#2":
			return []string{"exploit"}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")
	go e.workerLoop(ctx, task, "work#2")
	waitForRegistrations(t, pg, tid, "work#1", "work#2")

	reconID := capabilityIntentWithKind(t, task, "recon")
	exploitID := capabilityIntentWithKind(t, task, "exploit")
	task.NotifyWorkers()
	waitFor(t, 2*time.Second, func() bool {
		return claimedBy(t, pg, reconID) != "" && claimedBy(t, pg, exploitID) != ""
	})

	if got := claimedBy(t, pg, reconID); got != "work#1" {
		t.Errorf("recon 意图应被 work#1 认领，实际 %q", got)
	}
	if got := claimedBy(t, pg, exploitID); got != "work#2" {
		t.Errorf("exploit 意图应被 work#2 认领，实际 %q", got)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM exploration_nodes
WHERE id = ANY($1::bigint[]) AND kind='intent'`,
		[]int64{reconID, exploitID}).Scan(&n); err != nil {
		t.Fatalf("数意图: %v", err)
	}
	if n != 2 {
		t.Errorf("意图总数应保持 2，实际 %d", n)
	}
}

// TestWorkerCapabilityUnregisteredAllPass：未配置能力源（旧行为）——worker
// 无注册、什么都能领，注册表零写入。
func TestWorkerCapabilityUnregisteredAllPass(t *testing.T) {
	s, e, pg, task, tid := newCapabilityTest(t)
	if s.engine.WorkerCapabilitySource != nil {
		t.Fatal("默认装配不得自带能力源（旧行为兼容）")
	}
	e.workerIdleFallback = 100 * time.Millisecond
	id := capabilityIntentWithKind(t, task, "recon")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")

	waitFor(t, 2*time.Second, func() bool { return claimedBy(t, pg, id) != "" })
	if got := claimedBy(t, pg, id); got != "work#1" {
		t.Errorf("无注册 worker 应全放行领到意图，认领者 %q", got)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM worker_capabilities WHERE task_id=$1`, tid).Scan(&n); err != nil {
		t.Fatalf("数注册行: %v", err)
	}
	if n != 0 {
		t.Errorf("未配置能力源不得写注册行，实际 %d 行", n)
	}
}

// TestWorkerCapabilityAntiStarvation：全 worker 都不具备意图的能力 → 谁都能领
// （防饿死，卡面明示）——recon-only worker 领走 exploit 意图。
func TestWorkerCapabilityAntiStarvation(t *testing.T) {
	s, e, pg, task, tid := newCapabilityTest(t)
	s.engine.WorkerCapabilitySource = func(tk *Task, workerName string) []string {
		if workerName == "work#1" {
			return []string{"recon"}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")
	waitForRegistrations(t, pg, tid, "work#1")

	id := capabilityIntentWithKind(t, task, "exploit")
	task.NotifyWorkers()
	waitFor(t, 2*time.Second, func() bool { return claimedBy(t, pg, id) != "" })
	if got := claimedBy(t, pg, id); got != "work#1" {
		t.Errorf("全不匹配时应放行防饿死，认领者 %q", got)
	}
}

// TestWorkerCapabilityVocabularyBase：能力词表基座是 intent_kind——注册入口
// 归一（"RECON"/"信息收集" → recon 去重），认领按规范词匹配。
func TestWorkerCapabilityVocabularyBase(t *testing.T) {
	s, e, pg, task, tid := newCapabilityTest(t)
	s.engine.WorkerCapabilitySource = func(tk *Task, workerName string) []string {
		if workerName == "work#1" {
			return []string{"RECON", "信息收集"} // 大写 + 自由文本别名 → 都归 recon
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.workerLoop(ctx, task, "work#1")
	waitForRegistrations(t, pg, tid, "work#1")

	caps, err := pg.WorkerCapabilities(tid, "work#1")
	if err != nil {
		t.Fatalf("读注册: %v", err)
	}
	if len(caps) != 1 || caps[0] != pgdb.IntentKindRecon {
		t.Errorf("注册应归一为 [recon]，实际 %v", caps)
	}
	id := capabilityIntentWithKind(t, task, "recon")
	task.NotifyWorkers()
	waitFor(t, 2*time.Second, func() bool { return claimedBy(t, pg, id) != "" })
	if got := claimedBy(t, pg, id); got != "work#1" {
		t.Errorf("归一后应匹配 recon 意图，认领者 %q", got)
	}
}

// TestWorkerCapabilityExitCleanup：worker 退出删自己的注册行（防僵尸能力）。
func TestWorkerCapabilityExitCleanup(t *testing.T) {
	s, e, pg, task, tid := newCapabilityTest(t)
	s.engine.WorkerCapabilitySource = func(tk *Task, workerName string) []string {
		if workerName == "work#1" {
			return []string{"recon"}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.workerLoop(ctx, task, "work#1")
		close(done)
	}()
	waitForRegistrations(t, pg, tid, "work#1")

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 workerLoop 未退出")
	}
	caps, err := pg.WorkerCapabilities(tid, "work#1")
	if err != nil {
		t.Fatalf("读注册: %v", err)
	}
	if len(caps) != 0 {
		t.Errorf("worker 退出后注册行应清空，实际 %v", caps)
	}
}
