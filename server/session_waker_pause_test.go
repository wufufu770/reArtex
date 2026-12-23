package server

// LOOP-WAKE-1：任务被用户暂停时，会话唤醒器只拦「agent 接力」（depth>0），
// 人发消息（depth=0）照常；暂停期间接力请求入队，恢复后 drain。
//
// 集成层照既有 harness（NewManager + testServerCtx + New）；无 PG 则 Skip。
// 无 LLM 时唤醒 turn 立刻失败 —— 失败路径本身可观察（唤醒提示先落 transcript），
// 等待用轮询。

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// newPausedWakeTest 是暂停闸门用例的底座：派生库 + 会话（pentest 在席）+
// 绑定并暂停的任务。返回的会话主绑定任务处于用户暂停状态。
func newPausedWakeTest(t *testing.T) (*Server, *db.DB, int64, *Task) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	pg := m.pg
	sess := &db.Session{Name: fmt.Sprintf("暂停唤醒-%d", tmpSuffix()), Kind: db.SessionKindChat}
	sid, err := pg.CreateSession(sess)
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteSession(sid) })
	if err := pg.AddSessionMember(sid, "pentest", db.SessionRoleMember, db.SessionPresenceListening); err != nil {
		t.Fatalf("加成员失败: %v", err)
	}
	task, err := m.CreateTaskWithOptions("暂停唤醒用例", "验证暂停闸门", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatalf("任务 id 不是数值: %v", err)
	}
	if ok, err := pg.BindSessionTask(sid, taskID); err != nil || !ok {
		t.Fatalf("绑定会话任务失败: ok=%v err=%v", ok, err)
	}
	if err := m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatalf("暂停任务失败: %v", err)
	}
	return s, pg, sid, task
}

// pendingWakes 读某成员线程的暂存队列（拷贝，避免持锁断言）。
func pendingWakes(s *Server, busyKey string) []pendingWake {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	return append([]pendingWake(nil), s.sessionWakePending[busyKey]...)
}

// busyOccupied 读某成员线程的 busy 标志。
func busyOccupied(s *Server, busyKey string) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	return s.chatBusy[busyKey]
}

// waitForConvPrompt 轮询成员的对话线程，直到 transcript 里出现 needle。
func waitForConvPrompt(t *testing.T, pg *db.DB, convID int64, needle string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		acts, _, err := pg.ConvActivityList(convID, 0, 50)
		if err == nil {
			for _, a := range acts {
				d := a.Summary
				if dd, err := pg.ConvActivityDetail(convID, a.ID); err == nil {
					d += dd
				}
				if strings.Contains(d, needle) {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("15s 内 transcript 未出现 %q", needle)
}

// TestSessionWakePausedQueuesRelayWithoutBusy 钉住暂停闸门的三件事（LOOP-WAKE-1）：
// 任务暂停 + agent 接力（depth=1）⇒ 不起 turn、消息入队 1 条、busyKey 未被占
// （闸门在占 busy 之前；先占 busy 再排队会让成员永久冻结）。
func TestSessionWakePausedQueuesRelayWithoutBusy(t *testing.T) {
	s, pg, sid, _ := newPausedWakeTest(t)
	conv, err := pg.SessionConversationFor(sid, "pentest")
	if err != nil {
		t.Fatalf("预建线程失败: %v", err)
	}
	busyKey := s.convBusyKey(conv.ID)
	msg := &db.SessionMessage{ID: 1, SessionID: sid, FromAgent: "auto", ToAgent: "pentest",
		Kind: db.SessionMessageKindNote, Body: "@pentest 接力消息"}
	s.wakeSessionAgents(sid, []string{"pentest"}, msg, 1, "", "", false)

	q := pendingWakes(s, busyKey)
	if len(q) != 1 {
		t.Fatalf("暂停期间接力应入队 1 条，实际 %d", len(q))
	}
	if q[0].depth != 1 {
		t.Fatalf("入队深度应为 1，实际 %d", q[0].depth)
	}
	if busyOccupied(s, busyKey) {
		t.Fatalf("暂停排队不应占 busyKey（没有 turn 会去清它）")
	}
	if mem, ok := sessionMemberByKey(pg, sid, "pentest"); !ok || mem.Presence == db.SessionPresenceWorking {
		t.Fatalf("排队路径不应置 presence=working，实际 %q (ok=%v)", mem.Presence, ok)
	}
}

// TestSessionWakePausedAllowsHumanTurn 钉住「人发消息照常」：任务暂停，但
// depth=0 的唤醒不进队列，turn 照常起（无 LLM ⇒ 失败路径，唤醒提示已落 transcript）。
func TestSessionWakePausedAllowsHumanTurn(t *testing.T) {
	s, pg, sid, _ := newPausedWakeTest(t)
	conv, err := pg.SessionConversationFor(sid, "pentest")
	if err != nil {
		t.Fatalf("预建线程失败: %v", err)
	}
	busyKey := s.convBusyKey(conv.ID)
	msg := &db.SessionMessage{ID: 2, SessionID: sid, Kind: db.SessionMessageKindNote,
		Body: "@pentest 人工消息，暂停也应处理"}
	s.wakeSessionAgents(sid, []string{"pentest"}, msg, 0, "", "", false)

	if q := pendingWakes(s, busyKey); len(q) != 0 {
		t.Fatalf("人消息（depth=0）不应入队，实际 %d 条", len(q))
	}
	waitForConvPrompt(t, pg, conv.ID, "【群聊唤醒】")
}

// TestSessionWakeResumeDrainsQueuedRelay 钉住恢复出口：暂停期间 drain 不投递
// （队列原样保留）；SetTaskPaused(false) 后 drainPausedSessionWakes 把积压的
// 接力合并成一条后续唤醒投递出去 ⇒ 队列清空、turn 起（合并提示落 transcript）。
func TestSessionWakeResumeDrainsQueuedRelay(t *testing.T) {
	s, pg, sid, task := newPausedWakeTest(t)
	conv, err := pg.SessionConversationFor(sid, "pentest")
	if err != nil {
		t.Fatalf("预建线程失败: %v", err)
	}
	busyKey := s.convBusyKey(conv.ID)
	msg := &db.SessionMessage{ID: 3, SessionID: sid, FromAgent: "auto", ToAgent: "pentest",
		Kind: db.SessionMessageKindNote, Body: "@pentest 暂停期间的接力"}
	s.wakeSessionAgents(sid, []string{"pentest"}, msg, 1, "", "", false)
	if q := pendingWakes(s, busyKey); len(q) != 1 {
		t.Fatalf("暂停期间接力应入队 1 条，实际 %d", len(q))
	}

	// 暂停期间 drain：不投递、不丢消息（队列原样保留）。
	s.drainPendingWake(sid, "pentest", conv, 0, "")
	if q := pendingWakes(s, busyKey); len(q) != 1 {
		t.Fatalf("暂停期间 drain 不应弹出队列，实际剩 %d 条", len(q))
	}

	// 恢复：持久化标志清除后，从 resumed 出口统一 drain。
	if err := s.m.SetTaskPaused(task.ID, false); err != nil {
		t.Fatalf("恢复任务失败: %v", err)
	}
	s.drainPausedSessionWakes(task.ID)

	waitForConvPrompt(t, pg, conv.ID, "你上一轮跑动期间")
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if len(pendingWakes(s, busyKey)) == 0 && !busyOccupied(s, busyKey) {
			if mem, ok := sessionMemberByKey(pg, sid, "pentest"); ok && mem.Presence == db.SessionPresenceListening {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	mem, _ := sessionMemberByKey(pg, sid, "pentest")
	t.Fatalf("恢复后后续唤醒未收尾：队列=%d busy=%v presence=%q",
		len(pendingWakes(s, busyKey)), busyOccupied(s, busyKey), mem.Presence)
}

// TestQueuePendingWakeCapKeepsNewest 钉住单键上限：超过 sessionWakePendingCap
// 丢最早的（新消息优先）。
func TestQueuePendingWakeCapKeepsNewest(t *testing.T) {
	s := &Server{sessionWakePending: map[string][]pendingWake{}}
	for i := 1; i <= sessionWakePendingCap+1; i++ {
		s.queuePendingWake("k", db.SessionMessage{ID: int64(i)}, 1)
	}
	q := s.sessionWakePending["k"]
	if len(q) != sessionWakePendingCap {
		t.Fatalf("队列应封顶 %d，实际 %d", sessionWakePendingCap, len(q))
	}
	if q[0].msg.ID != 2 || q[len(q)-1].msg.ID != int64(sessionWakePendingCap+1) {
		t.Fatalf("应丢最早一条，实际首=%d 尾=%d", q[0].msg.ID, q[len(q)-1].msg.ID)
	}
}
