package db

import (
	"context"
	"testing"
	"time"
)

// CARD-05：活跃验证队列只读 queued/leased，历史 dead/failed/done 不进后台收租窗口。
func TestActiveValidationQueueAndReportGate(t *testing.T) {
	d := openTestDB(t)
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		t.Skipf("validation queue schema unavailable: %v", err)
	}
	ctx := context.Background()
	marker := "card05-" + time.Now().Format("20060102150405.000000000")
	task, err := d.CreateTask("CARD-05 队列门", "active queue gate", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	fid, err := d.AddFinding(task.ID, 0, "TEST", marker, "low", "summary", "evidence", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	fid2, err := d.AddFinding(task.ID, 0, "TEST", marker+"-2", "low", "summary", "evidence", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.DeleteFinding(fid)
		_, _ = d.DeleteFinding(fid2)
	})
	// uq_valq_active 每个 finding 只允许一条活跃行；用两条 finding 分别覆盖 queued/leased。
	for i, st := range []string{ValidationQueued, ValidationDead, ValidationFailed, ValidationDone} {
		if _, err := d.Exec(`INSERT INTO finding_validation_queue
(finding_id, status, attempts, priority, created_at, updated_at)
VALUES ($1,$2,$3,1,now(),now())`, fid, st, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(`INSERT INTO finding_validation_queue
(finding_id, status, attempts, priority, created_at, updated_at)
VALUES ($1,$2,0,1,now(),now())`, fid2, ValidationLeased); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM finding_validation_queue WHERE finding_id IN ($1,$2)`, fid, fid2)
	})
	active, err := d.ListActiveValidationQueue(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range active {
		if it.FindingID != fid {
			continue
		}
		if it.Status != ValidationQueued && it.Status != ValidationLeased {
			t.Fatalf("活跃队列混入历史态: %+v", it)
		}
	}
	found := map[string]bool{}
	for _, it := range active {
		if it.FindingID == fid || it.FindingID == fid2 {
			found[it.Status] = true
		}
	}
	if !found[ValidationQueued] || !found[ValidationLeased] || found[ValidationDead] || found[ValidationFailed] || found[ValidationDone] {
		t.Fatalf("活跃队列集合异常（应仅 queued/leased）: %+v", found)
	}
	status, evVer, repVer, hasReport, err := d.FindingReportGate(fid)
	if err != nil || status != "na" || evVer != 0 || repVer != 0 || hasReport {
		t.Fatalf("FindingReportGate 默认态异常: status=%q ev=%d rep=%d has=%v err=%v", status, evVer, repVer, hasReport, err)
	}
	if _, _, _, _, err := d.FindingReportGate(999999999999); err == nil {
		t.Fatal("不存在 finding 应返回错误（fail-open 判据）")
	}
}
