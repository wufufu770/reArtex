package evidence

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// CARD-04：批量 StageFindingsExport（3 条 SQL）与逐条 FindingTrafficTx +
// COALESCE 相关子查询口径逐字段等价，审计/CAS 语义零改动。
func TestStageFindingsExportBatchParity(t *testing.T) {
	s, in, _ := evidenceFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		seedExchange(t, s, fmt.Sprintf("batch-%d", i), []byte(fmt.Sprintf("body-%d", i)), false)
	}
	r1, err := s.Record(ctx, in, []db.TrafficRef{
		{TrafficID: "batch-0", Role: "baseline", Note: "n0"},
		{TrafficID: "batch-1", Role: "proof", Note: "n1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := s.Record(ctx, in, []db.TrafficRef{{TrafficID: "batch-2", Role: "verification"}})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := s.Record(ctx, in, nil)
	if err != nil || len(r3.Traffic.Bindings) != 0 {
		t.Fatalf("无绑定 finding 夹具异常: %+v err=%v", r3, err)
	}
	for _, r := range []*db.RecordedFinding{r1, r2} {
		if _, err := s.DB.SetFindingReportByNodeID(r.NodeID, "report-"+fmt.Sprint(r.FindingID)); err != nil {
			t.Fatal(err)
		}
	}
	ids := []int64{r1.FindingID, r2.FindingID, r3.FindingID}
	findings := make([]*db.DBFinding, 0, len(ids))
	for _, id := range ids {
		f, err := s.DB.GetFinding(id)
		if err != nil || f == nil {
			t.Fatalf("GetFinding(%d): %v", id, err)
		}
		findings = append(findings, f)
	}
	// 批查原语与逐条原语逐字段等价。
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := db.FindingTrafficBatchTx(tx, ids)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	for _, id := range ids {
		single, err := db.FindingTrafficTx(tx, id)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if !reflect.DeepEqual(batch[id], single) {
			tx.Rollback()
			t.Fatalf("批量/逐条 FindingTraffic 不一致（id=%d）: batch=%+v single=%+v", id, batch[id], single)
		}
	}
	if _, err := db.FindingTrafficBatchTx(tx, []int64{999999999999}); err == nil {
		tx.Rollback()
		t.Fatal("缺失 finding 必须报 ErrFindingNotFound")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// 批量 StageFindingsExport 与逐条 SQL 对账。
	if err := s.StageFindingsExport(ctx, findings, t.TempDir(), false); err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		var wantCount int64
		if err := s.DB.QueryRow(`SELECT count(*) FROM finding_traffic_bindings WHERE finding_id=$1`, f.ID).Scan(&wantCount); err != nil {
			t.Fatal(err)
		}
		if int64(f.TrafficCount) != wantCount || len(f.TrafficBindings) != int(wantCount) {
			t.Fatalf("finding #%d traffic_count 漂移: field=%d bindings=%d want=%d", f.ID, f.TrafficCount, len(f.TrafficBindings), wantCount)
		}
	}
}
