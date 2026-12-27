package db

// G-06 Token 预算（成本预算与用量归因）——**度量层**（H-05 是执行层：运行时按
// 本表的配置在每意图内做事中控制；本文件只做配置存储 + 事后归因 + 超线评估，
// 不拦截任何调用）。与 H-05 的唯一分界：两处都读同一张 token_budgets 表、同一
// 口径（总量 = input+output，CNY，缺价记 0）。
//
// 三条设计裁决：
//  1. 预算配置的唯一来源（G-06 拥有，H-05 只读）。写路径只挂 server 管理接口
//     （server/token_budget_api.go），**不注册为 agent 工具**——agent 不可自改预算。
//  2. 归因只读 llm_usage（G-01 常开账本）：profile_name=通道、worker=角色 lane、
//     task_id=任务，三维聚合后按 llm_profile_prices 计价（复用 metrics.go 的
//     priceOf——与 RunMetricsSnapshot 同一个函数，成本口径天然一致）。
//  3. task_id 用 TEXT NOT NULL DEFAULT '' 而非卡面骨架的 nullable：UNIQUE 约束
//     对 NULL 不去重（Postgres 语义 NULL≠NULL），nullable 骨架下全局行可无限
//     重复插入；'' 哨兵让 UNIQUE (scope, task_id, period) 真正生效（global 行
//     task_id=''，任务行带真实 id）。

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// 预算 scope / period 常量（与表 CHECK 约束一致）。
const (
	BudgetScopeGlobal   = "global"   // 全局默认：无任务级预算的任务回退到此档
	BudgetScopeTask     = "task"     // 单任务预算
	BudgetPeriodPerTask = "per_task" // 任务累计口径（建任务以来全部用量）
	BudgetPeriodDaily   = "daily"    // 日历日口径（UTC 日界起的用量）
)

// TokenBudgetLevel 是预算评估的三档结论（度量层只分级告警，不拦截）。
const (
	BudgetLevelOK       = "ok"
	BudgetLevelWarn     = "warn"     // 使用率 ≥ warn_ratio（默认 0.8）
	BudgetLevelCritical = "critical" // 使用率 ≥ 100%
)

const tokenBudgetSchema = `
CREATE TABLE IF NOT EXISTS token_budgets (
    id             BIGSERIAL PRIMARY KEY,
    scope          TEXT NOT NULL CHECK (scope IN ('global','task')),
    task_id        TEXT NOT NULL DEFAULT '',
    period         TEXT NOT NULL DEFAULT 'per_task' CHECK (period IN ('per_task','daily')),
    token_limit    BIGINT,
    cost_limit_cny NUMERIC(12,4),
    warn_ratio     NUMERIC(4,3) NOT NULL DEFAULT 0.8,
    created_by     TEXT NOT NULL DEFAULT 'operator',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (scope, task_id, period)
);
CREATE INDEX IF NOT EXISTS idx_token_budgets_task ON token_budgets(task_id);
`

// tokenBudgetSchemaReady 记录某个连接池已应用过本 DDL（键 = 连接池指针，
// llmUsageSchemaReady 同款）。
var tokenBudgetSchemaReady sync.Map

// EnsureTokenBudgetSchema 建预算表（幂等）。
func (d *DB) EnsureTokenBudgetSchema() error {
	if _, ok := tokenBudgetSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(tokenBudgetSchema); err != nil {
		return fmt.Errorf("应用 token 预算 schema 失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	tokenBudgetSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// TokenBudget 是一条预算配置（token_limit / cost_limit_cny 为 NULL = 该维不限）。
type TokenBudget struct {
	ID           int64     `json:"id"`
	Scope        string    `json:"scope"`                    // global | task
	TaskID       string    `json:"task_id"`                  // scope=task 时必填；global 固定 ''
	Period       string    `json:"period"`                   // per_task | daily
	TokenLimit   *int64    `json:"token_limit,omitempty"`    // NULL = 不限
	CostLimitCNY *float64  `json:"cost_limit_cny,omitempty"` // NULL = 不限（CNY，与 metrics 口径一致）
	WarnRatio    float64   `json:"warn_ratio"`               // 告警线（默认 0.8，与 H-05 同值）
	CreatedBy    string    `json:"created_by"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// SetTokenBudget 按 (scope, task_id, period) upsert 一条预算。校验在 Go 侧先行
// （非法输入拒绝在写库前；CHECK 约束只是最后防线）。
func (d *DB) SetTokenBudget(b TokenBudget) error {
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		return err
	}
	if b.Scope != BudgetScopeGlobal && b.Scope != BudgetScopeTask {
		return fmt.Errorf("scope 必须是 global|task，得 %q", b.Scope)
	}
	if b.Period == "" {
		b.Period = BudgetPeriodPerTask
	}
	if b.Period != BudgetPeriodPerTask && b.Period != BudgetPeriodDaily {
		return fmt.Errorf("period 必须是 per_task|daily，得 %q", b.Period)
	}
	if b.Scope == BudgetScopeTask && strings.TrimSpace(b.TaskID) == "" {
		return fmt.Errorf("scope=task 时 task_id 必填")
	}
	if b.Scope == BudgetScopeGlobal {
		b.TaskID = "" // 全局行固定哨兵 id，UNIQUE 才能去重
	}
	if b.TokenLimit != nil && *b.TokenLimit <= 0 {
		return fmt.Errorf("token_limit 必须 >0（不限请置 null）")
	}
	if b.CostLimitCNY != nil && *b.CostLimitCNY < 0 {
		return fmt.Errorf("cost_limit_cny 必须 >=0（不限请置 null）")
	}
	if b.WarnRatio == 0 {
		b.WarnRatio = 0.8 // 缺省告警线（表 DEFAULT 0.8，与 H-05 的 80% 同值）
	}
	if b.WarnRatio < 0 || b.WarnRatio > 1 {
		return fmt.Errorf("warn_ratio 必须在 [0,1]（0 视为缺省 0.8），得 %v", b.WarnRatio)
	}
	if b.CreatedBy == "" {
		b.CreatedBy = "operator"
	}
	_, err := d.Exec(`
INSERT INTO token_budgets(scope, task_id, period, token_limit, cost_limit_cny, warn_ratio, created_by)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (scope, task_id, period) DO UPDATE SET
  token_limit=EXCLUDED.token_limit, cost_limit_cny=EXCLUDED.cost_limit_cny,
  warn_ratio=EXCLUDED.warn_ratio, updated_at=now()`,
		b.Scope, b.TaskID, b.Period, b.TokenLimit, b.CostLimitCNY, b.WarnRatio, b.CreatedBy)
	return err
}

// DeleteTokenBudget 删一条预算（scope=global 时 taskID 必须为空）。
func (d *DB) DeleteTokenBudget(scope, taskID, period string) error {
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		return err
	}
	if scope == BudgetScopeGlobal {
		taskID = ""
	}
	if period == "" {
		period = BudgetPeriodPerTask
	}
	_, err := d.Exec(`DELETE FROM token_budgets WHERE scope=$1 AND task_id=$2 AND period=$3`,
		scope, taskID, period)
	return err
}

// TokenBudgets 列全部预算配置（管理界面回显）。
func (d *DB) TokenBudgets() ([]TokenBudget, error) {
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`
SELECT id, scope, task_id, period, token_limit, cost_limit_cny, warn_ratio, created_by, created_at, updated_at
FROM token_budgets ORDER BY scope ASC, task_id ASC, period ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TokenBudget{}
	for rows.Next() {
		var b TokenBudget
		if err := rows.Scan(&b.ID, &b.Scope, &b.TaskID, &b.Period, &b.TokenLimit,
			&b.CostLimitCNY, &b.WarnRatio, &b.CreatedBy, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// resolveTokenBudget 解析 (taskID, period) 的生效预算：任务级优先，无则取全局
// 默认（卡面「任务级优先，无则取全局默认」）。两档都没有 → nil（不限）。
func (d *DB) resolveTokenBudget(taskID, period string) (*TokenBudget, error) {
	var b TokenBudget
	err := d.QueryRow(`
SELECT id, scope, task_id, period, token_limit, cost_limit_cny, warn_ratio, created_by, created_at, updated_at
FROM token_budgets
WHERE period=$2 AND ((scope='task' AND task_id=$1) OR scope='global')
ORDER BY CASE WHEN scope='task' THEN 0 ELSE 1 END, id ASC
LIMIT 1`, taskID, period).Scan(&b.ID, &b.Scope, &b.TaskID, &b.Period, &b.TokenLimit,
		&b.CostLimitCNY, &b.WarnRatio, &b.CreatedBy, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &b, nil
}

// BudgetAttribution 是三维归因行：通道（profile）× 角色（worker lane）× 任务。
// 与 RunMetricsSnapshot 同口径（只读 llm_usage、priceOf 按 (worker,profile,model)
// 切片计价、cache_write 计入、缺价记 0 并进 prices_missing），只是分组更细
// （profile×worker）；多模型 failover 按 model 切片精确求和，不近似。
type BudgetAttribution struct {
	ProfileName  string   `json:"profile_name"` // 通道（llm_usage.profile_name）
	Worker       string   `json:"worker"`       // 角色 lane（llm_usage.worker）
	TaskID       string   `json:"task_id"`
	Calls        int64    `json:"calls"`
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	CacheRead    int64    `json:"cache_read"`
	CacheWrite   int64    `json:"cache_write"`
	CostCNY      float64  `json:"cost_cny"` // 按 llm_profile_prices 计价，缺价记 0
	TokenLimit   *int64   `json:"token_limit,omitempty"`
	CostLimit    *float64 `json:"cost_limit_cny,omitempty"`
	UsageRatio   float64  `json:"usage_ratio"` // (input+output)/token_limit，NULL 限额时为 0
}

// AttributionByTask 按通道×角色聚合一个任务的用量并挂生效预算限额
// （per_task 口径；归因是事后统计，不做日窗切分——daily 口径见 EvaluateTokenBudgetRow）。
func (d *DB) AttributionByTask(taskID string) ([]BudgetAttribution, error) {
	rows, _, err := d.attributionRows(taskID, false)
	return rows, err
}

// attributionRows 是归因与预算评估共用的聚合实现。dailyWindow=true 时只统计
// UTC 当日（date_trunc('day', now()) 起）的用量——daily 预算的口径。
// 返回 (归因行, prices_missing)。
func (d *DB) attributionRows(taskID string, dailyWindow bool) ([]BudgetAttribution, []string, error) {
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		return nil, nil, err
	}
	if err := d.EnsureMetricsSchema(); err != nil {
		return nil, nil, err
	}
	window := ""
	if dailyWindow {
		window = ` AND ts >= date_trunc('day', now())`
	}
	slices, err := d.usageSlices(` WHERE task_id = $1`+window, taskID)
	if err != nil {
		return nil, nil, fmt.Errorf("聚合 llm_usage 失败: %w", err)
	}
	prices, perr := d.ProfilePrices()
	if perr != nil {
		// PRICE-ERR-SIBLINGS-1：读价失败不得降级为 0 成本（成本预算告警会永不触发）。
		return nil, nil, fmt.Errorf("读取模型单价失败（不降级为 0 成本）: %w", perr)
	}
	byName := map[string]ProfilePrice{}
	for _, p := range prices {
		byName[p.ProfileName] = p
	}
	var missing []string
	seen := map[string]bool{}
	budget, err := d.resolveTokenBudget(taskID, BudgetPeriodPerTask)
	if err != nil {
		return nil, nil, err
	}
	type groupKey struct{ profile, worker string }
	groups := map[groupKey]*BudgetAttribution{}
	for _, s := range slices {
		k := groupKey{s.Profile, s.Worker}
		a := groups[k]
		if a == nil {
			a = &BudgetAttribution{ProfileName: s.Profile, Worker: s.Worker, TaskID: taskID}
			groups[k] = a
		}
		a.Calls += s.Calls
		a.InputTokens += s.InputTokens
		a.OutputTokens += s.OutputTokens
		a.CacheRead += s.CacheRead
		a.CacheWrite += s.CacheWrite
		// 复用 metrics.go 的 priceOf：与 RunMetricsSnapshot 同一个计价函数与
		// (worker,profile,model) 切片，cache_write 计入、缺价显式记入 missing。
		a.CostCNY += priceOf(byName, s, &missing, seen)
	}
	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ai, aj := groups[keys[i]], groups[keys[j]]
		ti, tj := ai.InputTokens+ai.OutputTokens, aj.InputTokens+aj.OutputTokens
		if ti != tj {
			return ti > tj
		}
		if keys[i].profile != keys[j].profile {
			return keys[i].profile < keys[j].profile
		}
		return keys[i].worker < keys[j].worker
	})
	out := make([]BudgetAttribution, 0, len(keys))
	for _, k := range keys {
		a := groups[k]
		if budget != nil {
			a.TokenLimit, a.CostLimit = budget.TokenLimit, budget.CostLimitCNY
			a.UsageRatio = tokenUsageRatio(a.InputTokens+a.OutputTokens, budget.TokenLimit)
		}
		out = append(out, *a)
	}
	return out, missing, nil
}

// tokenUsageRatio 是 usage/limit 的统一口径：限额 NULL 或 <=0 时为 0（不限 ⇒
// 永不告警）。
func tokenUsageRatio(used int64, limit *int64) float64 {
	if limit == nil || *limit <= 0 {
		return 0
	}
	return float64(used) / float64(*limit)
}

// TokenBudgetUsage 是一条预算的评估快照（告警作业与管理 API 共用）。
type TokenBudgetUsage struct {
	Scope         string   `json:"scope"`
	TaskID        string   `json:"task_id"`
	Period        string   `json:"period"`
	TokenLimit    *int64   `json:"token_limit,omitempty"`
	CostLimit     *float64 `json:"cost_limit_cny,omitempty"`
	WarnRatio     float64  `json:"warn_ratio"`
	TokensUsed    int64    `json:"tokens_used"`
	CostUsedCNY   float64  `json:"cost_used_cny"`
	TokenRatio    float64  `json:"token_usage_ratio"`
	CostRatio     float64  `json:"cost_usage_ratio"`
	Level         string   `json:"level"` // ok | warn | critical
	PricesMissing []string `json:"prices_missing,omitempty"`
}

// EvaluateTokenBudget 评估一个任务的生效预算（per_task 口径，任务级优先、全局
// 兜底）。未配置任何预算 → (nil, nil)。返回的 TaskID 始终是入参任务（生效行
// 可能是全局兜底行，但用量归属是本任务——告警面要能看出「谁」超线）。
func (d *DB) EvaluateTokenBudget(taskID string) (*TokenBudgetUsage, error) {
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		return nil, err
	}
	b, err := d.resolveTokenBudget(taskID, BudgetPeriodPerTask)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, nil
	}
	// STEP3-3 C-P1-9：全局预算行的 TaskID 固定为 ""（llm_usage 落库为 NULL），
	// 直接按 b.TaskID 归因恒匹配不到任何用量 ⇒ 全局告警静默失效。
	// 评估时改用入参 taskID 做归因，b.TaskID 仅作预算行标识。
	eval := *b
	if eval.Scope == BudgetScopeGlobal && eval.TaskID == "" {
		eval.TaskID = taskID
	}
	u, err := d.EvaluateTokenBudgetRow(eval)
	if err != nil {
		return nil, err
	}
	u.TaskID = taskID
	return u, nil
}

// EvaluateTokenBudgetRow 评估一条具体预算行（小时告警作业逐行消费）：
// 用量 = 该行口径窗口内的 llm_usage 三维聚合（per_task 全量 / daily 当日），
// level 取 token 与成本两维使用率的较大者分档。
func (d *DB) EvaluateTokenBudgetRow(b TokenBudget) (*TokenBudgetUsage, error) {
	if b.WarnRatio <= 0 || b.WarnRatio > 1 {
		b.WarnRatio = 0.8 // 调用方未设告警线（零值）时按缺省 0.8 分档，同 SetTokenBudget
	}
	rows, missing, err := d.attributionRows(b.TaskID, b.Period == BudgetPeriodDaily)
	if err != nil {
		return nil, err
	}
	u := &TokenBudgetUsage{
		Scope: b.Scope, TaskID: b.TaskID, Period: b.Period,
		TokenLimit: b.TokenLimit, CostLimit: b.CostLimitCNY, WarnRatio: b.WarnRatio,
		PricesMissing: missing,
	}
	for _, a := range rows {
		u.TokensUsed += a.InputTokens + a.OutputTokens
		u.CostUsedCNY += a.CostCNY
	}
	u.TokenRatio = tokenUsageRatio(u.TokensUsed, b.TokenLimit)
	if b.CostLimitCNY != nil && *b.CostLimitCNY > 0 {
		u.CostRatio = u.CostUsedCNY / *b.CostLimitCNY
	}
	u.Level = budgetLevel(u.TokenRatio, u.CostRatio, b.WarnRatio)
	return u, nil
}

// budgetLevel 分档：任一维 ≥100% → critical；任一维 ≥ warn_ratio → warn；
// 否则 ok（不限的维使用率为 0，天然不参与）。
func budgetLevel(tokenRatio, costRatio, warnRatio float64) string {
	ratio := tokenRatio
	if costRatio > ratio {
		ratio = costRatio
	}
	switch {
	case ratio >= 1:
		return BudgetLevelCritical
	case ratio >= warnRatio:
		return BudgetLevelWarn
	default:
		return BudgetLevelOK
	}
}
