package server

// G-10 三通道 LLM 轮换测试（卡面验收 3 + 配置校验 + 熔断观测）：
//  1. 通道级归因视图每通道的调用数、token、缓存命中率与 llm_usage 直接聚合一致；
//  2. 任一通道缺单价时 HasPrice=false 且成本记 0 并进 issues（prices_missing 语义）；
//  3. 熔断/恢复事件留痕（persist/forget 接线，llmpool 本体零改动）。

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// channelFixture 造三个轮换池通道（+1 个 pool_exclude 专用通道），返回
// id → profile_name：chA 有用量有价（命中率 800/1000=0.8）、chB 有用量缺价
// （命中率 0.1）、chC 无用量有价（全 0）。
func channelFixture(t *testing.T, pg *db.DB) map[int64]string {
	t.Helper()
	stamp := time.Now().UnixNano()
	mk := func(tag string, exclude bool) int64 {
		id, err := pg.SaveProfile(&db.LLMProfile{Name: fmt.Sprintf("ch-%s-%d", tag, stamp),
			Format: "openai", Model: "m", BaseURL: "http://127.0.0.1:9/v1",
			APIKey: "sk-test", PoolExclude: exclude})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	chA, chB, chC := mk("a", false), mk("b", false), mk("c", false)
	mk("x", true) // 专用通道：不进视图
	ids := []int64{chA, chB, chC}
	names := map[int64]string{}
	for _, id := range ids {
		p, err := pg.ProfileByID(id)
		if err != nil {
			t.Fatal(err)
		}
		names[id] = p.Name
	}
	t.Cleanup(func() {
		pg.Exec(`DELETE FROM llm_profiles WHERE id=ANY($1::bigint[]) OR name=$2`,
			ids, fmt.Sprintf("ch-x-%d", stamp))
		pg.Exec(`DELETE FROM llm_profile_prices WHERE profile_name IN ($1,$2,$3)`,
			names[chA], names[chB], names[chC])
		pg.Exec(`DELETE FROM llm_usage WHERE profile_name IN ($1,$2,$3)`,
			names[chA], names[chB], names[chC])
	})

	// 用量：chA 10 次调用 in=1000 cache=800（命中率 0.8）；chB 5 次 in=100 cache=10。
	for i := 0; i < 10; i++ {
		if err := pg.InsertLLMUsage(&db.LLMUsage{TaskID: fmt.Sprint(93_000_000_0000 + chA),
			Worker: "worker", Model: names[chA], ProfileName: names[chA],
			InputTokens: 100, OutputTokens: 50, CacheRead: 80, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if err := pg.InsertLLMUsage(&db.LLMUsage{TaskID: fmt.Sprint(93_000_000_0000 + chB),
			Worker: "worker", Model: names[chB], ProfileName: names[chB],
			InputTokens: 20, OutputTokens: 10, CacheRead: 2, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	// 单价：chA、chC 有；chB 缺（验收：HasPrice=false、成本 0、进 issues）。
	for _, name := range []string{names[chA], names[chC]} {
		if err := pg.SaveProfilePrice(db.ProfilePrice{ProfileName: name,
			PerMInput: 2, PerMOutput: 2, PerMCacheRead: 0.2}); err != nil {
			t.Fatal(err)
		}
	}
	return names
}

func byChannelName(channels []ChannelHealth, name string) *ChannelHealth {
	for i := range channels {
		if channels[i].ProfileName == name {
			return &channels[i]
		}
	}
	return nil
}

// issueMentions 报告 issues 里是否有提到 name 的条目。
func issueMentions(issues []string, name string) bool {
	for _, is := range issues {
		if strings.Contains(is, name) {
			return true
		}
	}
	return false
}

func TestChannelHealthViewMatchesDirectAggregation(t *testing.T) {
	_, pg := taskHallTestServer(t)
	names := channelFixture(t, pg)
	// 夹具返回 map 只保序不保键名——按插入顺序重建三个 id。
	var ids []int64
	for id := range names {
		ids = append(ids, id)
	}
	if len(ids) != 3 {
		t.Fatalf("夹具应 3 个池通道: %d", len(ids))
	}

	channels, issues, err := ValidateLLMChannels(pg, 7)
	if err != nil {
		t.Fatal(err)
	}

	// 逐通道与直接聚合对账（验收 3）。chA 的特征：有用量、有价、命中率 0.8。
	a := byChannelName(channels, names[ids[0]])
	if a == nil {
		t.Fatalf("视图缺通道 %s: %+v", names[ids[0]], channels)
	}
	var calls, inTok, cacheRead int64
	if err := pg.QueryRow(`SELECT count(*), COALESCE(sum(input_tokens),0), COALESCE(sum(cache_read),0)
FROM llm_usage WHERE profile_name=$1`, a.ProfileName).Scan(&calls, &inTok, &cacheRead); err != nil {
		t.Fatal(err)
	}
	if a.Calls != calls || a.InputTokens != inTok || a.CacheRead != cacheRead {
		t.Fatalf("视图 %v/%v/%v != 直接聚合 %v/%v/%v", a.Calls, a.InputTokens, a.CacheRead, calls, inTok, cacheRead)
	}
	if a.HitRate <= 0 || a.HitRate != float64(cacheRead)/float64(inTok) {
		t.Fatalf("命中率应 = cache_read/input（0.8）: %v", a.HitRate)
	}
	if !a.HasPrice || a.Cost <= 0 {
		t.Fatalf("有价通道应算出成本: HasPrice=%v Cost=%v", a.HasPrice, a.Cost)
	}

	// 缺价通道（验收 3 后半）：有用量、HasPrice=false、成本 0、进 issues。
	b := byChannelName(channels, names[ids[1]])
	if b == nil {
		t.Fatalf("视图缺通道 %s", names[ids[1]])
	}
	if b.Calls == 0 {
		t.Fatalf("夹具 chB 应有用量: %+v", b)
	}
	if b.HasPrice || b.Cost != 0 {
		t.Fatalf("缺价通道应 HasPrice=false 成本 0: %+v", b)
	}
	if !issueMentions(issues, b.ProfileName) {
		t.Fatalf("缺价通道应进 issues: %v", issues)
	}

	// 无用量通道：全 0 但有价、不缺报。
	c := byChannelName(channels, names[ids[2]])
	if c == nil || c.Calls != 0 || c.HitRate != 0 || c.Cost != 0 || !c.HasPrice {
		t.Fatalf("无用量有价通道应全 0 且 HasPrice=true: %+v", c)
	}
	// pool_exclude 专用通道不进轮换视图。
	for _, ch := range channels {
		if ch.PoolExclude {
			t.Fatalf("pool_exclude 通道不应进轮换视图: %+v", ch)
		}
	}
}

func TestValidateLLMChannelsIssues(t *testing.T) {
	_, pg := taskHallTestServer(t)
	stamp := time.Now().UnixNano()
	// 无 key 通道：进不了池（PoolProfiles 只收带 key 的通道）→ issue。
	if _, err := pg.SaveProfile(&db.LLMProfile{Name: fmt.Sprintf("ch-nokey-%d", stamp),
		Format: "openai", Model: "m", BaseURL: "http://127.0.0.1:9/v1"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM llm_profiles WHERE name=$1`, fmt.Sprintf("ch-nokey-%d", stamp)) })
	_, issues, err := ValidateLLMChannels(pg, 7)
	if err != nil {
		t.Fatal(err)
	}
	sawNoKey := false
	for _, is := range issues {
		if strings.Contains(is, "API Key") {
			sawNoKey = true
		}
	}
	if !sawNoKey {
		t.Fatalf("无 key 通道应报 issue: %v", issues)
	}
}

// TestBreakerTripRecoverObserved 走真接线：newLLMHealthRegistry 的 persist/forget
// 钩子在 Trip/Pass 时落 breaker_trip/breaker_recover 留痕（llmpool 本体零改动；
// 留痕通道是 llm_records 的 governance 行——activity 表 exploration_id NOT NULL，
// profile 级事件没有探索归属，卡面差异已登记）。
func TestBreakerTripRecoverObserved(t *testing.T) {
	_, pg := taskHallTestServer(t)
	id, err := pg.SaveProfile(&db.LLMProfile{Name: fmt.Sprintf("ch-brk-%d", time.Now().UnixNano()),
		Format: "openai", Model: "m", BaseURL: "http://127.0.0.1:9/v1", APIKey: "sk-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = pg.DeleteProfile(id)
		p, _ := pg.ProfileByID(id)
		name := fmt.Sprintf("#%d", id)
		if p != nil {
			name = p.Name
		}
		pg.Exec(`DELETE FROM llm_records WHERE worker='governance' AND model=$1 AND raw_response LIKE '%breaker_%'`, name)
	})
	p, _ := pg.ProfileByID(id)

	reg := newLLMHealthRegistry(pg)
	// 硬失败一次即开闸（Trip 返回 true），persist 异步落 trip 留痕。
	if !reg.Trip(id, "boom 500", true) {
		t.Fatal("硬失败应立即开闸")
	}
	tripSeen := waitForGovernanceRow(t, pg, `SELECT count(*) FROM llm_records WHERE worker='governance'
AND raw_response LIKE '%breaker_trip%' AND model=$1`, p.Name)
	if !tripSeen {
		t.Fatal("熔断开闸应落 breaker_trip 留痕")
	}
	// 恢复（Pass 清掉非干净状态）→ forget 钩子落 recover 留痕。
	reg.Pass(id)
	if !waitForGovernanceRow(t, pg, `SELECT count(*) FROM llm_records WHERE worker='governance'
AND raw_response LIKE '%breaker_recover%' AND model=$1`, p.Name) {
		t.Fatal("恢复应落 breaker_recover 留痕")
	}
}

// waitForGovernanceRow 轮询等待异步留痕落库（persist/forget 都在 goroutine 里，
// 最宽 5s）。命名避开本包既有的 waitFor 轮询助手。
func waitForGovernanceRow(t *testing.T, pg *db.DB, query string, arg string) bool {
	t.Helper()
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		var n int
		if err := pg.QueryRow(query, arg).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return true
		}
	}
	return false
}
