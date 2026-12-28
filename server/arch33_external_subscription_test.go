package server

// ARCH-3.3 外部通道事件订阅校验红→绿断言：
// 只投递「已登记订阅表」中的 (consumer, event_type, channel)；非法/未授权订阅
// 拒绝并记日志；审批裁决面零新增权限面。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/events"
)

func arch33ExternalSubscriptionFixture(t *testing.T) (*Server, *db.DB, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(bridge.Close)
	s, pg := taskHallTestServer(t)
	t.Cleanup(s.Stop)
	for k, v := range map[string]string{
		settingFeishuBridgeURL:    bridge.URL + "/internal/approval",
		settingFeishuBridgeSecret: "test-secret",
		settingWeComWebhookURL:    bridge.URL + "/wecom-hook",
	} {
		if err := pg.SetSetting(k, v); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pg.SetSetting(k, "") })
	}
	if _, err := pg.Exec(`DELETE FROM domain_event_consumers`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM domain_events`); err != nil {
		t.Fatal(err)
	}
	return s, pg, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

func arch33Enqueue(t *testing.T, pg *db.DB, ev *db.DomainEventRecord) {
	t.Helper()
	if _, _, err := pg.EnqueueEvent(ev); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM domain_events WHERE event_id=$1`, ev.EventID)
		_, _ = pg.Exec(`DELETE FROM domain_event_consumers WHERE event_id=$1`, ev.EventID)
	})
}

func TestArch33ExternalChannelSubscriptionValidation(t *testing.T) {
	s, pg, deliveries := arch33ExternalSubscriptionFixture(t)
	suffix := itoa(time.Now().UnixNano())

	// ① 未登记事件类型（finding.created 属内部事实面，不开放外部通道订阅）。
	arch33Enqueue(t, pg, &db.DomainEventRecord{
		EventID: "arch33-unregistered-type-" + suffix,
		Type:    events.EventFindingCreated,
		Payload: []byte(`{"task_id":1}`),
	})
	// ② 非法 schema_version（事件契约 v1 强制）。
	arch33Enqueue(t, pg, &db.DomainEventRecord{
		EventID:       "arch33-bad-schema-" + suffix,
		Type:          events.EventExternalChannelWakeup,
		SchemaVersion: 99,
		Payload:       []byte(`{"task_id":1}`),
	})
	// ③ 未授权目标通道（telegram 不在飞书/企微已登记订阅内）。
	arch33Enqueue(t, pg, &db.DomainEventRecord{
		EventID: "arch33-unauthorized-channel-" + suffix,
		Type:    events.EventExternalChannelWakeup,
		Payload: []byte(`{"task_id":1,"channel":"telegram"}`),
	})
	// ④ 合法事件仍正常扇出（不误伤既有消费链路）。
	arch33Enqueue(t, pg, &db.DomainEventRecord{
		EventID: "arch33-legal-event-" + suffix,
		Type:    events.EventExternalChannelWakeup,
		Payload: []byte(`{"task_id":1}`),
	})

	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n != 4 {
		t.Fatalf("应派发 4 条事件: n=%d err=%v", n, err)
	}
	got := deliveries()
	if len(got) != 2 {
		t.Fatalf("仅合法事件应投递飞书桥+企微两路，非法/未授权订阅必须拒绝（got=%d: %v）", len(got), got)
	}
	// 审批裁决面零新增权限面：即便事件载荷夹带 decision，也不得进入裁决链。
	for _, body := range got {
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		if _, ok := m["decision"]; ok {
			t.Fatalf("外部通道通知不得携带审批裁决字段: %s", body)
		}
	}
}

func TestArch33ExternalSubscriptionRegistryPure(t *testing.T) {
	if err := validateExternalChannelRegistry(); err != nil {
		t.Fatalf("登记订阅表自身应合法: %v", err)
	}
	ev := events.DomainEvent{
		EventID: "arch33-pure", Type: events.EventApprovalAskBroadcast,
		SchemaVersion: events.EventSchemaV1, Payload: []byte(`{"pending_id":1}`),
	}
	// 合法订阅放行。
	if ok, reason := validateExternalEventDelivery(consumerApprovalBroadcast, ev); !ok {
		t.Fatalf("合法订阅被误拒: %s", reason)
	}
	// 未登记消费者 / 事件类型 / 非法 schema / 未授权目标通道 / 审批裁决夹带 一律拒绝。
	for name, mutate := range map[string]func(*events.DomainEvent){
		"unknown consumer": func(e *events.DomainEvent) { e.Type = events.EventFindingCreated },
		"bad schema":       func(e *events.DomainEvent) { e.SchemaVersion = 2 },
		"bad channel":      func(e *events.DomainEvent) { e.Payload = []byte(`{"pending_id":1,"channel":"telegram"}`) },
		"decision smuggle": func(e *events.DomainEvent) { e.Payload = []byte(`{"pending_id":1,"decision":"allowed"}`) },
	} {
		bad := ev
		mutate(&bad)
		if ok, reason := validateExternalEventDelivery(consumerApprovalBroadcast, bad); ok {
			t.Fatalf("%s 必须拒绝: %+v", name, bad)
		} else if reason == "" {
			t.Fatalf("%s 必须给出明确拒绝原因", name)
		}
	}
}

func TestArch33WireExternalChannelsIdempotent(t *testing.T) {
	s, pg, deliveries := arch33ExternalSubscriptionFixture(t)
	suffix := itoa(time.Now().UnixNano())
	arch33Enqueue(t, pg, &db.DomainEventRecord{
		EventID: "arch33-idempotent-wire-" + suffix,
		Type:    events.EventTaskInheritanceLinked,
		Payload: []byte(`{"task_id":7,"source_task_id":3}`),
	})
	// 重复装配不得叠加第二组消费者造成重复投递。
	s.wireExternalChannels()
	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("派发 1 条事件: n=%d err=%v", n, err)
	}
	if got := len(deliveries()); got != 2 {
		t.Fatalf("重复装配不得造成重复投递（期望飞书+企微 2 路，实际 %d）", got)
	}
}
