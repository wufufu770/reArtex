package db

import (
	"context"
	"testing"
	"time"
)

// E-05 队列机制测试：入队门控（unverified/死亡状态不入队、verified 触发补入队）、
// 重复入队 no-op、租约（发/收过期/多实例）、退避重试、死信。
func valqSetup(t *testing.T) (*DB, int64) {
	t.Helper()
	d, _, _ := testSetup(t)
	// 队列表是共享测试库里的全局表：先补 DDL 再清场，租约计数类断言才可能 hermetic。
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		t.Fatalf("补队列 DDL: %v", err)
	}
	if _, err := d.Exec(`DELETE FROM finding_validation_queue`); err != nil {
		t.Fatalf("清场队列: %v", err)
	}
	task, err := d.CreateTask("valq fixture", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	return d, task.ID
}

func seedValqFinding(t *testing.T, d *DB, taskID int64, severity string) int64 {
	t.Helper()
	id, err := d.AddFinding(taskID, 0, "SQL注入", "队列夹具", severity,
		"验证队列夹具", "夹具证据：请求与响应全文已捕获于流量证据", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 finding: %v", err)
	}
	return id
}

func valqRow(t *testing.T, d *DB, findingID int64) *QueuedValidation {
	t.Helper()
	v, err := d.LatestValidationForFinding(context.Background(), findingID)
	if err != nil {
		t.Fatalf("读队列行: %v", err)
	}
	return v
}

func TestValidationQueueEnqueueGating(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()

	// na 证据的 pending finding：过门即入队（卡面：两处入队点之一，report 成功后）。
	f1 := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidationIfVerifiable(ctx, f1); err != nil {
		t.Fatalf("入队: %v", err)
	}
	row := valqRow(t, d, f1)
	if row == nil || row.Status != ValidationQueued {
		t.Fatalf("应有一条 queued: %+v", row)
	}
	if row.Priority != FindingValidationPriority("high") {
		t.Fatalf("priority 应随严重度: %+v", row)
	}
	// 重复入队 no-op（在途唯一索引）。
	if err := d.EnqueueFindingValidationIfVerifiable(ctx, f1); err != nil {
		t.Fatalf("重复入队应 no-op: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM finding_validation_queue WHERE finding_id=$1`, f1).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("重复入队后仍应 1 行: %d", n)
	}

	// unverified 不入队（先补证据）。
	f2 := seedValqFinding(t, d, taskID, "high")
	if _, err := d.SetFindingEvidenceStatus(f2, "unverified"); err != nil {
		t.Fatalf("置 unverified: %v", err)
	}
	if err := d.EnqueueFindingValidationIfVerifiable(ctx, f2); err != nil {
		t.Fatalf("门控跳过不该报错: %v", err)
	}
	if v := valqRow(t, d, f2); v != nil {
		t.Fatalf("unverified 不应入队: %+v", v)
	}
	// 补证据转 verified → 状态变更触发自动补入队（卡面入队点 2）。
	if _, err := d.SetFindingEvidenceStatus(f2, FindingEvidenceStatusVerified); err != nil {
		t.Fatalf("转 verified: %v", err)
	}
	if v := valqRow(t, d, f2); v == nil || v.Status != ValidationQueued {
		t.Fatalf("verified 应自动入队: %+v", v)
	}

	// 死亡处置状态不入队。
	f3 := seedValqFinding(t, d, taskID, "low")
	if _, err := d.Exec(`UPDATE findings SET status='false_positive' WHERE id=$1`, f3); err != nil {
		t.Fatal(err)
	}
	if err := d.EnqueueFindingValidationIfVerifiable(ctx, f3); err != nil {
		t.Fatalf("门控跳过不该报错: %v", err)
	}
	if v := valqRow(t, d, f3); v != nil {
		t.Fatalf("死亡状态不应入队: %+v", v)
	}
}

func TestValidationQueueLeaseAndBackoff(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	f := seedValqFinding(t, d, taskID, "critical")
	if err := d.EnqueueFindingValidation(ctx, f, FindingValidationPriority("critical")); err != nil {
		t.Fatalf("入队: %v", err)
	}

	// 发租约：到期行被 owner-a 取走，attempts+1。
	items, err := d.LeaseDueValidations(ctx, "owner-a", 10, 5*time.Minute)
	if err != nil {
		t.Fatalf("取租约: %v", err)
	}
	if len(items) != 1 || items[0].FindingID != f || items[0].Attempts != 1 {
		t.Fatalf("应有 1 条租约: %+v", items)
	}
	// 别的实例取不到已租走的行。
	items, err = d.LeaseDueValidations(ctx, "owner-b", 10, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.FindingID == f {
			t.Fatal("已租走的行不应再发给其他实例")
		}
	}
	// 崩溃模拟：租约过期 → 被先到实例收回重租。
	if _, err := d.Exec(`UPDATE finding_validation_queue SET lease_until=now()-interval '1s' WHERE finding_id=$1`, f); err != nil {
		t.Fatal(err)
	}
	items, err = d.LeaseDueValidations(ctx, "owner-b", 10, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].LeaseOwner != "owner-b" || items[0].Attempts != 2 {
		t.Fatalf("过期租约应被收回重租（attempts=2）: %+v", items)
	}
	// 失败收尾：还有重试预算 → queued + 退避（next_run_at 在未来）。
	if err := d.FinishValidation(ctx, items[0].ID, false, "oracle 超时"); err != nil {
		t.Fatalf("失败收尾: %v", err)
	}
	row := valqRow(t, d, f)
	if row.Status != ValidationQueued || row.LastError != "oracle 超时" {
		t.Fatalf("失败后应回 queued 且留 last_error: %+v", row)
	}
	if !row.NextRunAt.After(time.Now()) {
		t.Fatalf("退避后 next_run_at 应在未来: %v", row.NextRunAt)
	}
	// 未到期的行取不到租约。
	items, err = d.LeaseDueValidations(ctx, "owner-a", 10, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("退避期内的行不应发租约: %+v", items)
	}

	// 预算耗尽 → 死信（默认 max=3：再失败一次 attempts=3 → dead）。
	if _, err := d.Exec(`UPDATE finding_validation_queue SET next_run_at=now()-interval '1s' WHERE finding_id=$1`, f); err != nil {
		t.Fatal(err)
	}
	items, err = d.LeaseDueValidations(ctx, "owner-a", 10, 5*time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("重租: %v %+v", err, items)
	}
	if err := d.FinishValidation(ctx, items[0].ID, false, "连续第 3 次失败"); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f)
	if row.Status != ValidationDead || row.LastError == "" {
		t.Fatalf("预算耗尽应 dead 且留 last_error: %+v", row)
	}

	// 成功收尾 → done。
	f2 := seedValqFinding(t, d, taskID, "low")
	if err := d.EnqueueFindingValidation(ctx, f2, 0); err != nil {
		t.Fatal(err)
	}
	items, err = d.LeaseDueValidations(ctx, "owner-a", 10, 5*time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("重租 f2: %v %+v", err, items)
	}
	if err := d.FinishValidation(ctx, items[0].ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if row := valqRow(t, d, f2); row.Status != ValidationDone {
		t.Fatalf("成功收尾应 done: %+v", row)
	}
}

func TestValidationQueueEnqueueFailureAudited(t *testing.T) {
	d, _ := valqSetup(t)
	ctx := context.Background()
	// FK 违反（finding 不存在）→ 入队失败 → 审计留痕（卡面：失败不阻塞但记审计）。
	if err := d.EnqueueFindingValidation(ctx, 999999999, 0); err == nil {
		t.Fatal("不存在的 finding 应入队失败")
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events WHERE action='validation_enqueue_failed'
	 AND payload::jsonb->>'finding_id'='999999999'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("入队失败应留审计痕: %d", n)
	}
}
