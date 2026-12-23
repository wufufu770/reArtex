package db

// TASKCTX-1：conversations.task_id 是会话→任务身份的直接来源。
// 本文件只放新增用例，不改既有测试。

import "testing"

func TestSetResolveConversationTask(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTask("身份任务", "验证会话任务身份", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	conv, err := d.CreateConversation("pentest", "身份对话", nil)
	if err != nil {
		t.Fatalf("建对话失败: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteConversation(conv.ID) })

	// 未写身份：ok=false 且不报错。
	if id, ok, err := d.ResolveConversationTask(conv.ID); err != nil || ok || id != 0 {
		t.Fatalf("未绑定应解析为空: id=%d ok=%v err=%v", id, ok, err)
	}
	// 不存在的对话：同样按「无身份」处理，不制造基础设施错误。
	if id, ok, err := d.ResolveConversationTask(999999999); err != nil || ok || id != 0 {
		t.Fatalf("不存在的对话应解析为空: id=%d ok=%v err=%v", id, ok, err)
	}

	if err := d.SetConversationTask(conv.ID, task.ID); err != nil {
		t.Fatalf("写任务身份失败: %v", err)
	}
	// 幂等：重复写同值无副作用。
	if err := d.SetConversationTask(conv.ID, task.ID); err != nil {
		t.Fatalf("重复写任务身份应幂等: %v", err)
	}
	if id, ok, err := d.ResolveConversationTask(conv.ID); err != nil || !ok || id != task.ID {
		t.Fatalf("应解析到任务 %d: id=%d ok=%v err=%v", task.ID, id, ok, err)
	}

	// 软删除的任务不再构成身份（与 hall/session 回落链同口径）。
	if _, err := d.Exec(`UPDATE tasks SET deleted_at=now() WHERE id=$1`, task.ID); err != nil {
		t.Fatalf("软删任务失败: %v", err)
	}
	if id, ok, err := d.ResolveConversationTask(conv.ID); err != nil || ok || id != 0 {
		t.Fatalf("任务软删后应解析为空: id=%d ok=%v err=%v", id, ok, err)
	}
	// 恢复后重新可解析。
	if _, err := d.Exec(`UPDATE tasks SET deleted_at=NULL WHERE id=$1`, task.ID); err != nil {
		t.Fatalf("恢复任务失败: %v", err)
	}
	if id, ok, err := d.ResolveConversationTask(conv.ID); err != nil || !ok || id != task.ID {
		t.Fatalf("恢复后应重新解析到任务 %d: id=%d ok=%v err=%v", task.ID, id, ok, err)
	}

	// 不存在的对话写身份报错（不是静默 no-op）。
	if err := d.SetConversationTask(999999999, task.ID); err == nil {
		t.Fatalf("不存在的对话写身份应报错")
	}
}

// TestCreateFindingRetestWritesConversationTask 钉「复测会话在创建事务里写入
// conversations.task_id」：finding 的任务归属直接成为会话身份，turn 解析不必再
// 反查 hall/session（复测会话两者都没有）。
func TestCreateFindingRetestWritesConversationTask(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTask("复测身份任务", "复测会话直接带任务身份", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	fid, err := d.AddFinding(task.ID, 0, "retest-identity", "复测身份", "high", "摘要", "证据", "worker", nil)
	if err != nil {
		t.Fatalf("建 finding 失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.DeleteFinding(fid) })

	r, c, created, err := d.CreateFindingRetest(t.Context(), fid, "身份")
	if err != nil || !created || r == nil || c == nil {
		t.Fatalf("建复测失败: r=%+v c=%+v created=%v err=%v", r, c, created, err)
	}
	t.Cleanup(func() { _ = d.DeleteConversation(c.ID) })

	id, ok, err := d.ResolveConversationTask(c.ID)
	if err != nil || !ok || id != task.ID {
		t.Fatalf("复测会话应直接解析到 finding 的任务 %d: id=%d ok=%v err=%v", task.ID, id, ok, err)
	}
}
