package server

// REVIVE-RACE-1：内存句柄状态落后于 DB 时，准入 CAS 落空后同步权威状态，
// 下一轮 revive 不再用过期 expected status 反复失败。不改既有测试。

import (
	"errors"
	"strconv"
	"testing"
)

func TestRefreshLifecycleAndReviveAfterStaleCAS(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	task, err := m.CreateTask("stale revive", "同步权威状态后复活", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)

	// 模拟另一写方直接把 DB 改成 timeout，内存 handle 仍停在 running。
	if err := m.pg.SetStatus(taskID, "timeout"); err != nil {
		t.Fatal(err)
	}
	before := task.lifecycleSnapshot()
	if before.Status == "timeout" {
		t.Fatalf("夹具前提：内存应停在过期状态，实际 %q", before.Status)
	}

	s := newAdmissionTestServer(m, nil)
	if _, err := s.admitTask(task, "resume"); !errors.Is(err, ErrLifecycleChangedBeforeAdmission) {
		t.Fatalf("过期准入应返回 ErrLifecycleChangedBeforeAdmission，实际 %v", err)
	}
	if got := task.lifecycleSnapshot().Status; got != "timeout" {
		t.Fatalf("CAS 落空后应同步 DB 权威状态 timeout，实际 %q", got)
	}

	// 同步后再 revive：这次 expected=timeout，能正常拉回 running。
	s.reviveTask(task)
	if got := task.lifecycleSnapshot().Status; got != "running" {
		t.Fatalf("同步后 revive 应回到 running，实际 %q", got)
	}
	stored, err := m.pg.GetTask(taskID)
	if err != nil || stored == nil {
		t.Fatalf("读取 DB 任务失败: %v", err)
	}
	if stored.Status != "running" {
		t.Fatalf("DB 状态应为 running，实际 %q", stored.Status)
	}
}

func TestRefreshLifecycleSyncsQueuedAndPaused(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	task, err := m.CreateTask("refresh fields", "同步队列与暂停位", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)

	if err := m.ApplyTaskPause(task.ID); err != nil {
		t.Fatal(err)
	}
	// 直接改 DB 模拟另一进程/写者，不动内存句柄。
	if _, err := m.pg.Exec(`UPDATE tasks SET paused=false, queued=true, queue_mode='resume', queued_at=now() WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	st, err := m.RefreshLifecycle(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || !st.Queued || st.QueueMode != "resume" {
		t.Fatalf("权威字段未同步: %+v", st)
	}
	live := task.lifecycleSnapshot()
	if live.Paused || !live.Queued || live.QueueMode != "resume" || live.QueuedAt == 0 {
		t.Fatalf("内存句柄未同步: %+v", live)
	}
}
