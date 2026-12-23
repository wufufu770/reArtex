package server

// TASKCTX-1：会话→任务身份的唯一解析器
// resolveConversationTaskIdentity 的验收用例：
// conversations.task_id 优先 > 任务大厅群成员绑定 > 会话绑定（sessions.task_id）。
// 本文件只放新增用例，不改既有测试（session_bind_test.go 仍钉 session 回落本身）。

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestResolveConversationTaskIdentityPriority(t *testing.T) {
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

	tk1, err := m.CreateTaskWithOptions("身份任务一", "目标一", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务一失败: %v", err)
	}
	task1, _ := strconvParseTaskID(tk1.ID)
	t.Cleanup(func() { _ = pg.DeleteTask(task1) })
	tk2, err := m.CreateTaskWithOptions("身份任务二", "目标二", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务二失败: %v", err)
	}
	task2, _ := strconvParseTaskID(tk2.ID)
	t.Cleanup(func() { _ = pg.DeleteTask(task2) })

	sid, err := pg.CreateSession(&db.Session{Name: fmt.Sprintf("身份会话-%d", tmpSuffix()), Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteSession(sid) })
	if ok, err := pg.BindSessionTask(sid, task2); err != nil || !ok {
		t.Fatalf("会话绑定任务二失败: ok=%v err=%v", ok, err)
	}

	// 独立对话：挂到绑定任务二的会话上。
	conv, err := pg.CreateConversation("pentest", fmt.Sprintf("身份对话-%d", tmpSuffix()), nil)
	if err != nil {
		t.Fatalf("建对话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteConversation(conv.ID) })
	if _, err := pg.Exec(`UPDATE conversations SET session_id=$2 WHERE id=$1`, conv.ID, sid); err != nil {
		t.Fatalf("挂会话失败: %v", err)
	}

	// 1) 无直接身份：回落会话绑定（sessions.task_id）。
	if got, gotExp, ok := s.resolveConversationTaskIdentity(conv.ID); !ok || got != task2 || gotExp != tk2.ExpID {
		t.Fatalf("应回落会话绑定任务 %d(exp %d): got=%d exp=%d ok=%v", task2, tk2.ExpID, got, gotExp, ok)
	}

	// 2) 直接身份优先于会话绑定。
	if err := pg.SetConversationTask(conv.ID, task1); err != nil {
		t.Fatalf("写任务身份失败: %v", err)
	}
	if got, gotExp, ok := s.resolveConversationTaskIdentity(conv.ID); !ok || got != task1 || gotExp != tk1.ExpID {
		t.Fatalf("conversations.task_id 应优先（任务 %d exp %d）: got=%d exp=%d ok=%v", task1, tk1.ExpID, got, gotExp, ok)
	}

	// 3) 大厅群成员优先于会话绑定（回落顺序 hall > session）。
	hallConv, err := pg.CreateConversation("auto", fmt.Sprintf("大厅-%d", tmpSuffix()), nil)
	if err != nil {
		t.Fatalf("建大厅对话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteConversation(hallConv.ID) })
	groupID, err := pg.CreateChatGroup(&db.ChatGroup{
		ConversationID: hallConv.ID, TaskID: task1, Name: fmt.Sprintf("身份群-%d", tmpSuffix()),
	})
	if err != nil {
		t.Fatalf("建群失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteChatGroup(groupID) })
	memberConv, err := pg.CreateConversation("pentest", fmt.Sprintf("成员-%d", tmpSuffix()), nil)
	if err != nil {
		t.Fatalf("建成员对话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteConversation(memberConv.ID) })
	if err := pg.AddChatGroupMember(groupID, "pentest", &memberConv.ID, "member"); err != nil {
		t.Fatalf("加群成员失败: %v", err)
	}
	if _, err := pg.Exec(`UPDATE conversations SET session_id=$2 WHERE id=$1`, memberConv.ID, sid); err != nil {
		t.Fatalf("成员对话挂会话失败: %v", err)
	}
	if got, gotExp, ok := s.resolveConversationTaskIdentity(memberConv.ID); !ok || got != task1 || gotExp != tk1.ExpID {
		t.Fatalf("大厅绑定应优先于会话绑定（任务 %d exp %d）: got=%d exp=%d ok=%v", task1, tk1.ExpID, got, gotExp, ok)
	}

	// 4) 直接身份也优先于大厅。
	if err := pg.SetConversationTask(memberConv.ID, task2); err != nil {
		t.Fatalf("成员对话写任务身份失败: %v", err)
	}
	if got, _, ok := s.resolveConversationTaskIdentity(memberConv.ID); !ok || got != task2 {
		t.Fatalf("conversations.task_id 应优先于大厅绑定（任务 %d）: got=%d ok=%v", task2, got, ok)
	}

	// 5) 三路都没有：独立聊天解析为空。
	bareConv, err := pg.CreateConversation("pentest", fmt.Sprintf("独立-%d", tmpSuffix()), nil)
	if err != nil {
		t.Fatalf("建独立对话失败: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteConversation(bareConv.ID) })
	if got, gotExp, ok := s.resolveConversationTaskIdentity(bareConv.ID); ok || got != 0 || gotExp != 0 {
		t.Fatalf("无任何绑定时应解析为空: got=%d exp=%d ok=%v", got, gotExp, ok)
	}
}

// TestMergeAllRunsKeepsEveryTaskID 钉 TASKCTX-1 的第二半：merge_mode=all 的合并
// 条目保留全部来源任务（去重、首个出现顺序），不再只剩首个 taskID。
func TestMergeAllRunsKeepsEveryTaskID(t *testing.T) {
	mk := func(taskID int64, msg string) triggeredRun {
		return triggeredRun{agentKey: "a", taskID: taskID, message: msg, mergeable: true}
	}
	out := mergeAllRuns([]triggeredRun{
		mk(7, "a"), mk(9, "b"), mk(7, "c"), mk(0, "interval"),
	})
	if want := []int64{7, 9}; !reflect.DeepEqual(out.taskIDs, want) {
		t.Fatalf("合并条目应保留全部任务 id（去重、首个出现顺序）: got %v want %v", out.taskIDs, want)
	}
	if out.taskID != 7 {
		t.Fatalf("主身份保持首个任务: got %d", out.taskID)
	}
	// 单条也规范化：taskIDs 带上唯一任务，下游不必区分空/单元素。
	if got := mergeAllRuns([]triggeredRun{mk(3, "x")}).taskIDs; !reflect.DeepEqual(got, []int64{3}) {
		t.Fatalf("单条合并也应带 taskIDs: got %v", got)
	}
}
