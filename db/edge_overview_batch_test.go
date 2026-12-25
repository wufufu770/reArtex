package db

// EDGE-OVERVIEW-BATCH-1：批量 ANY 查询与逐任务查询逐字段等价。

import (
	"testing"
)

func TestListEdgeTasksOverviewBatchEquivalent(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	t1, err := d.CreateTask("edge-batch-1", "g", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := d.CreateTask("edge-batch-2", "g", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(t1.ID)
	defer d.DeleteTask(t2.ID)
	if _, err := d.Exec(`UPDATE tasks SET edge_mode=true WHERE id IN ($1,$2)`, t1.ID, t2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO edge_cells(task_id, cell_id, state) VALUES
		($1,'c1','confirmed'),($1,'c2','open'),($2,'c1','folded')`, t1.ID, t2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO edge_runs(task_id, stop_reason) VALUES
		($1,''),($1,'done'),($2,''),($2,'budget')`, t1.ID, t2.ID); err != nil {
		t.Fatal(err)
	}

	overviews, err := d.ListEdgeTasksOverview()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]*EdgeTaskOverview{}
	for _, o := range overviews {
		byID[o.TaskID] = o
	}
	for _, tid := range []int64{t1.ID, t2.ID} {
		o := byID[tid]
		if o == nil {
			t.Fatalf("缺任务 %d 的概览", tid)
		}
		cells, err := d.ListEdgeCells(tid)
		if err != nil {
			t.Fatal(err)
		}
		if o.CellsTotal != len(cells) {
			t.Fatalf("任务 %d CellsTotal=%d，逐任务=%d", tid, o.CellsTotal, len(cells))
		}
		wantDone := 0
		for _, c := range cells {
			if c.State == EdgeCellConfirmed || c.State == EdgeCellDisproven || c.State == EdgeCellFolded {
				wantDone++
			}
		}
		if o.CellsDone != wantDone {
			t.Fatalf("任务 %d CellsDone=%d，期望 %d", tid, o.CellsDone, wantDone)
		}
		openRun, err := d.OpenEdgeRun(tid)
		if err != nil {
			t.Fatal(err)
		}
		if (o.OpenRun == nil) != (openRun == nil) || (openRun != nil && o.OpenRun.ID != openRun.ID) {
			t.Fatalf("任务 %d OpenRun 不一致: %+v vs %+v", tid, o.OpenRun, openRun)
		}
	}
}
