package db

import (
	"context"
	"testing"
)

// E-07 自检台账测试：批落一行组、按 finding 读最新在前。
func TestAdversarialChecksLedger(t *testing.T) {
	d, _, _ := testSetup(t)
	ctx := context.Background()
	task, err := d.CreateTask("adv fixture", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	fid := seedDedupFinding(t, d, task.ID, "rc_adv", "critical")

	rows := []AdversarialCheckRow{
		{Variant: "identity", Passed: true, Detail: "未认证重放回显命中"},
		{Variant: "param_order", Passed: false, Detail: "降序重建后回显未命中（重跑定论）"},
		{Variant: "client", Passed: true, Detail: "curl 指纹重放回显命中"},
	}
	if err := d.InsertAdversarialChecks(ctx, fid, rows); err != nil {
		t.Fatalf("落台账: %v", err)
	}
	got, err := d.ListAdversarialChecks(ctx, fid, 0)
	if err != nil {
		t.Fatalf("读台账: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应 3 行: %d", len(got))
	}
	// 最新在前：首行是批里最后落的一行（同批次 created_at 同刻，id 降序兜底）。
	if got[0].Variant != "client" {
		t.Fatalf("最新在前应为 client: %+v", got[0])
	}
	var failed int
	for _, r := range got {
		if !r.Passed {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("应恰 1 行失败: %d", failed)
	}
	// 变体枚举受 CHECK 约束：未知变体拒落（fail-closed）。
	if err := d.InsertAdversarialChecks(ctx, fid, []AdversarialCheckRow{{Variant: "made_up", Passed: true}}); err == nil {
		t.Fatal("未知变体应被 CHECK 拒绝")
	}
}
