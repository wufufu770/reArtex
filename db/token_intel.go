package db

// J-06（0.15.224）Token Intelligence 的两个只读聚合访问器。
//
// 纪律（卡面口径）：本卡只做「读 + 可视化」，不碰 llm_usage 写入路径、不另造
// 预算口径。这里的查询全部只读：
//   - UsageByModelTop：全局按模型聚合（TokenByModel 是单任务口径，这里是全史），
//     成本按 llm_profile_prices 单价×token（无单价按 0 计、不猜价，priceOf 同源
//     口径；缺价模型进 prices_missing）；
//   - UsageByTaskTop：按任务 Top-N（llm_usage.task_id TEXT join tasks.id::text，
//     只列有用量有名字的任务；成本列按任务不可拆——置 0 不猜，token 为主）。
//
// 归档账本不进这两条：验收锚是「页面数字与 SELECT SUM(...) FROM llm_usage 直接
// 一致」，热表直读才是同口径（UsageByProfile 的归档合并是仪表盘卡片的全史口径，
// 两者并存各有锚，登记为解释性决策）。

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// TokenIntelRow 是按模型 / 按任务聚合的一行（两种归因共用同一形状）。
// 知识缓存命中面（G-04 落地字段）由文件尾的 KnowledgeCacheTotals 直读——
// ListKnowledgeCacheStats 的列名无别名（count/coalesce），不适合 JSON 消费。
type TokenIntelRow struct {
	Key              string  `json:"key"`   // 模型名 或 任务 ID（字符串）
	Label            string  `json:"label"` // 任务名（按模型聚合时 = Key）
	Calls            int64   `json:"calls"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	Cost             float64 `json:"cost"`
}

// TokenIntelResult 是一条归因聚合的返回：行集 + 缺价模型清单（成本按 0 计）。
type TokenIntelResult struct {
	Rows          []TokenIntelRow `json:"rows"`
	PricesMissing []string        `json:"prices_missing"`
}

// tokenIntelCosts 读单价表并按行配价（无单价 0 计；缺价模型记入 missing）。
// PRICE-ERR-SIBLINGS-1：读价失败上抛，绝不返回全 0 成本与空 prices_missing。
func (d *DB) tokenIntelCosts(rows []TokenIntelRow, keyedByModel bool) ([]string, error) {
	prices, err := d.ProfilePrices()
	if err != nil {
		return nil, fmt.Errorf("读取模型单价失败（不降级为 0 成本）: %w", err)
	}
	byName := map[string]ProfilePrice{}
	for _, p := range prices {
		byName[p.ProfileName] = p
	}
	missing := []string{}
	seen := map[string]bool{}
	for i := range rows {
		model := rows[i].Key // 按模型聚合时 Key 就是模型名
		if !keyedByModel {
			// 按任务聚合行没有模型维度——成本按该任务不可拆，置 0（不猜）。
			// 任务的模型拆分在 TokenByModel（单任务口径），归因表成本列只对
			// 「按模型」档给数；按任务档显示 token 为主、成本列恒 0。
			continue
		}
		p, ok := byName[model]
		if !ok {
			if !seen[model] {
				seen[model] = true
				missing = append(missing, model)
			}
			continue
		}
		rows[i].Cost = float64(rows[i].InputTokens)/1e6*p.PerMInput +
			float64(rows[i].OutputTokens)/1e6*p.PerMOutput +
			float64(rows[i].CacheReadTokens)/1e6*p.PerMCacheRead
	}
	return missing, nil
}

// UsageByModelTop 全史按模型聚合（input 降序，Top-N；limit<=0 默认 10）。
func (d *DB) UsageByModelTop(limit int) (TokenIntelResult, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.Query(`
SELECT COALESCE(model,'') AS model, COUNT(*) AS calls,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
GROUP BY model
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC
LIMIT $1`, limit)
	if err != nil {
		return TokenIntelResult{}, err
	}
	defer rows.Close()
	out := TokenIntelResult{Rows: []TokenIntelRow{}}
	for rows.Next() {
		var r TokenIntelRow
		if err := rows.Scan(&r.Key, &r.Calls, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheWriteTokens); err != nil {
			return TokenIntelResult{}, err
		}
		r.Label = r.Key
		out.Rows = append(out.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return TokenIntelResult{}, err
	}
	missing, err := d.tokenIntelCosts(out.Rows, true)
	if err != nil {
		return TokenIntelResult{}, err
	}
	out.PricesMissing = missing
	return out, nil
}

// UsageByTaskTop 全史按任务聚合（input 降序，Top-N；limit<=0 默认 10）。
// 只统计 task_id 非空的行（会话行无归属，与 TotalTokensForTask 口径一致）。
func (d *DB) UsageByTaskTop(limit int) (TokenIntelResult, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.Query(`
SELECT COALESCE(u.task_id,'') AS task_id, COALESCE(NULLIF(t.name,''), '任务 ' || u.task_id) AS label,
       COUNT(*) AS calls,
       COALESCE(SUM(u.input_tokens),0), COALESCE(SUM(u.output_tokens),0),
       COALESCE(SUM(u.cache_read),0), COALESCE(SUM(u.cache_write),0)
FROM llm_usage u
LEFT JOIN tasks t ON t.id::text = u.task_id AND t.deleted_at IS NULL
WHERE COALESCE(u.task_id,'') <> ''
GROUP BY u.task_id, t.name
ORDER BY SUM(u.input_tokens) + SUM(u.output_tokens) DESC
LIMIT $1`, limit)
	if err != nil {
		return TokenIntelResult{}, err
	}
	defer rows.Close()
	out := TokenIntelResult{Rows: []TokenIntelRow{}}
	for rows.Next() {
		var r TokenIntelRow
		if err := rows.Scan(&r.Key, &r.Label, &r.Calls, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheWriteTokens); err != nil {
			return TokenIntelResult{}, err
		}
		out.Rows = append(out.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return TokenIntelResult{}, err
	}
	// 按任务档不计价（见 tokenIntelCosts 注释），无需读单价表。
	return out, nil
}

// KnowledgeCacheTotals 是 G-04 知识缓存的命中总面（落地字段 hit_count 直读，非估算）。
type KnowledgeCacheTotals struct {
	Entries int64 `json:"entries"` // 当前未过期条目数
	Hits    int64 `json:"hits"`    // 累计命中次数（hit_count 求和）
}

// KnowledgeCacheTotals 读知识缓存命中总量。表未建（G-04 惰性 DDL 的部署）按零值
// 返回（42P01 容忍，同 isUndefinedTableErr 口径）。G-03 工具 schema 指纹缓存无
// 落地表——页面显示「未启用」，不编造数字（卡面验收口径）。
func (d *DB) KnowledgeCacheTotals() (KnowledgeCacheTotals, error) {
	var s KnowledgeCacheTotals
	err := d.QueryRow(`
SELECT count(*) FILTER (WHERE expires_at > now()), COALESCE(SUM(hit_count),0)
FROM knowledge_cache`).Scan(&s.Entries, &s.Hits)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
			return KnowledgeCacheTotals{}, nil
		}
		return KnowledgeCacheTotals{}, err
	}
	return s, nil
}
