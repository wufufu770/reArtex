package db

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"
)

// jsonUnmarshalForTest 包装 json.Unmarshal（测试内统一错误处理）。
func jsonUnmarshalForTest(b []byte, v any) error { return json.Unmarshal(b, v) }

// TI-06 outbox SQL 语义测试（§0.6）：event_id 唯一去重、到期认领、租约与
// attempts 记账、同事务入队、状态迁移、消费幂等台账。派发器逻辑测试在
// events/dispatcher_test.go（内存 fake）。

func TestOutboxRoundTrip(t *testing.T) {
	d := tiSetup(t)
	// 夹具隔离：同事务生产方用例会往 outbox 落真实事件；本用例断言整表行数与
	// 认领批大小，先清空本派生测试库的 outbox（不改任何既有断言）。
	if _, err := d.Exec(`DELETE FROM domain_event_consumers`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DELETE FROM domain_events`); err != nil {
		t.Fatal(err)
	}

	// 入队：新事件 deduped=false；同 event_id 重投是 no-op（生产端幂等键）。
	rec := &DomainEventRecord{EventID: "evt-rt-1", Type: "hypothesis.proposed", TaskID: 0,
		CompanyID: 0, ExecutionID: "exec-1", CorrelationID: "corr-1", CausationID: "cause-1",
		ScopeVersion: 7, Payload: []byte(`{"statement":"s"}`), OccurredAt: time.Now()}
	if _, dedup, err := d.EnqueueEvent(rec); err != nil || dedup {
		t.Fatalf("首次入队: dedup=%v err=%v", dedup, err)
	}
	if _, dedup, err := d.EnqueueEvent(rec); err != nil || !dedup {
		t.Fatalf("重投应去重: dedup=%v err=%v", dedup, err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM domain_events`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("去重后应只有 1 行: n=%d err=%v", n, err)
	}

	// 认领：到期事件被取回且字段完整。
	ctx := context.Background()
	claimed, err := d.ClaimDueEvents(ctx, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("认领: n=%d err=%v", len(claimed), err)
	}
	got := claimed[0]
	if got.EventID != "evt-rt-1" || got.Type != "hypothesis.proposed" || got.ScopeVersion != 7 ||
		got.ExecutionID != "exec-1" {
		t.Fatalf("认领字段不符: %+v", got)
	}
	// payload 被 jsonb 规范化（空白/键序），按解析后语义比较。
	var wantPayload, gotPayload map[string]any
	if err := jsonUnmarshalForTest(rec.Payload, &wantPayload); err != nil {
		t.Fatal(err)
	}
	if err := jsonUnmarshalForTest(got.Payload, &gotPayload); err != nil {
		t.Fatal(err)
	}
	if wantPayload["statement"] != gotPayload["statement"] {
		t.Fatalf("payload 语义不符: want %v got %v", wantPayload, gotPayload)
	}

	// 认领在同事务内推进 60s 租约（next_attempt_at=now()+60s）：状态列仍是
	// pending，但租约期内不会被再次认领；崩溃遗留的行在租约到期后重领
	// （at-least-once 的来源）。这里验证收尾语义，租约语义见下方专测。
	if err := d.MarkEventDispatched("evt-rt-1"); err != nil {
		t.Fatal(err)
	}
	claimed, err = d.ClaimDueEvents(ctx, 10)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("dispatched 不应再被认领: n=%d err=%v", len(claimed), err)
	}

	// 失败退避：置 failed + 未来 next_attempt_at → 未到期不可认领；
	// dead 直接入死信不再认领。
	if err := d.MarkEventFailed("evt-rt-1", "boom", time.Now().Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if claimed, _ := d.ClaimDueEvents(ctx, 10); len(claimed) != 0 {
		t.Fatalf("退避期内不应认领: %d", len(claimed))
	}
	if err := d.MarkEventFailed("evt-rt-1", "boom×5", time.Time{}, true); err != nil {
		t.Fatal(err)
	}
	if claimed, _ := d.ClaimDueEvents(ctx, 10); len(claimed) != 0 {
		t.Fatalf("dead 不应被认领: %d", len(claimed))
	}
}

func TestOutboxConsumerIdempotency(t *testing.T) {
	d := tiSetup(t)

	done, err := d.HasConsumerProcessed("evt-c-1", "queue.hypothesis")
	if err != nil || done {
		t.Fatalf("初始应未处理: done=%v err=%v", done, err)
	}
	if err := d.MarkConsumerProcessed("evt-c-1", "queue.hypothesis"); err != nil {
		t.Fatal(err)
	}
	// 重复记账是 no-op；查询为真；不同消费者互不影响。
	if err := d.MarkConsumerProcessed("evt-c-1", "queue.hypothesis"); err != nil {
		t.Fatalf("重复记账应 no-op: %v", err)
	}
	if done, _ := d.HasConsumerProcessed("evt-c-1", "queue.hypothesis"); !done {
		t.Fatal("记账后应查到已处理")
	}
	if done, _ := d.HasConsumerProcessed("evt-c-1", "queue.evidence"); done {
		t.Fatal("不同消费者不应被连带标记")
	}
}

// tiEventID 生成本轮测试专属 event_id，避免与共享测试库里既有事件撞唯一键。
func tiEventID(prefix string) string {
	return prefix + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

// claimTIEvent 认领一批到期事件，只返回目标 event_id 对应的行（杜绝同库其它测试事件干扰）。
func claimTIEvent(t *testing.T, d *DB, eventID string) *DomainEventRecord {
	t.Helper()
	claimed, err := d.ClaimDueEvents(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range claimed {
		if r.EventID == eventID {
			return r
		}
	}
	return nil
}

// TestEnqueueEventTxRollbackWithState 钉死「事件落库 = 状态已提交」：
// 状态写入与 EnqueueEventTx 同事务；回滚后状态与 domain_events 均不存在，
// 提交后两者同在。
func TestEnqueueEventTxRollbackWithState(t *testing.T) {
	d := tiSetup(t)
	key := tiEventID("ti06_tx_state")
	idRB, idOK := tiEventID("ti06_evt_rb"), tiEventID("ti06_evt_ok")
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)
		_, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=ANY($1::text[])`, []string{idRB, idOK})
	})

	rec := func(id string) *DomainEventRecord {
		return &DomainEventRecord{EventID: id, Type: "task.context.updated", Payload: []byte(`{"k":"v"}`)}
	}
	stateExists := func() int {
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM settings WHERE key=$1`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	eventExists := func(id string) int {
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM domain_events WHERE event_id=$1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 回滚分支：同事务写状态 + 入队事件，整体回滚后两者都不存在。
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES ($1,'rolled-back')`, key); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, _, err := d.EnqueueEventTx(tx, rec(idRB)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if stateExists() != 0 || eventExists(idRB) != 0 {
		t.Fatalf("回滚后状态/事件应皆不存在: state=%d event=%d", stateExists(), eventExists(idRB))
	}

	// 提交分支：同事务写状态 + 入队事件，提交后两者同在。
	tx, err = d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES ($1,'committed')`, key); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, _, err := d.EnqueueEventTx(tx, rec(idOK)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if stateExists() != 1 || eventExists(idOK) != 1 {
		t.Fatalf("提交后状态/事件应皆存在: state=%d event=%d", stateExists(), eventExists(idOK))
	}
}

// TestClaimDueEventsLeaseBlocksReclaim 钉死 60s 认领租约：租约内二次认领 0 行，
// 租约过期后可重新认领。
func TestClaimDueEventsLeaseBlocksReclaim(t *testing.T) {
	d := tiSetup(t)
	id := tiEventID("ti06_lease")
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, id) })
	if _, dedup, err := d.EnqueueEvent(&DomainEventRecord{
		EventID: id, Type: "task.context.updated", Payload: []byte(`{}`),
	}); err != nil || dedup {
		t.Fatalf("入队: dedup=%v err=%v", dedup, err)
	}
	if first := claimTIEvent(t, d, id); first == nil {
		t.Fatal("首次认领应成功")
	}
	var attempts int
	var lease time.Time
	if err := d.QueryRow(`SELECT attempts, next_attempt_at FROM domain_events WHERE event_id=$1`, id).
		Scan(&attempts, &lease); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || !lease.After(time.Now().Add(30*time.Second)) {
		t.Fatalf("认领同事务应记 attempts=1 并推进 60s 租约: attempts=%d lease=%v", attempts, lease)
	}
	if again := claimTIEvent(t, d, id); again != nil {
		t.Fatalf("60s 租约期内不应二次认领: %+v", again)
	}
	// 模拟租约到期（不修改表结构，复用 next_attempt_at）。
	if _, err := d.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second' WHERE event_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if second := claimTIEvent(t, d, id); second == nil {
		t.Fatal("租约过期后应可重领")
	}
	if err := d.QueryRow(`SELECT attempts FROM domain_events WHERE event_id=$1`, id).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("二次认领后 attempts 应为 2, got %d", attempts)
	}
}

// TestMarkEventFailedAttemptsAccounting 钉死一次投递只累加一次 attempts：
// 认领已 +1，MarkEventFailed 的 failed/dead 两分支不得再重复累加。
func TestMarkEventFailedAttemptsAccounting(t *testing.T) {
	d := tiSetup(t)
	id := tiEventID("ti06_fail_attempts")
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, id) })
	if _, _, err := d.EnqueueEvent(&DomainEventRecord{
		EventID: id, Type: "task.context.updated", Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	check := func(wantAttempts int, wantStatus string) {
		t.Helper()
		var attempts int
		var status string
		if err := d.QueryRow(`SELECT attempts, status FROM domain_events WHERE event_id=$1`, id).
			Scan(&attempts, &status); err != nil {
			t.Fatal(err)
		}
		if attempts != wantAttempts || status != wantStatus {
			t.Fatalf("期望 attempts=%d status=%s, 实际 attempts=%d status=%s",
				wantAttempts, wantStatus, attempts, status)
		}
	}

	if claimTIEvent(t, d, id) == nil {
		t.Fatal("首次认领应成功")
	}
	check(1, "pending") // 认领已记 attempts=1
	if err := d.MarkEventFailed(id, "boom", time.Now().Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	check(1, "failed") // 不得因 failed 分支再 +1

	if _, err := d.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second' WHERE event_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if claimTIEvent(t, d, id) == nil {
		t.Fatal("二次认领应成功")
	}
	check(2, "failed")
	if err := d.MarkEventFailed(id, "boom-2", time.Time{}, true); err != nil {
		t.Fatal(err)
	}
	check(2, "dead") // dead 分支同样不得再 +1
}

// 红断言：事件租约过期被二次认领后，旧代次的终态写回命中 CAS 拒绝，
// 不覆写新认领的状态与 attempts。
func TestEventClaimGenerationCASRejectsStaleFinalization(t *testing.T) {
	d := openTestDB(t)
	ev := &DomainEventRecord{
		EventID: "cas-stale-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Type:    EventTaskCreated,
		Payload: json.RawMessage(`{"k":"v"}`),
	}
	if _, _, err := d.EnqueueEvent(ev); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, ev.EventID) })
	first, err := d.ClaimDueEvents(t.Context(), 10)
	if err != nil || len(first) != 1 {
		t.Fatalf("首次认领: n=%d err=%v", len(first), err)
	}
	// 让租约过期以模拟长消费者 >60s。
	if _, err := d.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second' WHERE event_id=$1`, ev.EventID); err != nil {
		t.Fatal(err)
	}
	second, err := d.ClaimDueEvents(t.Context(), 10)
	if err != nil || len(second) != 1 {
		t.Fatalf("二次认领: n=%d err=%v", len(second), err)
	}
	if first[0].Attempts+1 != second[0].Attempts {
		t.Fatalf("代次应递增: first=%d second=%d", first[0].Attempts, second[0].Attempts)
	}
	if err := d.MarkEventFailed(ev.EventID, "stale", time.Now().Add(time.Hour), true, first[0].Attempts); !errors.Is(err, ErrEventClaimStale) {
		t.Fatalf("旧代次终态写回必须返回 ErrEventClaimStale，got=%v", err)
	}
	if err := d.MarkEventDispatched(ev.EventID, second[0].Attempts); err != nil {
		t.Fatalf("新代次终态写回应成功: %v", err)
	}
	var status string
	if err := d.QueryRow(`SELECT status FROM domain_events WHERE event_id=$1`, ev.EventID).Scan(&status); err != nil || status != "dispatched" {
		t.Fatalf("最终状态应为 dispatched: status=%s err=%v", status, err)
	}
}

func TestEventClaimRenewalStaleGuard(t *testing.T) {
	d := openTestDB(t)
	ev := &DomainEventRecord{
		EventID: "renew-stale-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Type:    EventTaskCreated,
		Payload: json.RawMessage(`{"k":"v"}`),
	}
	if _, _, err := d.EnqueueEvent(ev); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM domain_events WHERE event_id=$1`, ev.EventID) })
	first, err := d.ClaimDueEvents(t.Context(), 10)
	if err != nil || len(first) != 1 {
		t.Fatalf("首次认领: n=%d err=%v", len(first), err)
	}
	if _, err := d.Exec(`UPDATE domain_events SET next_attempt_at=now()-interval '1 second' WHERE event_id=$1`, ev.EventID); err != nil {
		t.Fatal(err)
	}
	second, err := d.ClaimDueEvents(t.Context(), 10)
	if err != nil || len(second) != 1 {
		t.Fatalf("二次认领: n=%d err=%v", len(second), err)
	}
	if err := d.RenewEventClaim(ev.EventID, first[0].Attempts); !errors.Is(err, ErrEventClaimStale) {
		t.Fatalf("旧代次续租必须返回 ErrEventClaimStale，got=%v", err)
	}
	if err := d.RenewEventClaim(ev.EventID, second[0].Attempts); err != nil {
		t.Fatalf("新代次续租应成功: %v", err)
	}
}
