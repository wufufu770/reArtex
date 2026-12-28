package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// 同事务生产接入回归：状态写入与 domain_events 入队同事务，event_id 确定性
// 唯一（重试幂等）；消毒门由 EnqueueEventTx 单点强制，绝不写 audit_events。

func assertDomainEvent(t *testing.T, d *DB, eventID, wantType string) map[string]any {
	t.Helper()
	var typ string
	var payload []byte
	err := d.QueryRow(`SELECT type, payload FROM domain_events WHERE event_id=$1`, eventID).Scan(&typ, &payload)
	if err != nil {
		t.Fatalf("事件 %s 未落库: %v", eventID, err)
	}
	if typ != wantType {
		t.Fatalf("事件类型不符: want %s got %s", wantType, typ)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// 意图 CAS 状态跃迁与事件同事务；stale expected 不产生事件。
func TestIntentCASWritesDomainEventTx(t *testing.T) {
	d := tiSetup(t)
	expID, err := d.CreateExploration("TI-06 意图事件", "验证同事务")
	if err != nil {
		t.Fatal(err)
	}
	store := &ExplorationStore{db: d, expID: expID}
	nodeID, err := store.AddIntent(map[string]any{"summary": "测试意图"}, 0, nil, "system")
	if err != nil {
		t.Fatal(err)
	}
	// 由 open→running 跃迁，content_version 从 1 变 2。
	ok, err := store.CompareAndSetIntentState(nodeID, "open", "running")
	if err != nil || !ok {
		t.Fatalf("CAS 失败: ok=%v err=%v", ok, err)
	}
	ver, err := store.IntentContentVersion(nodeID)
	if err != nil {
		t.Fatal(err)
	}
	evID := fmt.Sprintf("intent:state:%d:v%d", nodeID, ver)
	payload := assertDomainEvent(t, d, evID, EventIntentStateChanged)
	if payload["from"] != "open" || payload["to"] != "running" || payload["node_id"].(float64) != float64(nodeID) {
		t.Fatalf("意图事件载荷不符: %v", payload)
	}
	// stale CAS 不应写入任何事件。
	ok, err = store.CompareAndSetIntentState(nodeID, "open", "done")
	if err != nil || ok {
		t.Fatalf("stale CAS 应失败: ok=%v err=%v", ok, err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM domain_events WHERE event_id LIKE $1`,
		fmt.Sprintf("intent:state:%d:v%%", nodeID)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stale CAS 不应新增事件: n=%d err=%v", n, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, evID) })
}

// 资产去重 Upsert 与 asset.discovered 同事务，同业务键重复写入幂等不产第二条事件。
func TestAssetUpsertWritesDomainEventTx(t *testing.T) {
	d := tiSetup(t)
	av := d.Assets()
	domain := fmt.Sprintf("ti06-asset-%d.example", time.Now().UnixNano())
	id, err := av.UpsertRootDomain(UpsertRootDomainReq{Domain: domain})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Exec(`DELETE FROM assets WHERE id=$1`, id)
	evID := "asset:discovered:root_domain:" + domain
	payload := assertDomainEvent(t, d, evID, EventAssetDiscovered)
	if payload["asset_id"].(float64) != float64(id) || payload["key"] != domain {
		t.Fatalf("资产事件载荷不符: %v", payload)
	}
	if _, err := av.UpsertRootDomain(UpsertRootDomainReq{Domain: domain}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM domain_events WHERE event_id=$1`, evID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("重复 Upsert 不应产第二条事件: n=%d err=%v", n, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, evID) })
}

// 群组预算预扣与 quota.reserved 同事务；重复 request_id 被拒不产第二条事件。
func TestQuotaReserveWritesDomainEventTx(t *testing.T) {
	d := tiSetup(t)
	gid := quotaTestGroup(t, d)
	if err := d.SetGroupQuotaBudget(gid, 1000); err != nil {
		t.Fatal(err)
	}
	reqID := tiEventID("ti06_quota_req")
	evID := fmt.Sprintf("quota:reserve:%d:%s", gid, reqID)
	if _, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: reqID, Tokens: 100}); err != nil {
		t.Fatal(err)
	}
	payload := assertDomainEvent(t, d, evID, EventQuotaReserved)
	if payload["request_id"] != reqID || payload["tokens"].(float64) != 100 {
		t.Fatalf("预扣事件载荷不符: %v", payload)
	}
	if _, err := d.ReserveGroupQuota(gid, QuotaReservation{RequestID: reqID, Tokens: 100}); err != ErrQuotaDuplicateRequest {
		t.Fatalf("重复 request_id 应返回 ErrQuotaDuplicateRequest, got %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM domain_events WHERE event_id=$1`, evID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("重复请求不应产第二条事件: n=%d err=%v", n, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, evID) })
}

// 建任务与继承关系同事务落两类事件，event_id 含新任务 id / 源任务 id。
func TestCreateTaskWritesDomainEventTx(t *testing.T) {
	d := tiSetup(t)
	parent, err := d.CreateTask("TI-06 源任务", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(parent.ID)
	child, err := d.CreateTaskWithOptions("TI-06 继承任务", "目标", TaskCreateOptions{
		Name: "继承", SourceTaskIDs: []int64{parent.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(child.ID)
	createdID := fmt.Sprintf("task:created:%d", child.ID)
	inheritID := fmt.Sprintf("task:inheritance:%d:%d", child.ID, parent.ID)
	created := assertDomainEvent(t, d, createdID, EventTaskCreated)
	if created["task_id"].(float64) != float64(child.ID) {
		t.Fatalf("建任务事件载荷不符: %v", created)
	}
	inherited := assertDomainEvent(t, d, inheritID, EventTaskInheritanceLinked)
	if inherited["source_task_id"].(float64) != float64(parent.ID) {
		t.Fatalf("继承事件载荷不符: %v", inherited)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=ANY($1::text[])`, []string{createdID, inheritID})
	})
}
