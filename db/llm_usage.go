package db

import (
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
)

// LLMUsage is one lightweight LLM-call metering row — the always-on usage ledger,
// distinct from llm_records (which stores full request/response bodies and is a
// gated debug feature). One row per completion call, written on both success and
// error, so token accounting is complete even for interrupted/failed runs. Carries
// only the dimensions needed to slice token spend (model / profile / task / agent),
// never any prompt or response content.
type LLMUsage struct {
	TaskID        string `json:"task_id"`        // task registry id (matches llm_records.task_id)
	ExplorationID int64  `json:"exploration_id"` // exploration id parsed from the session (0 = unknown/non-task)
	Worker        string `json:"worker"`         // agent lane: worker / planner / mainagent / goals / sidequestion（旁路问询，I-07）
	Model         string `json:"model"`
	ProfileName   string `json:"profile_name"`
	LatencyMs     int    `json:"latency_ms"`
	InputTokens   int    `json:"input_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	CacheRead     int    `json:"cache_read"`
	CacheWrite    int    `json:"cache_write"`
	Status        string `json:"status"` // ok | error
}

const llmUsageSchema = `
CREATE TABLE IF NOT EXISTS llm_usage (
    id             BIGSERIAL PRIMARY KEY,
    ts             TIMESTAMPTZ NOT NULL DEFAULT now(),
    task_id        TEXT,
    exploration_id BIGINT,
    worker         TEXT,
    model          TEXT,
    profile_name   TEXT,
    latency_ms     INTEGER,
    input_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_read     INTEGER NOT NULL DEFAULT 0,
    cache_write    INTEGER NOT NULL DEFAULT 0,
    status         TEXT
);
CREATE INDEX IF NOT EXISTS idx_llm_usage_task  ON llm_usage(task_id);
CREATE INDEX IF NOT EXISTS idx_llm_usage_model ON llm_usage(task_id, model);
CREATE INDEX IF NOT EXISTS idx_llm_usage_exp   ON llm_usage(exploration_id);
-- CARD-03：窗口统计/按 worker/profile 读放大治理；去 COALESCE 后上述与下列
-- 索引均可被规划器命中，审计链表不受影响。
CREATE INDEX IF NOT EXISTS idx_llm_usage_ts       ON llm_usage(ts);
CREATE INDEX IF NOT EXISTS idx_llm_usage_task_ts  ON llm_usage(task_id, ts);
CREATE INDEX IF NOT EXISTS idx_llm_usage_prof_ts  ON llm_usage(profile_name, ts);
CREATE INDEX IF NOT EXISTS idx_llm_usage_work_ts  ON llm_usage(worker, ts);
`

// llmUsageSchemaReady 记录某个连接池已经应用过 llm_usage 的 DDL。
//
// 与 db/commands.go 的 llmRecordsSchemaReady 同理（键 = 连接池指针）。
var llmUsageSchemaReady sync.Map

// EnsureLLMUsageTable creates the llm_usage metering table if it does not exist.
func (d *DB) EnsureLLMUsageTable() error {
	if _, ok := llmUsageSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(llmUsageSchema); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	llmUsageSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// InsertLLMUsage appends one metering row. Best-effort: callers log and continue on
// error (a lost metering row must never break the LLM call).
func (d *DB) InsertLLMUsage(u *LLMUsage) error {
	var expID any
	if u.ExplorationID > 0 {
		expID = u.ExplorationID
	}
	_, err := d.Exec(`
INSERT INTO llm_usage(task_id, exploration_id, worker, model, profile_name, latency_ms, input_tokens, output_tokens, cache_read, cache_write, status)
VALUES (NULLIF($1,''),$2,NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),$6,$7,$8,$9,$10,$11)`,
		u.TaskID, expID, u.Worker, u.Model, u.ProfileName,
		u.LatencyMs, u.InputTokens, u.OutputTokens, u.CacheRead, u.CacheWrite, u.Status)
	return err
}

// TokenByModel aggregates a task's LLM token usage grouped by model, most-used
// first, from the always-on llm_usage ledger. taskID is the task registry id.
// Accurate even with per-agent model bindings, pool rotation/failover, and
// interrupted runs, since every call (success or error) is metered.
//
// 返回的是**分列**的求和，不是「总量」。口径：任务的 token 总量 = input_tokens +
// output_tokens —— 缓存**已经**折在 input_tokens 里（llmrec 落库的是 SDK 规范化
// 后的 llm.Usage，其 InputTokens 已含缓存），把 cache_read / cache_write 再加一遍
// 会把缓存前缀算两遍。要总量请用 TotalTokensForTask，不要自己把四列相加。
func (d *DB) TokenByModel(taskID string) ([]ModelTokenStat, error) {
	rows, err := d.Query(`
SELECT COALESCE(NULLIF(model,''),'(unknown)') AS model, COUNT(*) AS calls,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
WHERE task_id = $1
GROUP BY model
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC, model`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelTokenStat{}
	for rows.Next() {
		var m ModelTokenStat
		if err := rows.Scan(&m.Model, &m.Calls, &m.InputTokens, &m.OutputTokens,
			&m.CacheReadTokens, &m.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// TotalTokensForTask returns the metered token total of a task.
//
// 口径：总量 = input_tokens + output_tokens。缓存**不再**另加 —— llmrec 落库的是
// SDK 规范化后的 llm.Usage，其 InputTokens 已经含缓存（norma 的 Anthropic 路径把
// cache_read + cache_write 折进 InputTokens；OpenAI 的 prompt_tokens 本就含
// cached_tokens），平台自己的 dashboard 也把它标成「含缓存」。四列相加会把缓存
// 前缀算两遍。
func (d *DB) TotalTokensForTask(taskID string) (int64, error) {
	var total int64
	err := d.QueryRow(`
SELECT COALESCE(SUM(input_tokens),0) + COALESCE(SUM(output_tokens),0)
FROM llm_usage
WHERE task_id = $1`, taskID).Scan(&total)
	if err != nil {
		return 0, err
	}
	return total, nil
}

// CountOrphanLLMUsage counts metered rows that belong to neither a task nor an
// exploration. Today these are platform-chat calls: llmrec.WithTaskID is injected
// only on the task runtime and the side-question path, so a plain conversation
// produces usage no task can claim. Exposing the count keeps missing attribution
// measurable instead of silently unbilled.
func (d *DB) CountOrphanLLMUsage() (int64, error) {
	var n int64
	err := d.QueryRow(`
SELECT count(*) FROM llm_usage
WHERE COALESCE(task_id,'') = '' AND COALESCE(exploration_id,0) = 0`).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// IntentUsageSince 汇总一条意图时间窗内的 llm_usage（H-05 执行层读数，0.15.201）。
// 口径与 TotalTokensForTask 一致：总量 = input + output（缓存已含在 input，不
// 重复加）；turns = 记账行数 ≈ 模型调用轮数（带工具的轮 1 行）。
//
// 近似口径登记：llm_usage 无 intent_id 列（卡面「需核实」的核实结论），意图
// 窗口 = exploration_id + 窗口起点之后——同任务并发 worker 的意图互相计入
// 对方窗口（llm_usage.worker 记的是角色 "worker" 不是实例名，按 worker 过滤
// 区分不开）；意图 pause→resume 后 claimed_at 刷新，暂停前用量不计入本轮
// 窗口（少计，不误冻——软预算偏松比偏紧安全）。
func (d *DB) IntentUsageSince(explorationID int64, since time.Time) (int64, int, error) {
	var total int64
	var turns int
	err := d.QueryRow(`
SELECT COALESCE(SUM(input_tokens),0) + COALESCE(SUM(output_tokens),0), COUNT(*)
FROM llm_usage
WHERE exploration_id = $1 AND ts >= $2`, explorationID, since).Scan(&total, &turns)
	if err != nil {
		return 0, 0, err
	}
	return total, turns, nil
}

// ProfileUsage aggregates the whole ledger's token spend for one LLM profile
// (global, all tasks). Powers the dashboard's per-profile token card (new source).
type ProfileUsage struct {
	ProfileName      string `json:"profile_name"`
	Calls            int    `json:"calls"`
	Tasks            int    `json:"tasks"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
}

// UsageByProfile returns global token spend grouped by profile name, most-used
// first. profile_name may be empty for calls made on env/non-persisted configs.
func (d *DB) UsageByProfile() ([]ProfileUsage, error) {
	rows, err := d.Query(`
SELECT COALESCE(profile_name,'') AS profile_name, COUNT(*) AS calls,
       COUNT(DISTINCT task_id) AS tasks,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
GROUP BY profile_name
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProfileUsage{}
	for rows.Next() {
		var p ProfileUsage
		if err := rows.Scan(&p.ProfileName, &p.Calls, &p.Tasks,
			&p.InputTokens, &p.OutputTokens, &p.CacheReadTokens, &p.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	archived, err := d.archivedTaskAggregates()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]ProfileUsage, len(out))
	for _, current := range out {
		byName[current.ProfileName] = current
	}
	for _, aggregate := range archived {
		for _, cold := range aggregate.TokenProfiles {
			current := byName[cold.ProfileName]
			current.ProfileName = cold.ProfileName
			current.Calls += cold.Calls
			current.Tasks += cold.Tasks
			current.InputTokens += cold.InputTokens
			current.OutputTokens += cold.OutputTokens
			current.CacheReadTokens += cold.CacheReadTokens
			current.CacheWriteTokens += cold.CacheWriteTokens
			byName[cold.ProfileName] = current
		}
	}
	out = out[:0]
	for _, current := range byName {
		out = append(out, current)
	}
	sort.Slice(out, func(i, j int) bool {
		left := out[i].InputTokens + out[i].OutputTokens
		right := out[j].InputTokens + out[j].OutputTokens
		if left != right {
			return left > right
		}
		return out[i].ProfileName < out[j].ProfileName
	})
	return out, nil
}

// UsageByProfileWindowed is the G-10 channel-view query: UsageByProfile's
// aggregation over a time window (ts >= now() - days days; days<=0 = all
// history). Unlike UsageByProfile it skips the archived-ledger merge (cold
// rows carry no ts) and the dashboard's global ordering — the channel view
// needs recent-window numbers keyed by name, not all-time totals.
func (d *DB) UsageByProfileWindowed(days int) ([]ProfileUsage, error) {
	window := ""
	if days > 0 {
		window = fmt.Sprintf(" WHERE ts >= now() - (%d * interval '1 day')", days)
	}
	rows, err := d.Query(`
SELECT COALESCE(profile_name,'') AS profile_name, COUNT(*) AS calls,
       COUNT(DISTINCT task_id) AS tasks,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage` + window + `
GROUP BY profile_name
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProfileUsage{}
	for rows.Next() {
		var p ProfileUsage
		if err := rows.Scan(&p.ProfileName, &p.Calls, &p.Tasks,
			&p.InputTokens, &p.OutputTokens, &p.CacheReadTokens, &p.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProfileDayUsage is one (profile, UTC calendar day) token bucket for the daily
// chart. Unlike the activity-based chart, ts is the real call time, so this is
// actual per-day consumption rather than tokens bucketed by task creation date.
type ProfileDayUsage struct {
	ProfileName     string `json:"profile_name"`
	Date            string `json:"date"` // YYYY-MM-DD (UTC)
	InputTokens     int    `json:"input_tokens"`
	OutputTokens    int    `json:"output_tokens"`
	CacheReadTokens int    `json:"cache_read_tokens"`
}

// UsageDaily returns per-(profile, day) token buckets for the past `days` days
// (default 365 when days<=0), so the dashboard can slice by profile + range.
func (d *DB) UsageDaily(days int) ([]ProfileDayUsage, error) {
	if days <= 0 {
		days = 365
	}
	rows, err := d.Query(`
SELECT COALESCE(profile_name,'') AS profile_name,
       to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_read),0)
FROM llm_usage
WHERE ts >= now() - ($1 * interval '1 day')
GROUP BY profile_name, day
ORDER BY day`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProfileDayUsage{}
	for rows.Next() {
		var p ProfileDayUsage
		if err := rows.Scan(&p.ProfileName, &p.Date, &p.InputTokens, &p.OutputTokens, &p.CacheReadTokens); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	archived, err := d.archivedTaskAggregates()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	byKey := make(map[string]ProfileDayUsage, len(out))
	for _, current := range out {
		byKey[current.ProfileName+"\x00"+current.Date] = current
	}
	for _, aggregate := range archived {
		for _, cold := range aggregate.TokenDaily {
			if cold.Date < cutoff {
				continue
			}
			key := cold.ProfileName + "\x00" + cold.Date
			current := byKey[key]
			current.ProfileName = cold.ProfileName
			current.Date = cold.Date
			current.InputTokens += cold.InputTokens
			current.OutputTokens += cold.OutputTokens
			current.CacheReadTokens += cold.CacheReadTokens
			byKey[key] = current
		}
	}
	out = out[:0]
	for _, current := range byKey {
		out = append(out, current)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].ProfileName < out[j].ProfileName
	})
	return out, nil
}

// JudgeDayUsage is one UTC-day token bucket for the intercept fallback judge,
// for the config page's recent-spend sparkline.
type JudgeDayUsage struct {
	Date         string `json:"date"` // YYYY-MM-DD (UTC)
	Calls        int    `json:"calls"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
}

// JudgeUsage is the cumulative token spend of the intercept fallback judge
// (worker='judge' rows in the always-on ledger), plus a recent daily series.
type JudgeUsage struct {
	Calls            int             `json:"calls"`
	InputTokens      int             `json:"input_tokens"`
	OutputTokens     int             `json:"output_tokens"`
	CacheReadTokens  int             `json:"cache_read_tokens"`
	CacheWriteTokens int             `json:"cache_write_tokens"`
	Daily            []JudgeDayUsage `json:"daily"`
}

// JudgeUsageStats returns the fallback judge's all-time token totals and a
// per-day series over the past `days` days (default 30). Sourced from the
// always-on llm_usage ledger, so it is accurate across pool rotation and
// interrupted/failed judge calls. days only bounds the daily series; totals are
// all-time.
func (d *DB) JudgeUsageStats(days int) (JudgeUsage, error) {
	if days <= 0 {
		days = 30
	}
	var u JudgeUsage
	err := d.QueryRow(`
SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
WHERE worker = 'judge'`).Scan(&u.Calls, &u.InputTokens, &u.OutputTokens,
		&u.CacheReadTokens, &u.CacheWriteTokens)
	if err != nil {
		return JudgeUsage{}, err
	}
	rows, err := d.Query(`
SELECT to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day,
       COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
FROM llm_usage
WHERE worker = 'judge' AND ts >= now() - ($1 * interval '1 day')
GROUP BY day
ORDER BY day`, days)
	if err != nil {
		return JudgeUsage{}, err
	}
	defer rows.Close()
	u.Daily = []JudgeDayUsage{}
	for rows.Next() {
		var day JudgeDayUsage
		if err := rows.Scan(&day.Date, &day.Calls, &day.InputTokens, &day.OutputTokens); err != nil {
			return JudgeUsage{}, err
		}
		u.Daily = append(u.Daily, day)
	}
	if err := rows.Err(); err != nil {
		return JudgeUsage{}, err
	}
	return u, nil
}

// ParseExpID turns the exploration-id segment parsed from a session string into an
// int64 (0 when empty/non-numeric, e.g. chat sessions keyed by conversation id).
func ParseExpID(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ── G-01 派生度量（0.15.186）：缓存命中率 + 读共享度，只读 llm_usage 不新增
// 埋点。口径同全局既有口径：input_tokens 已含缓存（cache_read/write 是其子
// 集），命中率 = cache_read / input_tokens；读共享 = cache_read>0 的调用占比
// ——命中率衡量省了多少 token，共享率衡量缓存覆盖了多少次调用。
// 供 G-06 归因扩展与 G-08 顾问消费。

// CacheShareStat 是一档范围的缓存命中/读共享统计。
type CacheShareStat struct {
	Scope       string  `json:"scope"` // "task" | "profile" | "global"
	Key         string  `json:"key"`   // task_id / profile_name / ""
	Calls       int64   `json:"calls"`
	InputTokens int64   `json:"input_tokens"`
	CacheRead   int64   `json:"cache_read"`
	HitRate     float64 `json:"cache_hit_rate"`
	SharedReads int64   `json:"shared_read_calls"`
	SharedRatio float64 `json:"shared_read_ratio"`
}

func (s *CacheShareStat) finalize() {
	if s.InputTokens > 0 {
		s.HitRate = float64(s.CacheRead) / float64(s.InputTokens)
	}
	if s.Calls > 0 {
		s.SharedRatio = float64(s.SharedReads) / float64(s.Calls)
	}
}

const cacheShareSelect = `COUNT(*),
	COALESCE(SUM(input_tokens),0), COALESCE(SUM(cache_read),0),
	COUNT(*) FILTER (WHERE cache_read > 0)`

// CacheShareByTask 按任务档（llm_usage.task_id 是字符串；空任务行不参与——
// 空 key 的「任务」没有业务语义）。
func (d *DB) CacheShareByTask(taskID string) (*CacheShareStat, error) {
	s := &CacheShareStat{Scope: "task", Key: taskID}
	err := d.QueryRow(`SELECT `+cacheShareSelect+` FROM llm_usage WHERE task_id = $1`, taskID).
		Scan(&s.Calls, &s.InputTokens, &s.CacheRead, &s.SharedReads)
	if err != nil {
		return nil, fmt.Errorf("缓存共享统计失败: %w", err)
	}
	s.finalize()
	return s, nil
}

// CacheShareByProfile 按通道档（profile_name）。
func (d *DB) CacheShareByProfile(profile string) (*CacheShareStat, error) {
	s := &CacheShareStat{Scope: "profile", Key: profile}
	err := d.QueryRow(`SELECT `+cacheShareSelect+` FROM llm_usage WHERE COALESCE(profile_name,'') = $1`, profile).
		Scan(&s.Calls, &s.InputTokens, &s.CacheRead, &s.SharedReads)
	if err != nil {
		return nil, fmt.Errorf("缓存共享统计失败: %w", err)
	}
	s.finalize()
	return s, nil
}

// CacheShareGlobal 全局档。
func (d *DB) CacheShareGlobal() (*CacheShareStat, error) {
	s := &CacheShareStat{Scope: "global"}
	err := d.QueryRow(`SELECT `+cacheShareSelect+` FROM llm_usage`).
		Scan(&s.Calls, &s.InputTokens, &s.CacheRead, &s.SharedReads)
	if err != nil {
		return nil, fmt.Errorf("缓存共享统计失败: %w", err)
	}
	s.finalize()
	return s, nil
}
