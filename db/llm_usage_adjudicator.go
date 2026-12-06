package db

// K-07（模型判官 token 单独计量）：审批/裁决类 LLM 调用的按天只读聚合。
//
// 归属口径（卡面钉死）：判官调用在 llm_usage 账本里以 worker='adjudicator' 独立
// lane 落账（写入点在 server 侧：auditor gate 裁决调用挂 llmrec.WithWorker；
// D-11-W3 Adjudicator 客户端同 lane）。本文件**只读** llm_usage——不新增表、
// 不改字段语义、不存任何 prompt/响应内容（llm_usage 本来就不存内容）。
// 五项 = 调用次数（行数）/输入/输出/缓存读/缓存写，与普通 worker/planner 分账。

import (
	"sort"
	"time"
)

// AdjudicatorDay 是一天内模型判官调用的五项累计。
type AdjudicatorDay struct {
	Day          string `json:"day"` // YYYY-MM-DD（UTC）
	Calls        int    `json:"calls"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CacheRead    int64  `json:"cache_read"`
	CacheWrite   int64  `json:"cache_write"`
}

// AdjudicatorDailyStats 返回近 days 天（含今天，UTC 逐日）模型判官五项累计，
// 零填充——没有调用的天也成行（柱图 30 根柱子与接口数据一一对应的验收前提）。
// 窗口与填充范围精确对齐（窗口起点 = UTC 今日零点往回 days-1 天），所以逐日
// 求和与窗口内库内 SUM 一致，不会出现"窗口兜住但序列丢行"的口径缝。
func (d *DB) AdjudicatorDailyStats(days int) ([]*AdjudicatorDay, error) {
	if days <= 0 {
		days = 30
	}
	if days > 90 {
		days = 90
	}
	rows, err := d.Query(`
SELECT to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day, COUNT(*),
       COALESCE(SUM(input_tokens),0)::bigint, COALESCE(SUM(output_tokens),0)::bigint,
       COALESCE(SUM(cache_read),0)::bigint, COALESCE(SUM(cache_write),0)::bigint
FROM llm_usage
WHERE worker = 'adjudicator'
  AND ts >= date_trunc('day', now() AT TIME ZONE 'UTC') - ($1::int - 1) * interval '1 day'
GROUP BY day`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// 零填充骨架：今天（UTC）往回逐日建行。
	byDay := make(map[string]*AdjudicatorDay, days)
	for i := 0; i < days; i++ {
		day := time.Now().UTC().AddDate(0, 0, -i).Format("2006-01-02")
		byDay[day] = &AdjudicatorDay{Day: day}
	}
	for rows.Next() {
		var day string
		var ad AdjudicatorDay
		if err := rows.Scan(&day, &ad.Calls, &ad.InputTokens, &ad.OutputTokens, &ad.CacheRead, &ad.CacheWrite); err != nil {
			return nil, err
		}
		if slot, ok := byDay[day]; ok {
			*slot = ad
			slot.Day = day
		}
		// 窗口精确对齐后不可能出现骨架外的 day（防御式忽略而非报错）。
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*AdjudicatorDay, 0, len(byDay))
	for _, ad := range byDay {
		out = append(out, ad)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Day < out[j].Day })
	return out, nil
}
