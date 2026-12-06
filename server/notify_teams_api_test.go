package server

// L-03（0.15.241）团队路由：真实路由表+JWT 的 HTTP 面测试。
// 验收口径：不同群组收不同事件且投递历史渠道各不相同；删路由后事件不再投递；
// 词表外事件类型 400；无 token 401。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

func TestNotifyTeamsRoutingHTTP(t *testing.T) {
	f := newNotifyFixture(t)
	ctx := context.Background()

	// 两个渠道（红队钉钉群 / 值班飞书群）。
	chRedID := f.createChannel(t, map[string]any{
		"name": "HTTP路由-红队渠道", "kind": notify.KindDingTalk, "mode": db.NotifyModeRealtime,
		"config": map[string]any{"webhook": "https://e.test/red"},
	})
	chDutyID := f.createChannel(t, map[string]any{
		"name": "HTTP路由-值班渠道", "kind": notify.KindFeishu, "mode": db.NotifyModeRealtime,
		"config": map[string]any{"webhook": "https://e.test/duty"},
		// 状态变更事件按既有语义只发给显式勾选 on_status_change 的渠道——
		// 路由门与渠道过滤是组合关系：路由决定「谁在候选里」，渠道过滤仍然生效。
		"filter": map[string]any{"on_status_change": true},
	})

	// 建两个群组。
	post := func(path, body string) int {
		return f.request(http.MethodPost, path, body).Code
	}
	if c := post("/api/notify/teams", `{"name":"HTTP路由-红队群","note":"只收新漏洞"}`); c != 200 {
		t.Fatalf("建红队群失败: %d", c)
	}
	if c := post("/api/notify/teams", `{"name":"HTTP路由-值班群","note":"只收状态变更"}`); c != 200 {
		t.Fatalf("建值班群失败: %d", c)
	}

	// 总览：群组、词表、渠道一次拿全。
	ovRec := f.request(http.MethodGet, "/api/notify/teams", "")
	if ovRec.Code != 200 {
		t.Fatalf("总览失败 %d: %s", ovRec.Code, ovRec.Body)
	}
	var ov struct {
		Teams []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Routes []struct {
				EventKind string `json:"event_kind"`
				ChannelID int64  `json:"channel_id"`
				Enabled   bool   `json:"enabled"`
			} `json:"routes"`
		} `json:"teams"`
		Kinds []struct {
			Value string `json:"value"`
		} `json:"kinds"`
		Channels []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("总览解析失败: %v", err)
	}
	if len(ov.Teams) != 2 || len(ov.Kinds) < 9 || len(ov.Channels) < 2 {
		t.Fatalf("总览形状异常: teams=%d kinds=%d channels=%d", len(ov.Teams), len(ov.Kinds), len(ov.Channels))
	}
	teamByName := map[string]int64{}
	for _, tm := range ov.Teams {
		teamByName[tm.Name] = tm.ID
	}
	teamRed := teamByName["HTTP路由-红队群"]
	teamDuty := teamByName["HTTP路由-值班群"]
	if teamRed == 0 || teamDuty == 0 {
		t.Fatalf("总览缺群组: %v", teamByName)
	}
	t.Cleanup(func() {
		// 团队是全局分发口径的开关——用例结束必须摘掉，别的影响面（含其它
		// 用例的「零群组=广播」前提）立即恢复既有行为。
		_, _ = f.pg.Exec(`DELETE FROM notify_teams WHERE name LIKE 'HTTP路由-%'`)
	})

	// 保存路由：红队群 finding_created→红队渠道；值班群 finding_status_changed→值班渠道。
	putRoutes := func(teamID int64, body string) int {
		return f.request(http.MethodPut, "/api/notify/teams/"+strconv.FormatInt(teamID, 10)+"/routes", body).Code
	}
	if c := putRoutes(teamRed, `{"routes":[{"event_kind":"finding_created","channel_id":`+strconv.FormatInt(chRedID, 10)+`,"enabled":true}]}`); c != 200 {
		t.Fatalf("存红队路由失败: %d", c)
	}
	if c := putRoutes(teamDuty, `{"routes":[{"event_kind":"finding_status_changed","channel_id":`+strconv.FormatInt(chDutyID, 10)+`,"enabled":true}]}`); c != 200 {
		t.Fatalf("存值班路由失败: %d", c)
	}

	// 各发一条事件（finding_created / finding_status_changed），fan-out 后按
	// 渠道数断言：各归各的渠道，互不串扰。
	f.record(t, "路由命中漏洞", "high")
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	countDeliveries := func(channelID int64, kind string) int {
		var n int
		if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries d
JOIN notification_events e ON e.id=d.event_id
WHERE d.channel_id=$1 AND e.kind=$2 AND e.id > $3`, channelID, kind, f.cleanupMark).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countDeliveries(chRedID, notify.EventFindingCreated); n != 1 {
		t.Fatalf("finding_created 应只投红队渠道一条: %d", n)
	}

	// 状态变更事件走值班渠道：直接落一条该 kind 的事件再 fan-out。
	if _, err := f.pg.AddNotificationEvent(ctx, notify.EventFindingStatusChanged, 0, notify.Snapshot{
		Kind: notify.EventFindingStatusChanged, Name: "路由状态变更", Severity: "high",
		FromStatus: "pending", ToStatus: "fixed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	if n := countDeliveries(chDutyID, notify.EventFindingStatusChanged); n != 1 {
		t.Fatalf("finding_status_changed 应只投值班渠道一条: %d", n)
	}
	// 两条投递渠道各不相同（验收①「投递历史里渠道各不相同」的行为面）。
	if n := countDeliveries(chRedID, notify.EventFindingStatusChanged); n != 0 {
		t.Fatalf("状态变更不应投红队渠道: %d", n)
	}

	// —— 验收②：删掉红队群全部路由后，同类事件不再投递 ——
	if c := putRoutes(teamRed, `{"routes":[]}`); c != 200 {
		t.Fatalf("清空红队路由失败: %d", c)
	}
	f.record(t, "删路由后漏洞", "high")
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 50); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries d
JOIN notification_events e ON e.id=d.event_id
WHERE e.kind=$1 AND e.id > $2 AND d.channel_id IN ($3,$4)`,
		notify.EventFindingCreated, f.cleanupMark, chRedID, chDutyID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	// 注意：此时值班群仍路由 finding_status_changed，finding_created 无人接收
	// ——红队渠道不应再出现新的 finding_created 投递。
	var redCreated int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries d
JOIN notification_events e ON e.id=d.event_id
WHERE e.kind=$1 AND e.id > $2 AND d.channel_id=$3`,
		notify.EventFindingCreated, f.cleanupMark, chRedID).Scan(&redCreated); err != nil {
		t.Fatal(err)
	}
	if redCreated != 1 { // 只有最早那条「路由命中漏洞」
		t.Fatalf("清空路由后不应有新的 finding_created 投递: %d", redCreated)
	}
	_ = total

	// —— 校验面：词表外 kind / 不存在渠道 / 空名 / 重名 / 不存在群组 ——
	if c := putRoutes(teamRed, `{"routes":[{"event_kind":"approval_pending","channel_id":`+strconv.FormatInt(chRedID, 10)+`}]}`); c != 400 {
		t.Fatalf("词表外 kind 应 400: %d", c)
	}
	if c := putRoutes(teamRed, `{"routes":[{"event_kind":"finding_created","channel_id":999999}]}`); c != 400 {
		t.Fatalf("不存在渠道应 400: %d", c)
	}
	if c := post("/api/notify/teams", `{"name":"  "}`); c != 400 {
		t.Fatalf("空名应 400: %d", c)
	}
	if c := post("/api/notify/teams", `{"name":"HTTP路由-红队群"}`); c != 400 {
		t.Fatalf("重名应 400: %d", c)
	}
	if c := f.request(http.MethodPut, "/api/notify/teams/999999/routes", `{"routes":[]}`).Code; c != 404 {
		t.Fatalf("不存在群组存路由应 404: %d", c)
	}
	if c := f.request(http.MethodDelete, "/api/notify/teams/999999", "").Code; c != 404 {
		t.Fatalf("删除不存在群组应 404: %d", c)
	}

	// —— 删除群组：路由级联消失，总览不再返回 ——
	if c := f.request(http.MethodDelete, "/api/notify/teams/"+strconv.FormatInt(teamDuty, 10), "").Code; c != 200 {
		t.Fatalf("删除值班群失败: %d", c)
	}
	if _, err := f.pg.Exec(`SELECT 1 FROM notify_team_routes WHERE team_id=$1`, teamDuty); err == nil {
		var n int
		if err := f.pg.QueryRow(`SELECT count(*) FROM notify_team_routes WHERE team_id=$1`, teamDuty).Scan(&n); err != nil || n != 0 {
			t.Fatalf("删除群组后路由应级联消失: n=%d err=%v", n, err)
		}
	}

	// —— 无 token 401（四个端点全查）：直打 Handler 不带 Authorization 头 ——
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/notify/teams"},
		{"POST", "/api/notify/teams"},
		{"DELETE", "/api/notify/teams/1"},
		{"PUT", "/api/notify/teams/1/routes"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("%s %s 无 token 应 401，got %d", tc.method, tc.path, w.Code)
		}
	}
}
