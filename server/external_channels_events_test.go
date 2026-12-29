package server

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

// TI-06 外部通道消费接入回归：审批广播 / 任务继承 / 外部通道唤醒三类消费者
// 经 Dispatcher 扇出，消费幂等台账阻止重投重复副作用，坏载荷 best-effort 跳过。

func TestExternalChannelsEventConsumers(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer bridge.Close()

	s, pg := taskHallTestServer(t)
	t.Cleanup(s.Stop)
	if s.eventDispatcher == nil {
		t.Fatal("server 启动期未装配 TI-06 Dispatcher")
	}
	// 夹具隔离：本用例断言本轮派发计数，先清空 outbox 与消费台账。
	if _, err := pg.Exec(`DELETE FROM domain_event_consumers`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM domain_events`); err != nil {
		t.Fatal(err)
	}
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

	suffix := time.Now().UnixNano()
	idApproval := "test-approval-broadcast-" + itoa64c(suffix)
	idInherit := "test-task-inheritance-" + itoa64c(suffix)
	idWakeup := "test-external-wakeup-" + itoa64c(suffix)
	approvalPayload, err := json.Marshal(askBroadcast{
		PendingID: 42, TaskID: "7", Agent: "worker", Tool: "Bash", Reason: "审批测试",
		Input: json.RawMessage(`{"command":"ls"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []*db.DomainEventRecord{
		{EventID: idApproval, Type: events.EventApprovalAskBroadcast, Payload: approvalPayload},
		{EventID: idInherit, Type: events.EventTaskInheritanceLinked, Payload: []byte(`{"task_id":7,"source_task_id":3}`)},
		{EventID: idWakeup, Type: events.EventExternalChannelWakeup, Payload: []byte(`{"task_id":7}`)},
	} {
		if _, _, err := pg.EnqueueEvent(rec); err != nil {
			t.Fatal(err)
		}
		// 外键无害且保持事件可观测；清理本轮事件行。
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM domain_events WHERE event_id=$1`, rec.EventID) })
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM domain_event_consumers WHERE event_id=ANY($1::text[])`,
			[]string{idApproval, idInherit, idWakeup})
	})

	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n != 3 {
		t.Fatalf("首轮应派发 3 条事件: n=%d err=%v", n, err)
	}
	// 三类事件各扇出飞书桥 + 企微群 = 6 次出向。
	mu.Lock()
	got := len(bodies)
	mu.Unlock()
	if got != 6 {
		t.Fatalf("三类事件应各扇出两路，期望 6 次，实际 %d", got)
	}
	for _, pair := range [][2]string{
		{idApproval, consumerApprovalBroadcast},
		{idInherit, consumerTaskInheritance},
		{idWakeup, consumerExternalWakeup},
	} {
		done, err := pg.HasConsumerProcessed(pair[0], pair[1])
		if err != nil || !done {
			t.Fatalf("消费台账应记 %s|%s: done=%v err=%v", pair[0], pair[1], done, err)
		}
	}
	// 模拟崩溃遗留重投：台账应挡住重复副作用。
	if _, err := pg.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.eventDispatcher.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got = len(bodies)
	mu.Unlock()
	if got != 6 {
		t.Fatalf("重投不应产生重复广播: got=%d", got)
	}
}

// 形态不符的合法 JSON 事件 best-effort 跳过（非 JSON 在消毒门已被 fail-closed
// 拒绝），不会让 Dispatcher 卡死或拖垮后续事件。
func TestExternalChannelsBadPayloadBestEffort(t *testing.T) {
	s, pg := taskHallTestServer(t)
	t.Cleanup(s.Stop)
	if _, err := pg.Exec(`DELETE FROM domain_event_consumers`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM domain_events`); err != nil {
		t.Fatal(err)
	}
	badID := "test-bad-payload-" + itoa64c(time.Now().UnixNano())
	goodID := "test-good-payload-" + itoa64c(time.Now().UnixNano())
	if _, _, err := pg.EnqueueEvent(&db.DomainEventRecord{
		EventID: badID, Type: events.EventApprovalAskBroadcast,
		Payload: []byte(`{"pending_id":"not-a-number"}`), // 合法 JSON，但无法解进 askBroadcast
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pg.EnqueueEvent(&db.DomainEventRecord{
		EventID: goodID, Type: events.EventApprovalAskBroadcast, Payload: []byte(`{"pending_id":1}`),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM domain_events WHERE event_id=ANY($1::text[])`, []string{badID, goodID})
		_, _ = pg.Exec(`DELETE FROM domain_event_consumers WHERE event_id=ANY($1::text[])`, []string{badID, goodID})
	})
	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n != 2 {
		t.Fatalf("坏载荷不应阻塞派发: n=%d err=%v", n, err)
	}
	var status string
	if err := pg.QueryRow(`SELECT status FROM domain_events WHERE event_id=$1`, badID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	// P1-15 / N-7：坏载荷不可重试跳过，记消费台账并标 dispatched（不入 dead）；
	// 可重试广播失败才由 Dispatcher 退避重试。
	if status != "dispatched" {
		t.Fatalf("坏载荷应按 skip 标 dispatched（不入 failed/dead），got %s", status)
	}
	if done, _ := pg.HasConsumerProcessed(badID, consumerApprovalBroadcast); !done {
		t.Fatal("坏载荷消费者应记台账跳过，避免毒丸重投")
	}
}
