package db

// NOTIF-IDEM-1a（0.18.93）：notification_deliveries 的 (event_id, channel_id)
// 唯一身份 + 历史重复行一次性去重备份。复用既有夹具 notifyTestDB/newTestChannel/
// addTestEvent（同包），不改任何既有测试。

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/notify"
)

func TestNotificationDeliveryUniqueEventChannel(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	ch := newTestChannel(t, d, "webhook", "realtime", "")
	ev := addTestEvent(t, d, notify.EventFindingCreated, 0, notify.Snapshot{})

	if _, err := d.ExecContext(ctx, `INSERT INTO notification_deliveries(event_id, channel_id) VALUES ($1,$2)`, ev, ch.ID); err != nil {
		t.Fatalf("首插应成功: %v", err)
	}
	// 负向：同事件同渠道第二次插入必须被唯一索引拒绝（23505）。
	_, err := d.ExecContext(ctx, `INSERT INTO notification_deliveries(event_id, channel_id) VALUES ($1,$2)`, ev, ch.ID)
	if err == nil || !strings.Contains(err.Error(), "23505") {
		t.Fatalf("重复插入应 23505，实际: %v", err)
	}
}

func TestFanOutIdempotentWithUniqueKey(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	ch := newTestChannel(t, d, "webhook", "realtime", "")
	ev := addTestEvent(t, d, notify.EventFindingCreated, 0, notify.Snapshot{})

	_, delivered, err := d.FanOutPendingEvents(ctx, 200)
	if err != nil {
		t.Fatalf("首轮分派: %v", err)
	}
	if delivered < 1 {
		t.Fatalf("首轮应至少投递 1 条，实际 %d", delivered)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE event_id=$1 AND channel_id=$2`, ev, ch.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("应恰好 1 行投递，实际 %d", rows)
	}
	// 负向：再分派一次不得新增投递（事件已 fanned_out）。
	_, delivered2, err := d.FanOutPendingEvents(ctx, 200)
	if err != nil {
		t.Fatalf("二轮分派: %v", err)
	}
	if delivered2 != 0 {
		t.Fatalf("二轮不得新增投递，实际 %d", delivered2)
	}
}

// 迁移的去重+备份在一个可回滚事务里验证：临时摘掉唯一索引 → 造一 pending 一 sent
// 两行重复 → 重放本单元的 schema SQL → 断言只剩 sent 行且备份表记录了 kept_id。
func TestNotifyDeliveryDedupeMigrationKeepsSent(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	ch := newTestChannel(t, d, "webhook", "realtime", "")
	ev := addTestEvent(t, d, notify.EventFindingCreated, 0, notify.Snapshot{})

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck // 断言后回滚，不污染共享测试库

	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS uq_notification_deliveries_event_channel`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_deliveries WHERE event_id=$1 AND channel_id=$2`, ev, ch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO notification_deliveries(event_id, channel_id, state) VALUES ($1,$2,'pending')`, ev, ch.ID); err != nil {
		t.Fatal(err)
	}
	var sentID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO notification_deliveries(event_id, channel_id, state, sent_at) VALUES ($1,$2,'sent',now()) RETURNING id`, ev, ch.ID).Scan(&sentID); err != nil {
		t.Fatal(err)
	}

	if _, err := tx.ExecContext(ctx, notifyDeliverySchemaSQL); err != nil {
		t.Fatalf("重放 schema 失败: %v", err)
	}

	var kept, n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), max(id) FROM notification_deliveries WHERE event_id=$1 AND channel_id=$2`, ev, ch.ID).Scan(&n, &kept); err != nil {
		t.Fatal(err)
	}
	if n != 1 || int64(kept) != sentID {
		t.Fatalf("应只保留 sent 行 %d，实际 n=%d kept=%d", sentID, n, kept)
	}
	var backedUp int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM notification_deliveries_dedup_backup WHERE event_id=$1 AND channel_id=$2 AND kept_id=$3`, ev, ch.ID, sentID).Scan(&backedUp); err != nil {
		t.Fatal(err)
	}
	if backedUp != 1 {
		t.Fatalf("备份表应记录 1 条被删行，实际 %d", backedUp)
	}
}
