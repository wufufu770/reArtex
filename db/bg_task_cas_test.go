package db

// BG-RECLAIM-1：bg_task 状态 CAS（只从 running 迁出）与重复登记不复活终态行。
// 不改既有测试文件。

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUpdateBgTaskStateCASRunningOnly(t *testing.T) {
	d := openTestDB(t)
	defer func() { _ = d.Close() }()
	ctx := context.Background()
	id, err := d.InsertBgTask(ctx, BgTask{
		OwnerTaskID: 71, OwnerKey: "task:71", SessionID: "sess-cas-reap", SdkTaskID: "task_cas_1",
		Command: "sleep 999", PID: 12345, State: BgTaskStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.ExecContext(ctx, `DELETE FROM bg_task WHERE id = $1`, id)
	})

	now := time.Now().UTC().Truncate(time.Second)
	if err := d.UpdateBgTaskState(ctx, id, BgTaskStateLost, nil, "被回收", now, false); err != nil {
		t.Fatalf("running→lost 应成功: %v", err)
	}
	// 第二次写（OnFinished 迟到的 failed）必须被 CAS 拒绝，且不改 notice/ended_at。
	code := 137
	if err := d.UpdateBgTaskState(ctx, id, BgTaskStateFailed, &code, "迟到覆写", now.Add(time.Hour), true); !errors.Is(err, ErrBgTaskStateChanged) {
		t.Fatalf("已终态行应返回 ErrBgTaskStateChanged，实际 %v", err)
	}
	got, err := d.GetBgTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("插入行未查到")
	}
	if got.State != BgTaskStateLost || got.Notice != "被回收" {
		t.Fatalf("终态被覆写: state=%s notice=%q", got.State, got.Notice)
	}
}

func TestInsertBgTaskConflictDoesNotResurrectTerminal(t *testing.T) {
	d := openTestDB(t)
	defer func() { _ = d.Close() }()
	ctx := context.Background()
	id, err := d.InsertBgTask(ctx, BgTask{
		OwnerTaskID: 72, OwnerKey: "task:72", SessionID: "sess-cas-reinsert", SdkTaskID: "task_cas_2",
		Command: "sleep 999", State: BgTaskStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.ExecContext(ctx, `DELETE FROM bg_task WHERE id = $1`, id)
	})
	if err := d.UpdateBgTaskState(ctx, id, BgTaskStateLost, nil, "被回收", time.Now(), false); err != nil {
		t.Fatal(err)
	}
	// 同 (session_id, sdk_task_id) 重复登记不得把 lost 复活成 running。
	if _, err := d.InsertBgTask(ctx, BgTask{
		OwnerTaskID: 72, OwnerKey: "task:72", SessionID: "sess-cas-reinsert", SdkTaskID: "task_cas_2",
		Command: "sleep 999", State: BgTaskStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := d.ListRunningBgTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id {
			t.Fatal("重复登记把已终态行复活为 running")
		}
	}
}
