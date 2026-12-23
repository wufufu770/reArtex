package db

// LOOP-VALID-1（0.18.91）：任务暂停时验证队列不领取（不消耗 attempts），
// 恢复后自动继续；无任务（task_id NULL）的 finding 不受影响。
// 复用既有夹具 valqSetup/seedValqFinding/valqRow（同包），不改任何既有测试。

import (
	"context"
	"testing"
	"time"
)

func TestValidationQueuePauseSkipsLease(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()

	if err := d.SetPaused(taskID, true); err != nil {
		t.Fatalf("暂停任务: %v", err)
	}
	f := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, f, FindingValidationPriority("high")); err != nil {
		t.Fatalf("入队: %v", err)
	}

	// 暂停期：不发租约、attempts 保持 0、行仍在 queued。
	items, err := d.LeaseDueValidations(ctx, "owner-paused", 10, time.Minute)
	if err != nil {
		t.Fatalf("取租约: %v", err)
	}
	for _, it := range items {
		if it.FindingID == f {
			t.Fatalf("暂停任务不得领取: %+v", it)
		}
	}
	row := valqRow(t, d, f)
	if row == nil || row.Status != ValidationQueued || row.Attempts != 0 || row.LeaseOwner != "" {
		t.Fatalf("暂停期应保持 queued/attempts=0: %+v", row)
	}

	// 恢复：下一轮自动领取，attempts=1。
	if err := d.SetPaused(taskID, false); err != nil {
		t.Fatalf("恢复任务: %v", err)
	}
	items, err = d.LeaseDueValidations(ctx, "owner-resumed", 10, time.Minute)
	if err != nil {
		t.Fatalf("恢复后取租约: %v", err)
	}
	var got *QueuedValidation
	for _, it := range items {
		if it.FindingID == f {
			got = it
		}
	}
	if got == nil || got.Attempts != 1 {
		t.Fatalf("恢复后应领取且 attempts=1: %+v", items)
	}
}

// 回归：task_id 为 NULL 的 finding 不受暂停谓词影响。
func TestValidationQueueLeasesTasklessFindingWhileSomeTaskPaused(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	if err := d.SetPaused(taskID, true); err != nil {
		t.Fatal(err)
	}
	f, err := d.AddFinding(0, 0, "SQL注入", "无任务夹具", "low", "s", "夹具证据：请求与响应全文已捕获于流量证据", "worker-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.DeleteFinding(f) })
	if err := d.EnqueueFindingValidation(ctx, f, 0); err != nil {
		t.Fatal(err)
	}
	items, err := d.LeaseDueValidations(ctx, "owner-taskless", 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].FindingID != f {
		t.Fatalf("无任务 finding 应照常领取: %+v", items)
	}
}
