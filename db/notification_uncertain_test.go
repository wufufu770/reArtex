package db

// NOTIF-IDEM-1d（0.18.94）：uncertain 状态不可自动领取，但可人工重发。
// 独立新文件，不改既有测试。

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/notify"
)

func TestUncertainNotClaimableButRetryable(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	ch := newTestChannel(t, d, "webhook", "realtime", "")
	ev := addTestEvent(t, d, notify.EventFindingCreated, 0, notify.Snapshot{})

	var id int64
	if err := d.QueryRowContext(ctx, `INSERT INTO notification_deliveries(event_id, channel_id, state)
VALUES ($1::bigint,$2::bigint,'sending') RETURNING id`, ev, ch.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDeliveriesUncertain(ctx, []int64{id}, "已发出但标记失败"); err != nil {
		t.Fatal(err)
	}
	// 到期也不得被自动领取。
	if _, err := d.ExecContext(ctx, `UPDATE notification_deliveries
SET next_attempt_at=now()-interval '1 minute' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	items, err := d.ClaimRealtimeDeliveries(ctx, ch.ID, 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.ID == id {
			t.Fatalf("uncertain 不得被自动领取: %+v", it)
		}
	}
	// 人工可重发：回 pending 并清零 attempts。
	if err := d.RetryNotificationDelivery(ctx, id); err != nil {
		t.Fatalf("uncertain 应允许人工重发: %v", err)
	}
	var state string
	var attempts int
	if err := d.QueryRowContext(ctx, `SELECT state, attempts FROM notification_deliveries WHERE id=$1`, id).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != NotifyStatePending || attempts != 0 {
		t.Fatalf("重发后应为 pending/attempts=0，实际 %s/%d", state, attempts)
	}
}
