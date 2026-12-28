package server

// P1-15 事件消费者错误语义红→绿断言：
// 外部通道广播失败（网络/目标不可达/非 2xx/配置读失败）必须向上返回可重试
// error，让 events.Dispatcher 不记消费台账并退避重投；非法订阅/载荷必须返回
// 明确的「跳过」标记，同样不标已处理并落失败观测。成功副作用与幂等台账只在
// 广播成功时合拢；设置读失败 fail-closed、URL 脱敏与重定向闸保持零改动。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/events"
)

// p15ExternalChannelFixture 起一个可切换响应码的外部通道侧车以及带 Dispatcher
// 的 server，凭据刻意塞进 URL/header 以检验错误与日志脱敏。
func p15ExternalChannelFixture(t *testing.T) (*Server, *db.DB, *atomic.Int32, func() []string) {
	t.Helper()
	var status atomic.Int32
	status.Store(http.StatusOK)
	var mu sync.Mutex
	var bodies []string
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.WriteHeader(int(status.Load()))
		// 只把 2xx 视为成功投递；500 被拒的请求不算成功副作用。
		if code := status.Load(); code >= 200 && code < 300 {
			mu.Lock()
			bodies = append(bodies, string(raw))
			mu.Unlock()
		}
	}))
	t.Cleanup(bridge.Close)

	s, pg := taskHallTestServer(t)
	t.Cleanup(s.Stop)
	if s.eventDispatcher == nil {
		t.Fatal("server 启动期未装配 TI-06 Dispatcher")
	}
	if _, err := pg.Exec(`DELETE FROM domain_event_consumers`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM domain_events`); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		settingFeishuBridgeURL:    bridge.URL + "/internal/approval?secret=P15_BRIDGE_QUERY_SECRET",
		settingFeishuBridgeSecret: "P15_BRIDGE_HEADER_SECRET",
		settingWeComWebhookURL:    bridge.URL + "/wecom-hook?key=P15_WECOM_KEY_SECRET",
	} {
		if err := pg.SetSetting(k, v); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pg.SetSetting(k, "") })
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM domain_events WHERE event_id LIKE 'p15-%'`)
		_, _ = pg.Exec(`DELETE FROM domain_event_consumers WHERE event_id LIKE 'p15-%'`)
	})
	return s, pg, &status, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

func p15Enqueue(t *testing.T, pg *db.DB, id, typ, payload string) {
	t.Helper()
	if _, _, err := pg.EnqueueEvent(&db.DomainEventRecord{
		EventID: id, Type: typ, Payload: []byte(payload),
	}); err != nil {
		t.Fatal(err)
	}
}

func p15EventState(t *testing.T, pg *db.DB, id string) (status, lastErr string, nextAt time.Time, attempts int) {
	t.Helper()
	if err := pg.QueryRow(`SELECT status, last_error, next_attempt_at, attempts FROM domain_events WHERE event_id=$1`, id).
		Scan(&status, &lastErr, &nextAt, &attempts); err != nil {
		t.Fatal(err)
	}
	return status, lastErr, nextAt, attempts
}

func p15AssertRedacted(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{
		"P15_BRIDGE_QUERY_SECRET", "P15_BRIDGE_HEADER_SECRET", "P15_WECOM_KEY_SECRET",
	} {
		if strings.Contains(text, secret) {
			t.Fatalf("失败观测泄露外部通道凭据 %q: %s", secret, text)
		}
	}
}

// ① 审批广播目标返回 500：事件必须 failed + 退避 + 不记消费台账；目标恢复后重投成功。
func TestP15ApprovalBroadcastRetryableFailureBackoff(t *testing.T) {
	s, pg, status, deliveries := p15ExternalChannelFixture(t)
	status.Store(http.StatusInternalServerError)

	id := "p15-approval-" + itoa(time.Now().UnixNano())
	payload, err := json.Marshal(askBroadcast{
		PendingID: 77, ConvID: 3, TaskID: "9", Agent: "worker", Tool: "Bash",
		Reason: "审批广播退避", Input: json.RawMessage(`{"cmd":"id"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	p15Enqueue(t, pg, id, events.EventApprovalAskBroadcast, string(payload))
	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n < 1 {
		t.Fatalf("首轮派发失败: n=%d err=%v", n, err)
	}
	st, lastErr, nextAt, attempts := p15EventState(t, pg, id)
	if st != "failed" {
		t.Fatalf("广播被拒必须 failed（不得 dispatched 吞错），got %s last_error=%s", st, lastErr)
	}
	if lastErr == "" {
		t.Fatal("失败观测 last_error 不能为空")
	}
	p15AssertRedacted(t, lastErr)
	if !nextAt.After(time.Now()) {
		t.Fatalf("失败必须安排退避重投，next_attempt_at=%v", nextAt)
	}
	if attempts != 1 {
		t.Fatalf("一次投递 attempts 应为 1, got %d", attempts)
	}
	if done, err := pg.HasConsumerProcessed(id, consumerApprovalBroadcast); err != nil || done {
		t.Fatalf("广播失败不得记消费台账: done=%v err=%v", done, err)
	}
	if got := len(deliveries()); got != 0 {
		t.Fatalf("设置未关闭且目标 500 时不应记录成功投递: got=%d", got)
	}
	directErr := s.consumeApprovalBroadcast(context.Background(), events.DomainEvent{
		EventID: id, Type: events.EventApprovalAskBroadcast, SchemaVersion: events.EventSchemaV1, Payload: payload,
	})
	if !errors.Is(directErr, errExternalChannelRetryable) || errors.Is(directErr, errExternalChannelSkipped) {
		t.Fatalf("广播被拒须只标记可重试: %v", directErr)
	}
	p15AssertRedacted(t, directErr.Error())

	// 目标恢复：重投应补齐飞书桥 + 企微两路广播并落台账。
	status.Store(http.StatusOK)
	if _, err := pg.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second' WHERE event_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.eventDispatcher.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _, _, _ = p15EventState(t, pg, id)
	if st != "dispatched" {
		t.Fatalf("重投成功后应 dispatched, got %s", st)
	}
	if done, err := pg.HasConsumerProcessed(id, consumerApprovalBroadcast); err != nil || !done {
		t.Fatalf("广播成功后应记消费台账: done=%v err=%v", done, err)
	}
	if got := len(deliveries()); got != 2 {
		t.Fatalf("恢复后应补齐两路广播，期望 2 次，实际 %d", got)
	}
}

// ② 三类消费者均不得吞掉可重试广播失败；恢复后全部补齐。
func TestP15AllConsumersPropagateRetryableFailures(t *testing.T) {
	s, pg, status, deliveries := p15ExternalChannelFixture(t)
	status.Store(http.StatusInternalServerError)
	suffix := itoa(time.Now().UnixNano())
	cases := []struct {
		id, typ, payload, consumer string
	}{
		{"p15-approval-" + suffix, events.EventApprovalAskBroadcast, `{"pending_id":88}`, consumerApprovalBroadcast},
		{"p15-inherit-" + suffix, events.EventTaskInheritanceLinked, `{"task_id":8,"source_task_id":4}`, consumerTaskInheritance},
		{"p15-wakeup-" + suffix, events.EventExternalChannelWakeup, `{"task_id":8}`, consumerExternalWakeup},
	}
	for _, c := range cases {
		p15Enqueue(t, pg, c.id, c.typ, c.payload)
	}
	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n < len(cases) {
		t.Fatalf("首轮派发失败: n=%d err=%v", n, err)
	}
	for _, c := range cases {
		st, lastErr, _, _ := p15EventState(t, pg, c.id)
		if st != "failed" || lastErr == "" {
			t.Fatalf("%s 广播失败必须 failed 且有失败观测: status=%s last_error=%s", c.id, st, lastErr)
		}
		p15AssertRedacted(t, lastErr)
		if done, _ := pg.HasConsumerProcessed(c.id, c.consumer); done {
			t.Fatalf("%s 广播失败不得记消费台账", c.id)
		}
	}
	if got := len(deliveries()); got != 0 {
		t.Fatalf("目标全拒时不应产生成功投递: got=%d", got)
	}

	status.Store(http.StatusOK)
	if _, err := pg.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second' WHERE event_id LIKE 'p15-%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.eventDispatcher.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		st, _, _, _ := p15EventState(t, pg, c.id)
		if st != "dispatched" {
			t.Fatalf("%s 重投后应 dispatched, got %s", c.id, st)
		}
		if done, _ := pg.HasConsumerProcessed(c.id, c.consumer); !done {
			t.Fatalf("%s 成功后应记消费台账", c.id)
		}
	}
	if got := len(deliveries()); got != 6 {
		t.Fatalf("三类事件恢复后应各补两路，期望 6 次，实际 %d", got)
	}
}

// ③ 非法订阅/载荷必须返回明确的跳过标记（非 nil），不记消费台账且落失败观测；
// 不得对外部通道产生任何副作用。
func TestP15InvalidPayloadSkipMarkerNotProcessed(t *testing.T) {
	s, pg, _, deliveries := p15ExternalChannelFixture(t)
	invalid := []struct {
		id, typ, payload, consumer, wantMarker string
	}{
		{"p15-bad-shape-" + itoa(time.Now().UnixNano()), events.EventApprovalAskBroadcast,
			`{"pending_id":"not-a-number"}`, consumerApprovalBroadcast, "跳过"},
		{"p15-smuggle-" + itoa(time.Now().UnixNano()), events.EventTaskInheritanceLinked,
			`{"task_id":7,"source_task_id":3,"decision":"allowed"}`, consumerTaskInheritance, "跳过"},
		{"p15-bad-channel-" + itoa(time.Now().UnixNano()), events.EventExternalChannelWakeup,
			`{"task_id":7,"channel":"telegram"}`, consumerExternalWakeup, "跳过"},
	}
	for _, c := range invalid {
		p15Enqueue(t, pg, c.id, c.typ, c.payload)
	}
	if n, err := s.eventDispatcher.PollOnce(context.Background()); err != nil || n < len(invalid) {
		t.Fatalf("派发失败: n=%d err=%v", n, err)
	}
	for _, c := range invalid {
		st, lastErr, _, _ := p15EventState(t, pg, c.id)
		if st != "failed" {
			t.Fatalf("非法事件不得标 dispatched (吞错): %s status=%s", c.id, st)
		}
		if !strings.Contains(lastErr, c.wantMarker) {
			t.Fatalf("非法事件失败观测应含明确跳过/拒绝标记: %s last_error=%s", c.id, lastErr)
		}
		if done, _ := pg.HasConsumerProcessed(c.id, c.consumer); done {
			t.Fatalf("非法事件不得记消费台账: %s", c.id)
		}
	}
	if got := len(deliveries()); got != 0 {
		t.Fatalf("非法事件不得产生外部广播: got=%d", got)
	}

	// 直接调消费者也须返回明确错误（非 nil 吞错），且跳过标记须区别于可重试失败。
	directFn := map[string]func(context.Context, events.DomainEvent) error{
		consumerApprovalBroadcast: s.consumeApprovalBroadcast,
		consumerTaskInheritance:   s.consumeTaskInheritance,
		consumerExternalWakeup:    s.consumeExternalWakeup,
	}
	for _, c := range invalid {
		err := directFn[c.consumer](context.Background(), events.DomainEvent{
			EventID: c.id, Type: c.typ, SchemaVersion: events.EventSchemaV1, Payload: []byte(c.payload),
		})
		if err == nil {
			t.Fatalf("消费者 %s 对非法事件不得返回 nil", c.consumer)
		}
		if !strings.Contains(err.Error(), c.wantMarker) {
			t.Fatalf("消费者 %s 应返回明确跳过/拒绝标记: %v", c.consumer, err)
		}
		if !errors.Is(err, errExternalChannelSkipped) || errors.Is(err, errExternalChannelRetryable) {
			t.Fatalf("非法事件须只带跳过标记、不得标记为可重试: %v", err)
		}
	}
}

// ④ 设置读失败：fail-closed 不发任何出向请求，同时向上返回可重试 error 触发退避。
func TestP15SettingReadFailureFailClosedRetryable(t *testing.T) {
	s, pg, _, deliveries := p15ExternalChannelFixture(t)
	origReader := externalChannelSettingReader
	t.Cleanup(func() { externalChannelSettingReader = origReader })
	externalChannelSettingReader = func(_ *db.DB, key string) (string, bool, error) {
		return "", false, errors.New("settings read boom: http://bad-host/?key=P15_READ_ERR_SECRET")
	}

	id := "p15-setting-" + itoa(time.Now().UnixNano())
	p15Enqueue(t, pg, id, events.EventApprovalAskBroadcast, `{"pending_id":99}`)
	if _, err := s.eventDispatcher.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, lastErr, nextAt, _ := p15EventState(t, pg, id)
	if st != "failed" {
		t.Fatalf("设置读失败必须 failed（不得吞错 dispatched）: got %s", st)
	}
	if !strings.Contains(lastErr, "读取设置") || strings.Contains(lastErr, "跳过（不可重试）") {
		t.Fatalf("设置读失败应是可重试错误而非跳过标记: %s", lastErr)
	}
	p15AssertRedacted(t, lastErr)
	if !nextAt.After(time.Now()) {
		t.Fatalf("设置读失败应安排退避: next_attempt_at=%v", nextAt)
	}
	if done, _ := pg.HasConsumerProcessed(id, consumerApprovalBroadcast); done {
		t.Fatal("设置读失败不得记消费台账")
	}
	if got := len(deliveries()); got != 0 {
		t.Fatalf("设置读失败必须 fail-closed、零出向，实际 %d 次", got)
	}

	// 直接调用消费者亦须明确返回可重试分类。
	err := s.consumeApprovalBroadcast(context.Background(), events.DomainEvent{
		EventID: id, Type: events.EventApprovalAskBroadcast, SchemaVersion: events.EventSchemaV1,
		Payload: []byte(`{"pending_id":99}`),
	})
	if !errors.Is(err, errExternalChannelRetryable) || errors.Is(err, errExternalChannelSkipped) {
		t.Fatalf("设置读失败应标记可重试: %v", err)
	}
	p15AssertRedacted(t, err.Error())
}
