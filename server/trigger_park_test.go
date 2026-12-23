package server

// LOOP-TRIG-1 验收：任务被用户暂停时，agent 触发事件停泊到持久队列而不发起
// LLM 请求、不丢事件、不阻塞其它任务；恢复/重启后从 resume 出口或 sweep 兜底
// 投递。独立新测试文件，不改既有测试。

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// parkTestProvider 是永不被调用的假 provider：本文件的用例把 Server.ctx 预先
// 取消，trigger pump 因此只入队不启动 run ⇒ runTriggeredRun 的 LLM 路径不进入。
type parkTestProvider struct{}

func (parkTestProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("trigger park tests must not call the model")
}

func (parkTestProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("trigger park tests must not call the model"))
	}
}

// newTriggerParkTestServer 起一个不自动运行调度器的 Server：
//   - ctx 已取消 ⇒ StartTriggeredRun 只入队（pumpLocked 早退），发火可观察且
//     零 LLM 调用；drain/守卫路径可直接调用；
//   - chatAgent 非 nil ⇒ StartTriggeredRun 的前置检查通过（不会静默丢发火）。
func newTriggerParkTestServer(t *testing.T) *Server {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	return newTriggerParkTestServerWithManager(t, m)
}

func newTriggerParkTestServerWithManager(t *testing.T, m *Manager) *Server {
	t.Helper()
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &Server{
		m: m, ctx: ctx, engine: NewEngine(m),
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{},
		triggerQ: map[string][]triggeredRun{}, triggerActive: map[string]int{}, triggerCfg: map[string]triggerBehavior{},
	}
	s.chatAgent = agent.NewChatAgent(parkTestProvider{}, "test", m.dir, nil, 10000)
	return s
}

// parkTestTask 建一个任务，并在用例结束时删除任务与其停泊键。
func parkTestTask(t *testing.T, s *Server, desc string) (*Task, int64) {
	t.Helper()
	task, err := s.m.CreateTask(desc, "停泊测试目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.DeleteTask(task.ID, DeleteTaskOptions{}) })
	id, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, triggerParkStateKey(id))
	})
	return task, id
}

// parkFindingWatermark 是当前全库 finding 的最大节点 id（播种水位用）。
func parkFindingWatermark(t *testing.T, s *Server) int64 {
	t.Helper()
	events, err := s.m.pg.NewFindingsSince(0)
	if err != nil {
		t.Fatal(err)
	}
	var max int64
	for _, e := range events {
		if e.NodeID > max {
			max = e.NodeID
		}
	}
	return max
}

// parkTestFinding 给任务加一条 finding 节点，返回它的节点 id（水位/去重键用）。
func parkTestFinding(t *testing.T, s *Server, task *Task) int64 {
	t.Helper()
	if _, err := task.Store.AddNode(db.KindFinding,
		map[string]any{"summary": "摘要", "vulnclass": "sqli", "severity": "high"},
		0, "confirmed", "worker", nil); err != nil {
		t.Fatal(err)
	}
	return parkFindingWatermark(t, s)
}

// setSchedStateForTest 写一个调度器水位并在用例结束时还原。
func setSchedStateForTest(t *testing.T, pg *db.DB, key, value string) {
	t.Helper()
	old, err := pg.GetSchedState(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSchedState(key, value); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if old == "" {
			_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, key)
			return
		}
		_ = pg.SetSchedState(key, old)
	})
}

func parkedCount(t *testing.T, s *Server, taskID int64) int {
	t.Helper()
	items, err := s.parkedTriggers(taskID)
	if err != nil {
		t.Fatal(err)
	}
	return len(items)
}

func triggerQueueLen(s *Server, agentKey string) int {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return len(s.triggerQ[agentKey])
}

func triggerQueueSnapshot(s *Server, agentKey string) []triggeredRun {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return append([]triggeredRun(nil), s.triggerQ[agentKey]...)
}

// TestTriggerParkPausedFindingKeepsEventAndAdvancesWatermark：暂停任务的 finding
// 触发 ⇒ 停泊 1 条、不发起运行（队列为空）、水位照常推进。
func TestTriggerParkPausedFindingKeepsEventAndAdvancesWatermark(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "停泊 finding")
	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	last := parkFindingWatermark(t, s)
	nodeID := parkTestFinding(t, s, task)
	setSchedStateForTest(t, s.m.pg, schedKeyLastFinding, strconv.FormatInt(last, 10))

	tr := &db.AgentTrigger{ID: 4242, AgentKey: "parker", OnFinding: true, FindingMessage: "处理 finding"}
	newScheduler(s).fireFindings([]*db.AgentTrigger{tr})

	if n := parkedCount(t, s, taskID); n != 1 {
		t.Fatalf("暂停任务应停泊 1 条事件，实际 %d", n)
	}
	items, err := s.parkedTriggers(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if want := triggerParkKey("finding", nodeID, tr.ID); items[0].Key != want {
		t.Fatalf("停泊键应为 %q，实际 %q", want, items[0].Key)
	}
	if items[0].Message != "处理 finding"+"\n\n【本次由任务发现 finding 触发】\n发现: [sqli/high] 摘要" {
		t.Fatalf("停泊事件正文应原样保留: %q", items[0].Message)
	}
	if got, _ := s.m.pg.GetSchedState(schedKeyLastFinding); got != strconv.FormatInt(nodeID, 10) {
		t.Fatalf("水位应照常推进到 %d，实际 %q", nodeID, got)
	}
	if n := triggerQueueLen(s, "parker"); n != 0 {
		t.Fatalf("暂停任务不得发起运行，队列 %d", n)
	}
}

// TestTriggerParkPausedTaskDoesNotBlockActiveTask：同一 tick 里 A 暂停、B 活跃
// ⇒ B 照常发火，A 停泊（不队头阻塞）。
func TestTriggerParkPausedTaskDoesNotBlockActiveTask(t *testing.T) {
	s := newTriggerParkTestServer(t)
	paused, pausedID := parkTestTask(t, s, "暂停任务")
	active, activeID := parkTestTask(t, s, "活跃任务")
	if err := s.m.SetTaskPaused(paused.ID, true); err != nil {
		t.Fatal(err)
	}
	last := parkFindingWatermark(t, s)
	parkTestFinding(t, s, paused)
	parkTestFinding(t, s, active)
	setSchedStateForTest(t, s.m.pg, schedKeyLastFinding, strconv.FormatInt(last, 10))

	newScheduler(s).fireFindings([]*db.AgentTrigger{{ID: 7, AgentKey: "parker", OnFinding: true}})

	if n := parkedCount(t, s, pausedID); n != 1 {
		t.Fatalf("暂停任务 A 应停泊 1 条，实际 %d", n)
	}
	if n := parkedCount(t, s, activeID); n != 0 {
		t.Fatalf("活跃任务 B 不应停泊，实际 %d", n)
	}
	q := triggerQueueSnapshot(s, "parker")
	if len(q) != 1 || q[0].taskID != activeID {
		t.Fatalf("活跃任务 B 应发火入队，实际队列 %+v", q)
	}
}

// TestTriggerParkResumeDrains：resume 出口把停泊事件投递出去；暂停期间 drain
// 不投递、不丢。
func TestTriggerParkResumeDrains(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "恢复 drain")
	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	last := parkFindingWatermark(t, s)
	parkTestFinding(t, s, task)
	setSchedStateForTest(t, s.m.pg, schedKeyLastFinding, strconv.FormatInt(last, 10))
	newScheduler(s).fireFindings([]*db.AgentTrigger{{ID: 8, AgentKey: "parker", OnFinding: true, FindingMessage: "恢复后处理"}})

	// 暂停期间 drain：不投递、不丢。
	s.drainParkedTriggers(taskID)
	if n := parkedCount(t, s, taskID); n != 1 {
		t.Fatalf("暂停期间 drain 不应弹出停泊队列，实际剩 %d", n)
	}
	if n := triggerQueueLen(s, "parker"); n != 0 {
		t.Fatalf("暂停期间 drain 不得发起运行，队列 %d", n)
	}

	if err := s.m.SetTaskPaused(task.ID, false); err != nil {
		t.Fatal(err)
	}
	s.drainParkedTriggers(taskID)
	if n := parkedCount(t, s, taskID); n != 0 {
		t.Fatalf("恢复后停泊队列应清空，实际剩 %d", n)
	}
	q := triggerQueueSnapshot(s, "parker")
	if len(q) != 1 || q[0].taskID != taskID || !strings.Contains(q[0].message, "恢复后处理") {
		t.Fatalf("恢复后应投递原事件，实际队列 %+v", q)
	}
}

// TestTriggerParkSurvivesRestartAndSweepDrains：停泊在 DB 而非内存 ⇒ 同一 pg 上
// 新建 Manager/Scheduler（模拟重启）后 sweep 仍能 drain。
func TestTriggerParkSurvivesRestartAndSweepDrains(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "重启后 sweep")
	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	last := parkFindingWatermark(t, s)
	parkTestFinding(t, s, task)
	setSchedStateForTest(t, s.m.pg, schedKeyLastFinding, strconv.FormatInt(last, 10))
	newScheduler(s).fireFindings([]*db.AgentTrigger{{ID: 9, AgentKey: "parker", OnFinding: true, FindingMessage: "跨重启事件"}})
	if n := parkedCount(t, s, taskID); n != 1 {
		t.Fatalf("前置：应停泊 1 条，实际 %d", n)
	}
	if err := s.m.SetTaskPaused(task.ID, false); err != nil {
		t.Fatal(err)
	}

	// 重启：同一个数据库上全新的 Manager（从 PG 重新加载任务与状态）。
	m2, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m2.Close() })
	m2.LoadExisting() // 重启语义：从 PG 任务登记表重建内存句柄
	s2 := newTriggerParkTestServerWithManager(t, m2)

	newScheduler(s2).s.sweepParkedTriggers()

	if n := parkedCount(t, s2, taskID); n != 0 {
		t.Fatalf("重启 sweep 后停泊队列应清空，实际剩 %d", n)
	}
	q := triggerQueueSnapshot(s2, "parker")
	if len(q) != 1 || q[0].taskID != taskID || !strings.Contains(q[0].message, "跨重启事件") {
		t.Fatalf("重启 sweep 应投递原事件，实际队列 %+v", q)
	}
}

// TestTriggerParkDedupesSameKey：同 task 停泊数组内按键去重；合并项子键排序后
// 哈希与顺序无关。
func TestTriggerParkDedupesSameKey(t *testing.T) {
	s := newTriggerParkTestServer(t)
	_, taskID := parkTestTask(t, s, "去重")
	p := parkedTrigger{Key: "finding:1:2", AgentKey: "a", Title: "t", Message: "m", TaskID: taskID, Mergeable: true}
	if err := s.parkTrigger(taskID, p); err != nil {
		t.Fatal(err)
	}
	if err := s.parkTrigger(taskID, p); err != nil {
		t.Fatal(err)
	}
	if n := parkedCount(t, s, taskID); n != 1 {
		t.Fatalf("同键应去重为 1 条，实际 %d", n)
	}

	ab := mergedTriggerParkKey([]string{"b", "a"})
	ba := mergedTriggerParkKey([]string{"a", "b"})
	if ab != ba {
		t.Fatalf("合并键应与子键顺序无关: %q != %q", ab, ba)
	}
	if !strings.HasPrefix(ab, "merged:") || len(ab) != len("merged:")+16 {
		t.Fatalf("合并键应为 merged:<16 hex>，实际 %q", ab)
	}
	if single := mergedTriggerParkKey([]string{"finding:1:2"}); single != "finding:1:2" {
		t.Fatalf("单子键应原样返回，实际 %q", single)
	}
}

// TestTriggerParkCapDropsOldest：每任务上限 100，溢出丢最旧并计数。
func TestTriggerParkCapDropsOldest(t *testing.T) {
	s := newTriggerParkTestServer(t)
	_, taskID := parkTestTask(t, s, "上限")
	before := schedCounters.triggerParkDrops.Load()
	const extra = 3
	for i := 0; i < triggerParkedCap+extra; i++ {
		p := parkedTrigger{Key: fmt.Sprintf("finding:%d:1", i), AgentKey: "a", Title: "t", Message: "m", TaskID: taskID, Mergeable: true}
		if err := s.parkTrigger(taskID, p); err != nil {
			t.Fatal(err)
		}
	}
	items, err := s.parkedTriggers(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != triggerParkedCap {
		t.Fatalf("停泊队列应封顶 %d，实际 %d", triggerParkedCap, len(items))
	}
	if want := fmt.Sprintf("finding:%d:1", extra); items[0].Key != want {
		t.Fatalf("应丢最旧，队首应为 %q，实际 %q", want, items[0].Key)
	}
	if got := schedCounters.triggerParkDrops.Load() - before; got != extra {
		t.Fatalf("丢弃计数应为 %d，实际 %d", extra, got)
	}
}

// TestTriggerDequeGuardReParksWhilePaused：暂停前/恢复入队后再次暂停的条目在
// 出队守卫处整条转停泊，不建会话、不发起 LLM 请求。
func TestTriggerDequeGuardReParksWhilePaused(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "出队守卫")
	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	var convBefore int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM conversations WHERE agent_key='parker'`).Scan(&convBefore); err != nil {
		t.Fatal(err)
	}
	item := triggeredRun{
		agentKey: "parker", title: fmt.Sprintf("finding 触发 · task#%d", taskID),
		message: "已入队的事件正文", taskID: taskID, taskDesc: "d", taskGoal: "g", mergeable: true,
	}
	s.runTriggeredRun(item)

	if n := parkedCount(t, s, taskID); n != 1 {
		t.Fatalf("出队守卫应转停泊 1 条，实际 %d", n)
	}
	items, err := s.parkedTriggers(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Key != runParkKey(item) || items[0].Message != "已入队的事件正文" || items[0].TaskID != taskID {
		t.Fatalf("停泊条目应保留整条运行信息: %+v", items[0])
	}
	var convAfter int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM conversations WHERE agent_key='parker'`).Scan(&convAfter); err != nil {
		t.Fatal(err)
	}
	if convAfter != convBefore {
		t.Fatalf("暂停任务不得新建会话: %d → %d", convBefore, convAfter)
	}
}

// TestTriggerIntervalIgnoresTaskPause：interval 触发器是 agent 级时钟
// （taskID=0），任务暂停不影响它，也不会产生停泊。
func TestTriggerIntervalIgnoresTaskPause(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "interval 任务")
	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	tr := &db.AgentTrigger{ID: 99, AgentKey: "parker", IntervalSec: 60, IntervalMessage: "定时正文"}
	newScheduler(s).fireIntervals([]*db.AgentTrigger{tr})
	if n := triggerQueueLen(s, "parker"); n != 1 {
		t.Fatalf("interval 应照常发火，队列 %d", n)
	}
	if n := parkedCount(t, s, taskID); n != 0 {
		t.Fatalf("interval 不应产生停泊，实际 %d", n)
	}
}

// TestTriggerParkSweepDropsTerminalTask：终态任务的停泊队列由 sweep 显式丢弃
// 并计数（它永远不会再恢复）。
func TestTriggerParkSweepDropsTerminalTask(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "终态丢弃")
	p := parkedTrigger{Key: "finding:5:1", AgentKey: "a", Title: "t", Message: "m", TaskID: taskID, Mergeable: true}
	if err := s.parkTrigger(taskID, p); err != nil {
		t.Fatal(err)
	}
	task.updateLifecycle(func(st *taskLifecycleState) { st.Status = "done" })
	before := schedCounters.triggerParkDrops.Load()
	s.sweepParkedTriggers()
	if n := parkedCount(t, s, taskID); n != 0 {
		t.Fatalf("终态任务的停泊队列应被丢弃，实际剩 %d", n)
	}
	if got := schedCounters.triggerParkDrops.Load() - before; got != 1 {
		t.Fatalf("丢弃计数应为 1，实际 %d", got)
	}
}

// TestTriggerResumeControlDrainsParked：真正的 resume 控制链出口（applyTaskControl）
// 成功后会 drain 停泊队列；失败路径不 drain 由 applyTaskControlInner 的提前 return
// 保证（此处只钉成功出口）。
func TestTriggerResumeControlDrainsParked(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "resume 控制链")
	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	s.engine.Pause(task.ID, agent.AbortPausedByUser)
	p := parkedTrigger{Key: "finding:77:1", AgentKey: "parker",
		Title: fmt.Sprintf("finding 触发 · task#%d", taskID), Message: "控制链恢复事件", TaskID: taskID, Mergeable: true}
	if err := s.parkTrigger(taskID, p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applyTaskControl(task, "resume"); err != nil {
		t.Fatalf("resume 失败: %v", err)
	}
	if n := parkedCount(t, s, taskID); n != 0 {
		t.Fatalf("resume 成功后停泊队列应清空，实际剩 %d", n)
	}
	q := triggerQueueSnapshot(s, "parker")
	if len(q) != 1 || q[0].taskID != taskID || q[0].message != "控制链恢复事件" {
		t.Fatalf("resume 出口应投递原事件，实际队列 %+v", q)
	}
}

// TestTriggerParkPausedGoalMarksFiredAndDrains：goal 型发火点停泊成功后仍标记
// fired（不重复触发同一 goal），恢复后 drain 原事件。
func TestTriggerParkPausedGoalMarksFiredAndDrains(t *testing.T) {
	s := newTriggerParkTestServer(t)
	task, taskID := parkTestTask(t, s, "goal 停泊")
	goalID, err := task.Store.AddNode(db.KindGoal, map[string]any{"text": "停泊目标"}, 0, "met", "system", nil)
	if err != nil {
		t.Fatal(err)
	}
	sc := newScheduler(s)
	// 播种 fired 集合：共享库里其它任务的 met goal 全部置为已触发，只留本用例
	// 的 goal 未触发（否则会替别的任务发火，污染断言）。
	fired := sc.firedGoalSet()
	all, err := s.m.pg.MetGoals()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		fired[e.NodeID] = true
	}
	delete(fired, goalID)
	oldRaw, _ := s.m.pg.GetSchedState(schedKeyFiredGoals)
	sc.saveFiredGoalSet(fired)
	t.Cleanup(func() {
		if oldRaw == "" {
			_, _ = s.m.pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, schedKeyFiredGoals)
			return
		}
		_ = s.m.pg.SetSchedState(schedKeyFiredGoals, oldRaw)
	})

	if err := s.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	sc.fireGoals([]*db.AgentTrigger{{ID: 5, AgentKey: "parker", OnGoalMet: true, GoalMessage: "处理目标"}})

	if n := parkedCount(t, s, taskID); n != 1 {
		t.Fatalf("暂停任务的 goal 触发应停泊 1 条，实际 %d", n)
	}
	if !sc.firedGoalSet()[goalID] {
		t.Fatal("停泊成功后 goal 应标记 fired（避免下轮重复触发）")
	}
	if err := s.m.SetTaskPaused(task.ID, false); err != nil {
		t.Fatal(err)
	}
	s.drainParkedTriggers(taskID)
	q := triggerQueueSnapshot(s, "parker")
	if len(q) != 1 || q[0].taskID != taskID || !strings.Contains(q[0].message, "处理目标") {
		t.Fatalf("恢复后应投递原 goal 事件，实际队列 %+v", q)
	}
}
