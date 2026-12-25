package db

// 1A 前缀净成本账本（纯观测旁写，不放宽任何门控）。
//
// 与 llm_usage 一一对应：llmrec 在每次主记账旁写一条 llm_prefix_usage，字段只取自
// 已有 recorder 元数据。断点布局 hash / 前缀指纹 / 事件计数 / 失效原因码采用稳定
// 采集口径（未采集 = 空串 / 0 / PrefixInvalidationUnobserved），不做猜测性归因。
// 本层只提供插入原语与只读聚合，不参与任何请求判定、预算或配额计算。

import (
	_ "embed"
	"fmt"
	"sort"
	"sync"
)

//go:embed schema_prefix_usage.sql
var prefixUsageSchemaSQL string

var prefixUsageSchemaReady sync.Map

// PrefixInvalidationUnobserved 是「没有确定性失效信号」的稳定原因码。
// 后续接入真实观测信号时再用明确原因码替换，不靠推测填充。
const PrefixInvalidationUnobserved = "unobserved"

// EnsurePrefixUsageSchema 建前缀净成本账本（幂等）。
func (d *DB) EnsurePrefixUsageSchema() error {
	if _, ok := prefixUsageSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(prefixUsageSchemaSQL); err != nil {
		return fmt.Errorf("应用前缀净成本 schema 失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	prefixUsageSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// PrefixUsage 是一次 LLM 调用的前缀观测旁写行。
type PrefixUsage struct {
	TaskID             string
	ExplorationID      int64
	SessionID          string
	AgentKey           string
	Model              string
	Profile            string
	BreakpointHash     string
	PrefixFingerprint  string
	CacheRead          int
	CacheWrite         int
	InputTokens        int
	OutputTokens       int
	MicroClear         int
	Compaction         int
	Handoff            int
	InvalidationReason string
}

// InsertPrefixUsage 追加一条前缀观测旁写行。best-effort：调用方记日志后继续，
// 绝不影响主记账或请求判定。
func (d *DB) InsertPrefixUsage(u *PrefixUsage) error {
	if err := d.EnsurePrefixUsageSchema(); err != nil {
		return err
	}
	var expID any
	if u.ExplorationID > 0 {
		expID = u.ExplorationID
	}
	reason := u.InvalidationReason
	if reason == "" {
		reason = PrefixInvalidationUnobserved
	}
	_, err := d.Exec(`
INSERT INTO llm_prefix_usage(task_id, exploration_id, session_id, agent_key, model, profile,
    breakpoint_hash, prefix_fingerprint, cache_read, cache_write, input_tokens, output_tokens,
    micro_clear, compaction, handoff, invalidation_reason)
VALUES (NULLIF($1,''),$2,NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),
    $7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		u.TaskID, expID, u.SessionID, u.AgentKey, u.Model, u.Profile,
		u.BreakpointHash, u.PrefixFingerprint,
		u.CacheRead, u.CacheWrite, u.InputTokens, u.OutputTokens,
		u.MicroClear, u.Compaction, u.Handoff, reason)
	return err
}

// PrefixCostBucket 是分 lane / 分模型的前缀净成本观测桶。
type PrefixCostBucket struct {
	Key             string  `json:"key"`
	Kind            string  `json:"kind"` // "lane" | "model"
	Calls           int64   `json:"calls"`
	InputTokens     int64   `json:"input_tokens"`
	CacheRead       int64   `json:"cache_read"`
	CacheWrite      int64   `json:"cache_write"`
	CacheWriteCost  float64 `json:"cache_write_cost"`
	TotalInputCost  float64 `json:"total_input_cost"`
	CacheWriteRatio float64 `json:"cache_write_ratio"` // cache_write_cost / total_input_cost
}

// PrefixCostBreakdownResult 是窗口内前缀净成本账本的只读汇总。
type PrefixCostBreakdownResult struct {
	Days            int                `json:"days"`
	Calls           int64              `json:"calls"`
	InputTokens     int64              `json:"input_tokens"`
	CacheRead       int64              `json:"cache_read"`
	CacheWrite      int64              `json:"cache_write"`
	CacheWriteCost  float64            `json:"cache_write_cost"`
	TotalInputCost  float64            `json:"total_input_cost"`
	CacheWriteRatio float64            `json:"cache_write_ratio"` // cache_write / total_input_cost
	ByLane          []PrefixCostBucket `json:"by_lane"`
	ByModel         []PrefixCostBucket `json:"by_model"`
	PricesMissing   []string           `json:"prices_missing"`
}

// PrefixCostBreakdown 只读聚合 llm_prefix_usage（days<=0 = 全史），给出
// cache_write / total_input_cost 及分 lane / 分模型分布。
// 计价沿用 llm_profile_prices 的 model 命中优先 → profile 兜底键序与 ComputeCost
// 公式；缺价显式记入 prices_missing、成本按 0 计，不猜价。
func (d *DB) PrefixCostBreakdown(days int) (*PrefixCostBreakdownResult, error) {
	if err := d.EnsurePrefixUsageSchema(); err != nil {
		return nil, err
	}
	window := ""
	if days > 0 {
		window = fmt.Sprintf(" WHERE ts >= now() - (%d * interval '1 day')", days)
	}
	rows, err := d.Query(`
SELECT COALESCE(NULLIF(agent_key,''),'(unknown)'), COALESCE(NULLIF(model,''),'(unknown)'),
       COALESCE(NULLIF(profile,''),'(unknown)'), COUNT(*),
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_prefix_usage` + window + `
GROUP BY 1,2,3 ORDER BY 1,2,3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type usageRow struct {
		lane, model, profile      string
		calls, input, read, write int64
	}
	slices := []usageRow{}
	for rows.Next() {
		var s usageRow
		if err := rows.Scan(&s.lane, &s.model, &s.profile, &s.calls, &s.input, &s.read, &s.write); err != nil {
			return nil, err
		}
		slices = append(slices, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prices, err := d.ProfilePrices()
	if err != nil {
		return nil, fmt.Errorf("读取模型单价失败（不降级为 0 成本）: %w", err)
	}
	byName := map[string]ProfilePrice{}
	for _, p := range prices {
		byName[p.ProfileName] = p
	}
	res := &PrefixCostBreakdownResult{Days: days, ByLane: []PrefixCostBucket{}, ByModel: []PrefixCostBucket{}}
	seen := map[string]bool{}
	lanes := map[string]*PrefixCostBucket{}
	models := map[string]*PrefixCostBucket{}
	add := func(buckets map[string]*PrefixCostBucket, key, kind string, s usageRow, writeCost, inputCost float64) {
		b := buckets[key]
		if b == nil {
			b = &PrefixCostBucket{Key: key, Kind: kind}
			buckets[key] = b
		}
		b.Calls += s.calls
		b.InputTokens += s.input
		b.CacheRead += s.read
		b.CacheWrite += s.write
		b.CacheWriteCost += writeCost
		b.TotalInputCost += inputCost
	}
	for _, s := range slices {
		modelKey := s.model
		if modelKey == "(unknown)" {
			modelKey = ""
		}
		profileKey := s.profile
		if profileKey == "(unknown)" {
			profileKey = ""
		}
		p, ok := resolvePrice(byName, modelKey, profileKey, &res.PricesMissing, seen)
		writeCost, inputCost := 0.0, 0.0
		if ok {
			// 输入侧成本（非缓存输入 + cache_read + cache_write），不含 output。
			inputCost = ComputeCost(s.input, 0, s.read, s.write, p)
			writeCost = float64(s.write) / 1e6 * p.PerMCacheWrite
		}
		res.Calls += s.calls
		res.InputTokens += s.input
		res.CacheRead += s.read
		res.CacheWrite += s.write
		res.CacheWriteCost += writeCost
		res.TotalInputCost += inputCost
		add(lanes, s.lane, "lane", s, writeCost, inputCost)
		add(models, s.model, "model", s, writeCost, inputCost)
	}
	finish := func(buckets map[string]*PrefixCostBucket) []PrefixCostBucket {
		keys := make([]string, 0, len(buckets))
		for k := range buckets {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]PrefixCostBucket, 0, len(keys))
		for _, k := range keys {
			b := buckets[k]
			if b.TotalInputCost > 0 {
				b.CacheWriteRatio = b.CacheWriteCost / b.TotalInputCost
			}
			out = append(out, *b)
		}
		return out
	}
	res.ByLane = finish(lanes)
	res.ByModel = finish(models)
	if res.TotalInputCost > 0 {
		res.CacheWriteRatio = res.CacheWriteCost / res.TotalInputCost
	}
	return res, nil
}
