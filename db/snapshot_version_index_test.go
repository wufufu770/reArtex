package db

import (
	"context"
	"strings"
	"testing"
)

// CARD-09：SnapshotVersion 覆盖索引存在、版本公式逐位不变、规划器可用该索引。
func TestSnapshotVersionCoveringIndex(t *testing.T) {
	d := openTestDB(t)
	if err := d.EnsureGraphSnapshotSchema(); err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := d.QueryRow(`SELECT count(*) FROM pg_indexes
WHERE tablename='exploration_nodes' AND indexname='idx_exploration_nodes_snapver'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("缺少覆盖索引 idx_exploration_nodes_snapver: cnt=%d err=%v", cnt, err)
	}
	task, err := d.CreateTask("CARD-09 snapshot index", "version parity", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)
	for i := 0; i < 3; i++ {
		if _, err := ts.AddNode(KindFact, map[string]any{"summary": "fact"}, 0, "candidate", "worker", nil); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ts.SnapshotVersion()
	if err != nil {
		t.Fatal(err)
	}
	var want int64
	if err := d.QueryRow(`SELECT COALESCE(SUM(content_version),0)+COUNT(*)
FROM exploration_nodes WHERE exploration_id=$1`, task.ExplorationID).Scan(&want); err != nil || got != want {
		t.Fatalf("SnapshotVersion 口径漂移: got=%d want=%d err=%v", got, want, err)
	}
	tx, err := d.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`SET LOCAL enable_seqscan=off`); err != nil {
		t.Fatal(err)
	}
	var plan []byte
	if err := tx.QueryRowContext(context.Background(), `EXPLAIN (FORMAT JSON)
SELECT COALESCE(SUM(content_version),0)+COUNT(*) FROM exploration_nodes WHERE exploration_id=$1`,
		task.ExplorationID).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plan), "idx_exploration_nodes_snapver") {
		t.Fatalf("覆盖索引未被规划器采用: %s", plan)
	}
}
