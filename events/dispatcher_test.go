package events

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// fakeOutbox 是派发器逻辑测试的内存 outbox（SQL 语义由 db/events_test.go 兜）。
// 与 db/events.go 同口径：认领同事务推进 attempts 与 60s 租约，返回认领前快照；
// MarkEventFailed 的 failed/dead 两分支不再累加 attempts。
type fakeOutbox struct {
	events    []*db.DomainEventRecord
	processed map[string]bool // event_id|consumer
	marks     []string        // 状态迁移轨迹（event_id:dispatched/failed/dead）

	claimErr error
}

func (f *fakeOutbox) EnqueueEvent(ev *db.DomainEventRecord) (bool, error) {
	for _, e := range f.events {
		if e.EventID == ev.EventID {
			return true, nil
		}
	}
	c := *ev
	if c.Status == "" {
		c.Status = "pending"
	}
	if c.SchemaVersion == 0 {
		c.SchemaVersion = EventSchemaV1
	}
	f.events = append(f.events, &c)
	return false, nil
}

func (f *fakeOutbox) ClaimDueEvents(_ context.Context, limit int) ([]*db.DomainEventRecord, error) {
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	out := []*db.DomainEventRecord{}
	for _, e := range f.events {
		if len(out) >= limit {
			break
		}
		if (e.Status == "pending" || e.Status == "failed") && !e.NextAttemptAt.After(time.Now()) {
			e.Attempts++
			e.NextAttemptAt = time.Now().Add(60 * time.Second)
			snapshot := *e // 与库层 UPDATE RETURNING 同口径：返回认领后代次+租约
			out = append(out, &snapshot)
		}
	}
	return out, nil
}

func (f *fakeOutbox) RenewEventClaim(eventID string, attempts int) error { return nil }

func (f *fakeOutbox) MarkEventDispatched(eventID string, attempts ...int) error {
	f.marks = append(f.marks, eventID+":dispatched")
	for _, e := range f.events {
		if e.EventID == eventID {
			if len(attempts) > 0 && attempts[0] > 0 && e.Attempts != attempts[0] {
				return db.ErrEventClaimStale
			}
			e.Status = "dispatched"
		}
	}
	return nil
}

func (f *fakeOutbox) MarkEventFailed(eventID, lastErr string, next time.Time, dead bool, attempts ...int) error {
	for _, e := range f.events {
		if e.EventID == eventID && len(attempts) > 0 && attempts[0] > 0 && e.Attempts != attempts[0] {
			return db.ErrEventClaimStale
		}
	}
	s := eventID + ":failed"
	for _, e := range f.events {
		if e.EventID == eventID {
			e.LastError = lastErr
			if dead {
				e.Status = "dead"
				s = eventID + ":dead"
			} else {
				e.Status = "failed"
				e.NextAttemptAt = next
			}
		}
	}
	f.marks = append(f.marks, s)
	return nil
}

func (f *fakeOutbox) MarkConsumerProcessed(eventID, consumer string) error {
	f.processed[eventID+"|"+consumer] = true
	return nil
}

func (f *fakeOutbox) HasConsumerProcessed(eventID, consumer string) (bool, error) {
	return f.processed[eventID+"|"+consumer], nil
}

func newTestEvent(id string) *db.DomainEventRecord {
	return ToRecord(DomainEvent{EventID: id, Type: EventHypothesisProposed, SchemaVersion: EventSchemaV1,
		TaskID: 1, Payload: []byte(`{"k":"v"}`), OccurredAt: time.Now()})
}

// 主成功路径：匹配类型的消费者收到事件、台账落账、事件标 dispatched；
// 不匹配类型的消费者不被调用。
func TestPollOnceHappyPath(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	_, err := fo.EnqueueEvent(newTestEvent("ev-1"))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(fo, DispatcherOptions{})
	var hits []string
	if err := d.RegisterConsumer("alpha", []string{EventHypothesisProposed}, func(_ context.Context, _ DomainEvent) error {
		hits = append(hits, "alpha")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.RegisterConsumer("beta", []string{EventEvidenceRecorded}, func(_ context.Context, _ DomainEvent) error {
		hits = append(hits, "beta")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n, err := d.PollOnce(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("PollOnce: n=%d err=%v", n, err)
	}
	if len(hits) != 1 || hits[0] != "alpha" {
		t.Fatalf("类型过滤失效: %v", hits)
	}
	if !fo.processed["ev-1|alpha"] {
		t.Fatal("消费台账应落账")
	}
	if len(fo.marks) != 1 || fo.marks[0] != "ev-1:dispatched" {
		t.Fatalf("事件应标 dispatched: %v", fo.marks)
	}
}

// 幂等路径：同一事件重投，已处理的消费者被台账跳过、不再产生重复副作用。
func TestPollOnceIdempotentRedelivery(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	_, _ = fo.EnqueueEvent(newTestEvent("ev-r"))
	d := NewDispatcher(fo, DispatcherOptions{})
	calls := 0
	if err := d.RegisterConsumer("c1", nil, func(_ context.Context, _ DomainEvent) error {
		calls++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 模拟崩溃遗留：租约到期后事件回到可认领状态再投一次。
	fo.events[0].NextAttemptAt = time.Now().Add(-time.Second)
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("重投不应重复执行消费者, calls=%d", calls)
	}
}

// 失败路径：handler 失败 → 退避重试 → 超 MaxEventAttempts 入 dead；
// attempts 一次投递只累加一次（认领时 +1，MarkEventFailed 不再 +1）。
func TestPollOnceRetryThenDead(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	_, _ = fo.EnqueueEvent(newTestEvent("ev-f"))
	d := NewDispatcher(fo, DispatcherOptions{})
	if err := d.RegisterConsumer("bad", nil, func(_ context.Context, _ DomainEvent) error {
		return errors.New("下游故障")
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxEventAttempts; i++ {
		fo.events[0].NextAttemptAt = time.Now().Add(-time.Second) // 每轮手动到期
		if _, err := d.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if i < MaxEventAttempts-1 {
			if fo.events[0].Status != "failed" || !fo.events[0].NextAttemptAt.After(time.Now()) {
				t.Fatalf("第 %d 次失败应退避置 failed: %+v", i+1, fo.events[0])
			}
		}
	}
	if fo.events[0].Status != "dead" {
		t.Fatalf("超限应入 dead, got %s", fo.events[0].Status)
	}
	if fo.events[0].Attempts != MaxEventAttempts {
		t.Fatalf("attempts 应=%d, got %d", MaxEventAttempts, fo.events[0].Attempts)
	}
}

func TestPollOncePanicIsolated(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	_, _ = fo.EnqueueEvent(newTestEvent("ev-p"))
	d := NewDispatcher(fo, DispatcherOptions{})
	if err := d.RegisterConsumer("panicky", nil, func(_ context.Context, _ DomainEvent) error {
		panic("boom")
	}); err != nil {
		t.Fatal(err)
	}
	n, err := d.PollOnce(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("panic 应被隔离不外抛: n=%d err=%v", n, err)
	}
	if len(fo.marks) == 0 || fo.marks[len(fo.marks)-1] != "ev-p:failed" {
		t.Fatalf("panic 应按失败收尾: %v", fo.marks)
	}
}

// 注册约束：同名消费者拒绝（幂等台账键唯一）；空参数拒绝；无消费者时事件
// 也正常标 dispatched（事件先落库，消费方可以后接）。
func TestRegisterConsumerRules(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	d := NewDispatcher(fo, DispatcherOptions{})
	fn := func(_ context.Context, _ DomainEvent) error { return nil }
	if err := d.RegisterConsumer("", nil, fn); err == nil {
		t.Fatal("空 name 应拒绝")
	}
	if err := d.RegisterConsumer("x", nil, nil); err == nil {
		t.Fatal("nil handler 应拒绝")
	}
	if err := d.RegisterConsumer("x", nil, fn); err != nil {
		t.Fatalf("首次注册应成功: %v", err)
	}
	if err := d.RegisterConsumer("x", nil, fn); err == nil {
		t.Fatal("同名重复注册应拒绝")
	}
	_, _ = fo.EnqueueEvent(newTestEvent("ev-none"))
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fo.marks) != 1 || fo.marks[0] != "ev-none:dispatched" {
		t.Fatalf("无消费者事件应标 dispatched: %v", fo.marks)
	}
}

// envelope ↔ 库行互转：字段一一对应，0 语义对齐。
func TestToRecordRoundTrip(t *testing.T) {
	ev := DomainEvent{EventID: "ev-x", Type: EventTaskGoalEvaluated, SchemaVersion: EventSchemaV1,
		TaskID: 3, CompanyID: 9, ExecutionID: "exec-1", CorrelationID: "corr-1", CausationID: "cause-1",
		ScopeVersion: 42, Payload: []byte(`{}`)}
	rec := ToRecord(ev)
	if rec.CompanyID != 9 || rec.ScopeVersion != 42 || rec.SchemaVersion != EventSchemaV1 || rec.EventID != "ev-x" {
		t.Fatalf("ToRecord 投影不符: %+v", rec)
	}
	back := FromRecord(rec)
	if back.CompanyID != 9 || back.ScopeVersion != 42 || back.EventID != "ev-x" || back.Type != EventTaskGoalEvaluated {
		t.Fatalf("FromRecord 回投影不符: %+v", back)
	}
	// 0 版本补缺省；空 payload 补 {}。
	zero := ToRecord(DomainEvent{EventID: "ev-z", Type: EventTaskCreated})
	if zero.SchemaVersion != EventSchemaV1 || string(zero.Payload) != "{}" {
		t.Fatalf("缺省补全不符: %+v", zero)
	}
	if FromRecord(nil).EventID != "" {
		t.Fatal("nil 行应投影为空 envelope")
	}
}

// ValidateEvent 契约门：缺 EventID/Type、版本不符、空 payload 在入口拒绝。
func TestValidateEvent(t *testing.T) {
	ok := DomainEvent{EventID: "e1", Type: EventEvidenceRecorded, SchemaVersion: EventSchemaV1, Payload: []byte(`{}`)}
	if err := ValidateEvent(ok); err != nil {
		t.Fatalf("合法事件不应报错: %v", err)
	}
	noID := ok
	noID.EventID = ""
	if err := ValidateEvent(noID); err == nil {
		t.Fatal("缺 EventID 应拒绝")
	}
	noType := ok
	noType.Type = ""
	if err := ValidateEvent(noType); err == nil {
		t.Fatal("缺 Type 应拒绝")
	}
	badVer := ok
	badVer.SchemaVersion = 99
	if err := ValidateEvent(badVer); err == nil {
		t.Fatal("版本不符应拒绝")
	}
	noPayload := ok
	noPayload.Payload = nil
	if err := ValidateEvent(noPayload); err == nil {
		t.Fatal("空 payload 应拒绝（无载荷显式 {}）")
	}
}

// 启停上下文：Start 在 ctx 取消或 Stop 调用后退出，不留后台 goroutine。
func TestStartStopContext(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	_, _ = fo.EnqueueEvent(newTestEvent("ev-start"))
	d := NewDispatcher(fo, DispatcherOptions{PollInterval: 10 * time.Millisecond})
	if err := d.RegisterConsumer("c", nil, func(_ context.Context, _ DomainEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		d.Start(context.Background())
		close(done)
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !fo.processed["ev-start|c"] {
		time.Sleep(5 * time.Millisecond)
	}
	if !fo.processed["ev-start|c"] {
		t.Fatal("Start 应立即轮询首轮事件")
	}
	d.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop 后 Start 未退出")
	}
}

// N-7 / P1-15：包装 ErrSkip 的不可重试消费者按跳过记台账，
// 不触发退避重投、不入 dead，且不中断同事件后续消费者。
func TestPollOnceSkipDoesNotRetryOrDead(t *testing.T) {
	fo := &fakeOutbox{processed: map[string]bool{}}
	if _, err := fo.EnqueueEvent(newTestEvent("evt-skip-1")); err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(fo, DispatcherOptions{})
	if err := d.RegisterConsumer("poison", []string{EventHypothesisProposed}, func(_ context.Context, _ DomainEvent) error {
		return fmt.Errorf("非法载荷: %w", ErrSkip)
	}); err != nil {
		t.Fatal(err)
	}
	secondRan := false
	if err := d.RegisterConsumer("healthy", []string{EventHypothesisProposed}, func(_ context.Context, _ DomainEvent) error {
		secondRan = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n, err := d.PollOnce(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("PollOnce: n=%d err=%v", n, err)
	}
	if !secondRan {
		t.Fatal("不可重试跳过不得中断同事件后续消费者")
	}
	if len(fo.marks) != 1 || fo.marks[0] != "evt-skip-1:dispatched" {
		t.Fatalf("毒丸事件不得入 failed/dead，实际标记=%v", fo.marks)
	}
	if !fo.processed["evt-skip-1|poison"] || !fo.processed["evt-skip-1|healthy"] {
		t.Fatalf("两个消费者都应落台账: %v", fo.processed)
	}
}
