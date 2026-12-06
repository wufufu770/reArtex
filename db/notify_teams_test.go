package db

// L-03（0.15.241）团队路由：CRUD + 路由分发的 db 侧集成（fan-out 路由门）。
// 验收口径来自卡面：不同群组收不同事件、删路由后不再投递、加路由后下一次
// 事件即按新路由发送、未知事件类型不投递。

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/notify"
)

// seedRouteChannel 建一个指定名的测试渠道（供路由断言按 id 区分红队/值班）。
func seedRouteChannel(t *testing.T, d *DB, name, kind string) *NotificationChannel {
	t.Helper()
	ch := &NotificationChannel{
		Name:       name,
		Kind:       kind,
		Mode:       "realtime",
		Config:     []byte(`{"webhook":"https://e.test/hook"}`),
		Filter:     []byte(`{}`),
		RatePerMin: 100,
	}
	id, err := d.SaveNotificationChannel(context.Background(), ch)
	if err != nil {
		t.Fatalf("建渠道失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM notification_channels WHERE id=$1`, id) })
	ch.ID = id
	return ch
}

func seedRouteTeam(t *testing.T, d *DB, name, note string) int64 {
	t.Helper()
	id, err := d.CreateNotifyTeam(context.Background(), name, note)
	if err != nil {
		t.Fatalf("建群组失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM notify_teams WHERE id=$1`, id) })
	return id
}

func countDeliveriesForFinding(t *testing.T, d *DB, findingID int64, channelID int64) int {
	t.Helper()
	var n int
	err := d.QueryRow(`SELECT count(*) FROM notification_deliveries d
JOIN notification_events e ON e.id=d.event_id
WHERE e.finding_id=$1 AND d.channel_id=$2`, findingID, channelID).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNotifyTeamsRouting(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	chRed := seedRouteChannel(t, d, "路由测试-红队渠道", notify.KindDingTalk)
	chDuty := seedRouteChannel(t, d, "路由测试-值班渠道", notify.KindFeishu)

	if exists, err := d.HasNotifyTeams(ctx); err != nil || exists {
		t.Fatalf("初始状态不应有群组: exists=%v err=%v", exists, err)
	}

	// 两个群组：红队群收 finding_created→红队渠道，值班群收 finding_status_changed→值班渠道。
	teamRed := seedRouteTeam(t, d, "路由测试-红队群", "只收新漏洞")
	teamDuty := seedRouteTeam(t, d, "路由测试-值班群", "只收状态变更")

	if err := d.SetNotifyTeamRoutes(ctx, teamRed, []NotifyTeamRoute{
		{TeamID: teamRed, EventKind: notify.EventFindingCreated, ChannelID: chRed.ID, Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetNotifyTeamRoutes(ctx, teamDuty, []NotifyTeamRoute{
		{TeamID: teamDuty, EventKind: notify.EventFindingStatusChanged, ChannelID: chDuty.ID, Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}

	// 读回：整组替换后的路由各归其位。
	routesRed, err := d.ListNotifyTeamRoutes(ctx, teamRed)
	if err != nil || len(routesRed) != 1 || routesRed[0].ChannelID != chRed.ID {
		t.Fatalf("红队路由读回异常: %+v err=%v", routesRed, err)
	}
	if exists, err := d.HasNotifyTeams(ctx); err != nil || !exists {
		t.Fatalf("建群组后 HasNotifyTeams 应为真: %v %v", exists, err)
	}

	// ResolveNotifyChannelIDs 按事件类型解析，跨群组各归各的渠道。
	got, err := d.ResolveNotifyChannelIDs(ctx, notify.EventFindingCreated)
	if err != nil || len(got) != 1 || got[0] != chRed.ID {
		t.Fatalf("finding_created 路由解析应为红队渠道: %v err=%v", got, err)
	}
	got, err = d.ResolveNotifyChannelIDs(ctx, notify.EventFindingStatusChanged)
	if err != nil || len(got) != 1 || got[0] != chDuty.ID {
		t.Fatalf("finding_status_changed 路由解析应为值班渠道: %v err=%v", got, err)
	}
	// 未配置的事件类型解析为空（fail-closed 的读侧面）。
	got, err = d.ResolveNotifyChannelIDs(ctx, notify.EventTaskBudgetExhausted)
	if err != nil || len(got) != 0 {
		t.Fatalf("未配置事件类型应解析为空: %v err=%v", got, err)
	}

	// —— fan-out 路由门（存在群组时按路由分发）——
	addTestEvent(t, d, notify.EventFindingCreated, 9901, notify.Snapshot{
		VulnClass: "sqli", Name: "路由命中", Severity: "high",
	})
	addTestEvent(t, d, notify.EventTaskBudgetExhausted, 0, notify.Snapshot{
		Name: "预算耗尽", Severity: "high", Summary: "无路由不应投递",
	})
	if _, _, err := d.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	if n := countDeliveriesForFinding(t, d, 9901, chRed.ID); n != 1 {
		t.Fatalf("finding_created 应只投红队渠道一条: red=%d", n)
	}
	if n := countDeliveriesForFinding(t, d, 9901, chDuty.ID); n != 0 {
		t.Fatalf("finding_created 不应投值班渠道: duty=%d", n)
	}
	// 未配置路由的事件类型：任何渠道都不产生投递（fail-closed，验收③行为面）。
	var nBudget int
	if err := d.QueryRow(`SELECT count(*) FROM notification_deliveries d
JOIN notification_events e ON e.id=d.event_id WHERE e.kind=$1 AND d.channel_id IN ($2,$3)`,
		notify.EventTaskBudgetExhausted, chRed.ID, chDuty.ID).Scan(&nBudget); err != nil {
		t.Fatal(err)
	}
	if nBudget != 0 {
		t.Fatalf("未配置路由的事件类型不应产生投递: %d", nBudget)
	}

	// —— 验收②前半：删掉 finding_created 全部路由后，同类事件不再投递 ——
	if err := d.SetNotifyTeamRoutes(ctx, teamRed, nil); err != nil {
		t.Fatal(err)
	}
	addTestEvent(t, d, notify.EventFindingCreated, 9902, notify.Snapshot{
		VulnClass: "sqli", Name: "删路由后", Severity: "high",
	})
	if _, _, err := d.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	if n := countDeliveriesForFinding(t, d, 9902, chRed.ID); n != 0 {
		t.Fatalf("删除全部路由后同类事件不应再投递: red=%d", n)
	}

	// —— 验收②后半：新增路由后下一次事件即按新路由发送（无需重启）——
	if err := d.SetNotifyTeamRoutes(ctx, teamRed, []NotifyTeamRoute{
		{TeamID: teamRed, EventKind: notify.EventFindingCreated, ChannelID: chDuty.ID, Enabled: true}, // 换到值班渠道
	}); err != nil {
		t.Fatal(err)
	}
	addTestEvent(t, d, notify.EventFindingCreated, 9903, notify.Snapshot{
		VulnClass: "sqli", Name: "改路由后", Severity: "high",
	})
	if _, _, err := d.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	if n := countDeliveriesForFinding(t, d, 9903, chDuty.ID); n != 1 {
		t.Fatalf("新增路由后下一次事件应按新路由投递: duty=%d", n)
	}
}

// TestNotifyTeamsLegacyPassthrough 是兼容闸的负证：一个群组都不存在时，分发
// 保持既有口径（启用渠道×过滤匹配全部收事件）——团队路由是显式配置行为，
// 不建群组就不改变现有投递。
func TestNotifyTeamsLegacyPassthrough(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	chA := seedRouteChannel(t, d, "路由测试-广渠道A", notify.KindDingTalk)
	chB := seedRouteChannel(t, d, "路由测试-广渠道B", notify.KindFeishu)

	if exists, err := d.HasNotifyTeams(ctx); err != nil || exists {
		t.Fatalf("前置：不应有群组: %v %v", exists, err)
	}
	addTestEvent(t, d, notify.EventFindingCreated, 9911, notify.Snapshot{
		VulnClass: "xss", Name: "无群组广播", Severity: "high",
	})
	if _, _, err := d.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	if n := countDeliveriesForFinding(t, d, 9911, chA.ID); n != 1 {
		t.Fatalf("零群组时事件应广播（渠道A缺投递）: %d", n)
	}
	if n := countDeliveriesForFinding(t, d, 9911, chB.ID); n != 1 {
		t.Fatalf("零群组时事件应广播（渠道B缺投递）: %d", n)
	}
}

// TestNotifyTeamsUnknownKindNotDelivered 是验收③的 db 侧：词表外 kind（拼写
// 错误/未来新增未扩词表）在存在群组时不投递。告警日志由 fan-out 落 server 日志，
// 这里断言行为面（无投递、事件标记 fanned_out 不卡队列）。
func TestNotifyTeamsUnknownKindNotDelivered(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	chA := seedRouteChannel(t, d, "路由测试-未知事件渠道", notify.KindDingTalk)

	team := seedRouteTeam(t, d, "路由测试-未知事件组", "")
	if err := d.SetNotifyTeamRoutes(ctx, team, []NotifyTeamRoute{
		{TeamID: team, EventKind: notify.EventFindingCreated, ChannelID: chA.ID, Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}

	evID := addTestEvent(t, d, "approval_pending", 0, notify.Snapshot{
		Name: "拼写错误的事件", Severity: "info",
	})
	if _, _, err := d.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	var nDel, nFan int
	if err := d.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE event_id=$1`, evID).Scan(&nDel); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT fanned_out::int FROM notification_events WHERE id=$1`, evID).Scan(&nFan); err != nil {
		t.Fatal(err)
	}
	if nDel != 0 {
		t.Fatalf("未知事件类型不应产生投递: %d", nDel)
	}
	if nFan != 1 {
		t.Fatalf("未知事件也应标记 fanned_out（不卡队列）: %d", nFan)
	}
}
