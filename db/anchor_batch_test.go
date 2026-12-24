package db

// ANCHOR-BATCH-1：多条锚点批量写入与逐条插入语义等价（ON CONFLICT DO NOTHING 幂等）。

import (
	"fmt"
	"testing"
	"time"
)

func TestAddNodeBatchAnchorsIdempotent(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	task, err := d.CreateTask("anchor-batch", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)

	ids := make([]int64, 0, 3)
	for i := 0; i < 3; i++ {
		id, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{
			Domain: fmt.Sprintf("anchor-batch-%d-%d.example.test", time.Now().UnixNano(), i),
			TaskID: task.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	store := d.Exploration(task.ExplorationID)
	nodeID, err := store.AddNode(KindFact, map[string]any{"text": "x"}, 0, "confirmed", "worker", ids)
	if err != nil {
		t.Fatalf("批量锚点写入失败: %v", err)
	}
	var count int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_anchors WHERE node_id=$1`, nodeID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(ids) {
		t.Fatalf("锚点数 %d，期望 %d", count, len(ids))
	}
	// 重复写入相同锚点仍幂等。
	if _, err := d.Exec(`INSERT INTO exploration_anchors(node_id, asset_id)
		SELECT $1, unnest($2::bigint[]) ON CONFLICT DO NOTHING`, nodeID, ids); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM exploration_anchors WHERE node_id=$1`, nodeID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(ids) {
		t.Fatalf("重复锚点应幂等，实际 %d", count)
	}
}
