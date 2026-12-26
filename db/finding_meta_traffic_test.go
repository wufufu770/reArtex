package db

import (
	"testing"
)

// CARD-04 回归：FindingMetaByNodeID 也消费 tc.traffic_count，必须有对应 JOIN，
// 否则任务内发现列表报 42P01。真断言元数据与绑定数一致。
func TestFindingMetaByNodeIDTrafficCount(t *testing.T) {
	d := openTestDB(t)
	task, err := d.CreateTask("CARD-04 meta join", "traffic count", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	nodeID, err := d.Exploration(task.ExplorationID).AddNode(KindFinding, map[string]any{"title": "x"}, 0, "pending", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	fid, err := d.AddFinding(task.ID, nodeID, "TEST", "meta", "low", "s", "e", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.DeleteFinding(fid) })
	meta, err := d.FindingMetaByNodeID(task.ID)
	if err != nil {
		t.Fatalf("FindingMetaByNodeID 报 SQL 错: %v", err)
	}
	m, ok := meta[nodeID]
	if !ok || m.ID != fid || m.TrafficCount != 0 {
		t.Fatalf("FindingMetaByNodeID 元数据异常: meta=%+v want id=%d", m, fid)
	}
}
