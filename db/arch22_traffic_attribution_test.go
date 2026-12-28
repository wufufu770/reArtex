package db

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func arch22Setup(t *testing.T) (*DB, int64, int64) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTask("arch22 流量归属", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	host := fmt.Sprintf("arch22-%d.test", time.Now().UnixNano())
	if err := d.Assets().upsertTaskScope(TaskScope{TaskID: task.ID, Kind: "root_domain", Domain: host}); err != nil {
		t.Fatalf("seed scope: %v", err)
	}
	var intentID int64
	if err := d.QueryRow(`INSERT INTO exploration_nodes(exploration_id,kind,state,payload)
		VALUES ($1,'intent','running','{"summary":"arch22"}'::jsonb) RETURNING id`, task.ExplorationID).Scan(&intentID); err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	return d, task.ID, intentID
}

// TestArch22ResolveTrafficIntent pins ③：显式 intent 必须属于该任务；无显式时
// 从活动轨迹（唯一 running intent）回填；多义/无活动轨迹返回 0（fail-closed）。
func TestArch22ResolveTrafficIntent(t *testing.T) {
	d, taskID, intentID := arch22Setup(t)
	ctx := context.Background()

	got, err := d.ResolveTrafficIntent(ctx, taskID, 0)
	if err != nil || got != intentID {
		t.Fatalf("活动轨迹回填 = %d,%v; want %d,nil", got, err, intentID)
	}
	got, err = d.ResolveTrafficIntent(ctx, taskID, intentID)
	if err != nil || got != intentID {
		t.Fatalf("显式归属 = %d,%v; want %d,nil", got, err, intentID)
	}
	// 外来 intent 不得被采信。
	other, err := d.CreateTask("arch22 外来任务", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	otherID := other.ID
	t.Cleanup(func() { _ = d.DeleteTask(otherID) })
	var foreignIntent int64
	if err := d.QueryRow(`INSERT INTO exploration_nodes(exploration_id,kind,state,payload)
		VALUES ($1,'intent','running','{}'::jsonb) RETURNING id`, other.ExplorationID).Scan(&foreignIntent); err != nil {
		t.Fatal(err)
	}
	got, err = d.ResolveTrafficIntent(ctx, taskID, foreignIntent)
	if err != nil || got != 0 {
		t.Fatalf("外来 intent 被接受: %d,%v", got, err)
	}
	// 两条 running intent ⇒ 归属有歧义 ⇒ 0（不猜）。
	var expID int64
	if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, taskID).Scan(&expID); err != nil {
		t.Fatal(err)
	}
	var extra int64
	if err := d.QueryRow(`INSERT INTO exploration_nodes(exploration_id,kind,state,payload)
		VALUES ($1,'intent','running','{}'::jsonb) RETURNING id`, expID).Scan(&extra); err != nil {
		t.Fatal(err)
	}
	got, err = d.ResolveTrafficIntent(ctx, taskID, 0)
	if err != nil || got != 0 {
		t.Fatalf("歧义活动轨迹应返回 0: %d,%v", got, err)
	}
}

// TestArch22RecordTrafficEndpointDedupAndAnchor pins ② + ③：同 endpoint 重复
// 请求只产生一个资产节点，并幂等锚定到产生它的 intent 节点。
func TestArch22RecordTrafficEndpointDedupAndAnchor(t *testing.T) {
	d, taskID, intentID := arch22Setup(t)
	ctx := context.Background()
	// 用任务 scope 里的真实主机。
	var scopeHost string
	if err := d.QueryRow(`SELECT domain FROM task_scope WHERE task_id=$1 AND kind='root_domain' LIMIT 1`, taskID).Scan(&scopeHost); err != nil {
		t.Fatalf("读取 scope host: %v", err)
	}
	params := []map[string]any{{"location": "query", "name": "page"}}
	req := TrafficEndpointReq{
		TaskID: taskID, IntentID: intentID,
		URL: "http://" + scopeHost + "/api/items/{id}", Method: "GET", Params: params,
	}
	assetID, resolved, err := d.RecordTrafficEndpoint(ctx, req)
	if err != nil || assetID <= 0 || resolved != intentID {
		t.Fatalf("首次入图 = %d,%d,%v", assetID, resolved, err)
	}
	assetID2, resolved2, err := d.RecordTrafficEndpoint(ctx, req)
	if err != nil || assetID2 != assetID || resolved2 != intentID {
		t.Fatalf("重复入图应幂等: %d/%d,%d,%v", assetID, assetID2, resolved2, err)
	}
	var assets int
	if err := d.QueryRow(`SELECT count(*) FROM assets WHERE type='endpoint' AND url=$1 AND method='GET'`, normalizeURL(req.URL)).Scan(&assets); err != nil {
		t.Fatal(err)
	}
	if assets != 1 {
		t.Fatalf("同 endpoint 资产节点数 = %d，期望 1", assets)
	}
	var anchors int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_anchors WHERE node_id=$1 AND asset_id=$2`, intentID, assetID).Scan(&anchors); err != nil {
		t.Fatal(err)
	}
	if anchors != 1 {
		t.Fatalf("探索图锚点数 = %d，期望 1", anchors)
	}
}
