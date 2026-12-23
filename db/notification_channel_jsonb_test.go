package db

// JSONB-B3a（0.18.131）：渠道 config/filter 含 NUL 转义时仍能入库（写入前清洗）。
// 独立新文件，不改既有测试。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNotificationChannelConfigWithNULIsCleaned(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	name := fmt.Sprintf("jsonb-clean-%d", time.Now().UnixNano())
	ch := &NotificationChannel{
		Name: name, Kind: "webhook", Mode: "realtime",
		Config:     json.RawMessage(`{"url":"https://example.com/\u0000x"}`),
		Filter:     json.RawMessage(`{"min_severity":"\u0000high"}`),
		RatePerMin: 10,
	}
	id, err := d.SaveNotificationChannel(ctx, ch)
	if err != nil {
		t.Fatalf("含 NUL 的渠道配置应清洗后入库: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM notification_channels WHERE id=$1`, id) })

	list, err := d.ListNotificationChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range list {
		if got.ID != id {
			continue
		}
		if strings.Contains(string(got.Config), `\u0000`) || strings.Contains(string(got.Filter), `\u0000`) {
			t.Fatalf("入库后不得残留 NUL 转义: config=%s filter=%s", got.Config, got.Filter)
		}
		return
	}
	t.Fatal("未读回刚建的渠道")
}
