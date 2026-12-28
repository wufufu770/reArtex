package db

// P1-16 资产发现事件覆盖面与跨任务 event_id 红→绿断言：
// 全部资产类型 Upsert 必须在同事务落 asset.discovered；event_id 加入 task_id，
// 同任务重复 Upsert 幂等、第二任务发现同一资产必须产出带新 task_id 的新事件；
// 消毒门与 audit_events 零改动。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func p16Unique(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// event_id 策略纯单测：带 task_id 区分跨任务，同任务确定性幂等，无 task_id 兼容历史形态。
func TestP16AssetDiscoveredEventIDPolicy(t *testing.T) {
	gotA := assetDiscoveredEventID("ip", "203.0.113.7", 11)
	gotB := assetDiscoveredEventID("ip", "203.0.113.7", 22)
	if gotA == gotB || gotA != "asset:discovered:ip:11:203.0.113.7" || gotB != "asset:discovered:ip:22:203.0.113.7" {
		t.Fatalf("跨任务 event_id 必须区分: A=%s B=%s", gotA, gotB)
	}
	if again := assetDiscoveredEventID("ip", "203.0.113.7", 11); again != gotA {
		t.Fatalf("同任务 event_id 必须幂等: %s vs %s", again, gotA)
	}
	if legacy := assetDiscoveredEventID("root_domain", "example.com", 0); legacy != "asset:discovered:root_domain:example.com" {
		t.Fatalf("无 task_id 应兼容历史格式: %s", legacy)
	}
}

// p16AssetEvents 按 event_id 前缀取回本轮测试产生的 asset.discovered 事件。
func p16AssetEvents(t *testing.T, d *DB, prefix string) []DomainEventRecord {
	t.Helper()
	rows, err := d.Query(`
SELECT event_id, type, COALESCE(task_id,0), COALESCE(company_id,0), payload
FROM domain_events WHERE event_id LIKE $1 ORDER BY event_id`, prefix+"%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []DomainEventRecord
	for rows.Next() {
		var r DomainEventRecord
		var payload []byte
		if err := rows.Scan(&r.EventID, &r.Type, &r.TaskID, &r.CompanyID, &payload); err != nil {
			t.Fatal(err)
		}
		r.Payload = payload
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func p16AssertEvent(t *testing.T, events []DomainEventRecord, assetType string, taskID, assetID int64, wantSubstr string) string {
	t.Helper()
	prefix := fmt.Sprintf("asset:discovered:%s:%d:", assetType, taskID)
	if taskID == 0 {
		prefix = fmt.Sprintf("asset:discovered:%s:", assetType)
	}
	for _, ev := range events {
		if !strings.HasPrefix(ev.EventID, prefix) || !strings.HasSuffix(ev.EventID, ":"+wantSubstr) {
			continue
		}
		if ev.Type != EventAssetDiscovered {
			t.Fatalf("事件类型不符: %s -> %s", ev.EventID, ev.Type)
		}
		var m map[string]any
		if err := json.Unmarshal(ev.Payload, &m); err != nil {
			t.Fatal(err)
		}
		if int64(m["task_id"].(float64)) != taskID || int64(m["asset_id"].(float64)) != assetID {
			t.Fatalf("事件载荷归属不符: %s payload=%v (want task=%d asset=%d)", ev.EventID, m, taskID, assetID)
		}
		if m["key"] != wantSubstr {
			t.Fatalf("事件 key 不符: %s payload=%v", ev.EventID, m)
		}
		return ev.EventID
	}
	t.Fatalf("未找到资产发现事件: prefix=%s key=%s (got %d 条)", prefix, wantSubstr, len(events))
	return ""
}

// ① 七类资产 Upsert 全覆盖：每类都在同事务落 asset.discovered，且带 task_id。
func TestP16AssetDiscoveredCoversAllAssetTypes(t *testing.T) {
	d := tiSetup(t)
	tag := p16Unique("p16-all")
	taskID := int64(961001)
	av := d.Assets()

	rootDomain := tag + ".example"
	rootID, err := av.UpsertRootDomain(UpsertRootDomainReq{Domain: rootDomain, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	ip := "203.0.113." + fmt.Sprint(time.Now().UnixNano()%200+1)
	ipID, err := av.UpsertIP(UpsertIPReq{IP: ip, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	subDomain := "www." + rootDomain
	subID, err := av.UpsertSubdomain(UpsertSubdomainReq{
		Domain: subDomain, RecordType: "A", RecordValue: []string{ip}, TaskID: taskID,
	})
	if err != nil {
		t.Fatal(err)
	}
	appName := tag + "-app"
	appID, err := av.UpsertApp(UpsertAppReq{Name: appName, BundleID: "com.example." + tag, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	httpURL := "http://" + subDomain + ":8080/home"
	httpID, err := av.UpsertHTTPService(UpsertHTTPServiceReq{URL: httpURL, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	otherKey := fmt.Sprintf("%s|%s|22|ssh", subDomain, ip)
	otherID, err := av.UpsertOtherService(UpsertOtherServiceReq{
		Domain: subDomain, IP: ip, Port: 22, ServiceName: "SSH", TaskID: taskID,
	})
	if err != nil {
		t.Fatal(err)
	}
	endpointKey := httpURL + "|GET"
	endpointID, err := av.UpsertEndpoint(UpsertEndpointReq{URL: httpURL, Method: "GET", TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE id=ANY($1::bigint[])`,
			[]int64{rootID, ipID, subID, appID, httpID, otherID, endpointID})
		_, _ = d.Exec(`DELETE FROM domain_events WHERE event_id LIKE 'asset:discovered:%'`)
		_, _ = d.Exec(`DELETE FROM domain_event_consumers WHERE event_id LIKE 'asset:discovered:%'`)
	})

	events := p16AssetEvents(t, d, "asset:discovered:")
	p16AssertEvent(t, events, "root_domain", taskID, rootID, rootDomain)
	p16AssertEvent(t, events, "ip", taskID, ipID, ip)
	p16AssertEvent(t, events, "subdomain", taskID, subID, subDomain+":A")
	p16AssertEvent(t, events, "app", taskID, appID, "com.example."+tag)
	p16AssertEvent(t, events, "http_service", taskID, httpID, httpURL)
	p16AssertEvent(t, events, "other_service", taskID, otherID, otherKey)
	p16AssertEvent(t, events, "endpoint", taskID, endpointID, endpointKey)
}

// ② 跨任务覆盖：同一资产由第二个任务发现时必须产出带新 task_id 的事件；
// 同任务重复 Upsert 幂等，不产第二条。
func TestP16CrossTaskAssetDiscoveryProducesNewEvent(t *testing.T) {
	d := tiSetup(t)
	tag := p16Unique("p16-cross")
	taskA, taskB := int64(962001), int64(962002)
	av := d.Assets()

	domain := tag + ".example"
	idA, err := av.UpsertRootDomain(UpsertRootDomainReq{Domain: domain, TaskID: taskA})
	if err != nil {
		t.Fatal(err)
	}
	idB, err := av.UpsertRootDomain(UpsertRootDomainReq{Domain: domain, TaskID: taskB})
	if err != nil || idB != idA {
		t.Fatalf("跨任务 Upsert 应合并同一资产行: idA=%d idB=%d err=%v", idA, idB, err)
	}
	// 同任务重投：event_id 幂等去重，仍只有 taskA/taskB 两条。
	if _, err := av.UpsertRootDomain(UpsertRootDomainReq{Domain: domain, TaskID: taskB}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, idA)
		_, _ = d.Exec(`DELETE FROM domain_events WHERE event_id LIKE 'asset:discovered:root_domain:%:' || $1`, domain)
		_, _ = d.Exec(`DELETE FROM domain_event_consumers WHERE event_id LIKE 'asset:discovered:root_domain:%:' || $1`, domain)
	})

	events := p16AssetEvents(t, d, "asset:discovered:root_domain:")
	var gotA, gotB int
	for _, ev := range events {
		if !strings.HasSuffix(ev.EventID, ":"+domain) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(ev.Payload, &m); err != nil {
			t.Fatal(err)
		}
		switch int64(m["task_id"].(float64)) {
		case taskA:
			gotA++
		case taskB:
			gotB++
		}
	}
	if gotA != 1 || gotB != 1 {
		t.Fatalf("跨任务发现应各产 1 条事件（taskA=%d taskB=%d），实际 gotA=%d gotB=%d", taskA, taskB, gotA, gotB)
	}
	p16AssertEvent(t, events, "root_domain", taskA, idA, domain)
	p16AssertEvent(t, events, "root_domain", taskB, idA, domain)
}

// ③ 消毒门与审计链零改动：敏感键经 EnqueueEventTx 单点消毒，asset.discovered
// 绝不写 audit_events。
func TestP16AssetEventSanitizationAndNoAuditWrites(t *testing.T) {
	d := tiSetup(t)
	var before int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	tag := p16Unique("p16-sanitize")
	taskID := int64(963001)
	url := "http://" + tag + ".example/login"
	id, err := d.Assets().UpsertHTTPService(UpsertHTTPServiceReq{
		URL: url, PageTitle: "Authorization: Bearer P16_RAW_SECRET", TaskID: taskID,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, id)
		_, _ = d.Exec(`DELETE FROM domain_events WHERE event_id LIKE 'asset:discovered:%'`)
		_, _ = d.Exec(`DELETE FROM domain_event_consumers WHERE event_id LIKE 'asset:discovered:%'`)
	})

	events := p16AssetEvents(t, d, "asset:discovered:http_service:")
	found := false
	for _, ev := range events {
		if strings.Contains(string(ev.Payload), "P16_RAW_SECRET") {
			t.Fatalf("消毒门未拦截敏感凭据: %s", ev.EventID)
		}
		if strings.HasSuffix(ev.EventID, ":"+url) {
			found = true
		}
	}
	if !found {
		t.Fatal("消毒后事件应仍正常落库")
	}
	var after int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("asset.discovered 不得写 audit_events: before=%d after=%d", before, after)
	}
}
