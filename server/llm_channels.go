package server

// G-10 三通道 LLM 轮换——配置校验 + 通道级归因视图 + 熔断观测。
//
// 卡面分工（原样）：llmpool（有序成员链 + 同 Rank 轮换 + 失败分类 + 熔断
// Registry + DB 持久化）已在仓且运转，本文件不改其任何轮换/熔断逻辑，只在其上
// 加「配置与观测」：
//   ① ValidateLLMChannels：轮换池通道是否成池（≥2 且有 key）、单价是否配齐、
//     熔断窗口状态；只列问题不阻断启动/运行（校验是告警面，不是闸）。
//   ② 通道级归因视图：每通道 calls/tokens/缓存命中率/成本——命中率口径
//     SUM(cache_read)/SUM(input_tokens)，对标 Pojun 93% 实测口径（那是实测值
//     不是本系统承诺值；本系统只承诺「可度量、可对比」）。
//   ③ 熔断观测：熔断/恢复事件留痕（见 llmpool.go 的 persist/forget 接线）。
//
// 「冷却阶梯一致性」的结构性回答：阶梯是进程级单一来源（llmpool.backoff
// [1m,5m,30m] + llmretry 策略 override 作用于同一个共享 Registry）——所有通道
// 共用同一份阶梯，逐通道不一致在结构上不存在；接口如实报告生效值供人工核对。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
)

// ChannelHealth 是单通道的健康与用量摘要（供前端与 G-08 消费）。
type ChannelHealth struct {
	ProfileID    int64      `json:"profile_id"`
	ProfileName  string     `json:"profile_name"`
	Priority     int        `json:"priority"`
	PoolExclude  bool       `json:"pool_exclude"`
	IsDefault    bool       `json:"is_default"`
	HasKey       bool       `json:"has_key"`
	Fails        int        `json:"fails"`                // 当前连续失败（llm_profile_health.fails）
	Trips        int        `json:"trips"`                // 累计熔断（llm_profile_health.trips，G-08 消费）
	OpenUntil    *time.Time `json:"open_until,omitempty"` // 非空且在未来 = 熔断中
	Calls        int64      `json:"calls"`                // 窗口内调用数（llm_usage）
	InputTokens  int64      `json:"input_tokens"`
	OutputTokens int64      `json:"output_tokens"`
	CacheRead    int64      `json:"cache_read"`
	CacheWrite   int64      `json:"cache_write"`
	HitRate      float64    `json:"hit_rate"` // SUM(cache_read)/SUM(input_tokens)；input=0 → 0
	Cost         float64    `json:"cost"`     // 缺单价记 0（不猜价），名字进 issues
	HasPrice     bool       `json:"has_price"`
}

// ValidateLLMChannels 校验轮换池通道配置并产出通道健康/归因视图。
// 返回 (通道摘要, 不合格项清单, error)。窗口 days<=0 取 7 天。
//
// 与卡面骨架的一处如实差异：「是否都在健康表里有行」不作为不合格项——健康表
// 只在失败后才有行（Registry 语义：无行 = 干净态）。把没失败过的通道报成缺陷
// 是误报；这里检查的是「有行时窗口是否仍开着」（熔断中=当前不可用，列告警）。
func ValidateLLMChannels(d *db.DB, days int) ([]ChannelHealth, []string, error) {
	if d == nil {
		return nil, nil, fmt.Errorf("平台库未接线")
	}
	if days <= 0 {
		days = 7
	}
	profs, err := d.ListProfiles()
	if err != nil {
		return nil, nil, fmt.Errorf("读取 LLM 配置失败: %w", err)
	}
	healthRows, err := d.LLMHealthRows()
	if err != nil {
		return nil, nil, fmt.Errorf("读取通道健康失败: %w", err)
	}
	healthByID := map[int64]db.LLMHealth{}
	for _, h := range healthRows {
		healthByID[h.ProfileID] = h
	}
	usageRows, err := d.UsageByProfileWindowed(days)
	if err != nil {
		return nil, nil, fmt.Errorf("聚合通道用量失败: %w", err)
	}
	usageByName := map[string]db.ProfileUsage{}
	for _, u := range usageRows {
		usageByName[u.ProfileName] = u
	}
	prices, perr := d.ProfilePrices()
	if perr != nil {
		// PRICE-ERR-SIBLINGS-1：读价失败上抛，不把「价目表坏了」伪装成全通道缺价/0 成本。
		return nil, nil, fmt.Errorf("读取模型单价失败：%w", perr)
	}
	priceByName := map[string]db.ProfilePrice{}
	for _, p := range prices {
		priceByName[p.ProfileName] = p
	}

	channels := []ChannelHealth{}
	issues := []string{}
	now := time.Now()
	for _, p := range profs {
		// 只看轮换池成员（is_default 或非 pool_exclude——与 PoolProfiles 的
		// 入链条件同口径）；显式绑定专用通道不在轮换语义里。
		if !p.IsDefault && p.PoolExclude {
			continue
		}
		ch := ChannelHealth{
			ProfileID: p.ID, ProfileName: p.Name, Priority: p.Priority,
			PoolExclude: p.PoolExclude, IsDefault: p.IsDefault,
		}
		// key：PoolProfiles 的入链硬条件（无 key 的配置进不了池）。明文与密文列
		// 任一非空即算有 key（列表读法只带 hint/密文，不能用来判定）。
		if has, err := d.ProfileHasKey(p.ID); err == nil {
			ch.HasKey = has
		} else {
			ch.HasKey = p.APIKey != "" || p.APIKeyCipher != ""
		}
		if !ch.HasKey {
			issues = append(issues, fmt.Sprintf("通道 %q 未配置 API Key，进不了轮换池（PoolProfiles 只收带 key 的通道）", p.Name))
		}
		// 熔断状态：无行 = 干净态（Registry 语义，不算缺陷）。
		if h, ok := healthByID[p.ID]; ok {
			ch.Fails, ch.Trips = h.Fails, h.Trips
			if h.OpenUntil != nil {
				ch.OpenUntil = h.OpenUntil
				if h.OpenUntil.After(now) {
					issues = append(issues, fmt.Sprintf("通道 %q 熔断中（第 %d 次，冷却至 %s；错误: %s）",
						p.Name, h.Trips, h.OpenUntil.Format("15:04:05"), h.LastError))
				}
			}
		}
		// 用量与命中率（窗口内）。ProfileUsage 计数是 int，视图统一 int64。
		if u, ok := usageByName[p.Name]; ok {
			ch.Calls, ch.InputTokens, ch.OutputTokens, ch.CacheRead, ch.CacheWrite =
				int64(u.Calls), int64(u.InputTokens), int64(u.OutputTokens), int64(u.CacheReadTokens), int64(u.CacheWriteTokens)
			if ch.InputTokens > 0 {
				ch.HitRate = float64(ch.CacheRead) / float64(ch.InputTokens)
			}
		}
		// 单价与成本（按通道 profile_name 精确配价——通道级聚合行本身就是
		// profile_name 维度，不存在 lane 近似）。缺价：HasPrice=false、成本 0。
		if pr, ok := priceByName[p.Name]; ok {
			ch.HasPrice = true
			ch.Cost = db.ComputeCost(ch.InputTokens, ch.OutputTokens, ch.CacheRead, ch.CacheWrite, pr)
		} else {
			issues = append(issues, fmt.Sprintf("通道 %q 未配单价（llm_profile_prices）：成本记 0 并进 prices_missing，token 预算/归因会失真", p.Name))
		}
		channels = append(channels, ch)
	}
	// 池成员数：轮换池至少要 2 条可用通道，否则故障转移无从谈起。
	poolSize := 0
	for _, c := range channels {
		if c.HasKey {
			poolSize++
		}
	}
	if poolSize < 2 {
		issues = append(issues, fmt.Sprintf("轮换池可用通道 %d 条（<2）：单通道故障会直接中断调用，无法故障转移", poolSize))
	}
	// 链序与 poolChain 同口径：激活配置最先，其后 priority DESC / id ASC。
	sort.SliceStable(channels, func(i, j int) bool {
		if channels[i].IsDefault != channels[j].IsDefault {
			return channels[i].IsDefault
		}
		if channels[i].Priority != channels[j].Priority {
			return channels[i].Priority > channels[j].Priority
		}
		return channels[i].ProfileID < channels[j].ProfileID
	})
	return channels, issues, nil
}

// 熔断观测留痕（persist/forget 回调里异步调用）：通道熔断（breaker_trip，带失败
// 类别=last_error 原文与冷却截止）/恢复（breaker_recover）各记一条 governance
// 行——与既有 OnFailover/OnHardTrip 的留痕通道同一张表同一 worker 口径。与卡面
// 「记 activity」的差异如实说明：activity 表 exploration_id NOT NULL（活动天生
// 是探索图内的事件），熔断是 profile 级事件没有探索归属——用 llm_records 的
// governance 通道（先例：failover/硬熔断已在此留痕）。

// recordBreakerTrip 在熔断开闸时留痕。
func recordBreakerTrip(pg *db.DB, id int64, st llmpool.State) {
	name := profileName(pg, id)
	payload, _ := json.Marshal(map[string]any{
		"event":      "breaker_trip",
		"profile_id": id,
		"profile":    name,
		"trips":      st.Trips,
		"kind":       st.LastError, // 失败类别：沿用 Registry 记录的最近错误原文
		"open_until": st.OpenUntil.Format(time.RFC3339),
	})
	_ = pg.InsertLLMRecord(&db.LLMRecord{Worker: "governance", Model: name,
		Status: "error", Error: "通道熔断: " + st.LastError, RawResponse: string(payload)})
}

// recordBreakerRecover 在熔断/失败态回到干净态时留痕。
func recordBreakerRecover(pg *db.DB, id int64) {
	name := profileName(pg, id)
	payload, _ := json.Marshal(map[string]any{
		"event":      "breaker_recover",
		"profile_id": id,
		"profile":    name,
	})
	_ = pg.InsertLLMRecord(&db.LLMRecord{Worker: "governance", Model: name,
		Status: "ok", RawResponse: string(payload)})
}

// profileName 容错取通道名（取不到时回退 "#id"——留痕不因配置已删而失败）。
func profileName(pg *db.DB, id int64) string {
	if p, err := pg.ProfileByID(id); err == nil && p != nil {
		return p.Name
	}
	return "#" + strconv.FormatInt(id, 10)
}

// pgLLMChannels 是 GET /api/llm/channels：通道校验 + 归因视图 + 生效熔断策略。
func (s *Server) pgLLMChannels(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	days := 0
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 365 {
			days = n
		}
	}
	channels, issues, err := ValidateLLMChannels(pg, days)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 冷却阶梯的生效值：进程级单一来源（共享 Registry + llmretry 策略 override），
	// 逐通道一致性是结构保证；这里如实报告供人工核对（0 = 内置默认）。
	pol := s.retryPolicy()
	writeJSON(w, http.StatusOK, map[string]any{
		"channels":       channels,
		"issues":         issues,
		"days":           days,
		"soft_trip":      pol.Breaker.Attempts,   // 0 = llmpool 默认 3 次
		"cooldown_ms":    pol.Breaker.IntervalMS, // 0 = 内置 [1m,5m,30m] 阶梯
		"ladder_default": []int{60, 300, 1800},   // llmpool.backoff 秒
	})
}
