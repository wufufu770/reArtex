package db

// G-08 优化顾问——token_advisor_reports 表（建议清单存储）。顾问本身是
// server/token_advisor.go 的确定性规则评估（只读聚合、零 LLM）；本文件只管
// 小表的惰性 DDL 与读写：周期、规则 id、定位（任务/通道/角色）、数字、建议、
// 状态（open → done/ignored，流转只由 operator 触发，不自动消失）。

import (
	"database/sql"
	"fmt"
	"sync"
	"time"
)

// 顾问建议状态（表 CHECK 同词表）。
const (
	AdvisorStatusOpen    = "open"
	AdvisorStatusDone    = "done"
	AdvisorStatusIgnored = "ignored"
)

const tokenAdvisorSchema = `
CREATE TABLE IF NOT EXISTS token_advisor_reports (
    id            BIGSERIAL PRIMARY KEY,
    period_start  DATE NOT NULL,
    period_end    DATE NOT NULL,
    rule_id       TEXT NOT NULL,
    task_id       TEXT,
    profile_name  TEXT,
    worker        TEXT,
    metric_value  DOUBLE PRECISION NOT NULL,
    threshold     DOUBLE PRECISION NOT NULL,
    suggestion    TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','done','ignored')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_advisor_period ON token_advisor_reports(period_start, status);
-- C8-P2-2：业务键唯一（NULL 用 '' 归一——PG 唯一索引里 NULL 互不相等，不归一
-- 则带 NULL 定位列的同键建议仍会重复插入）。SaveAdvisorFindings 依此做
-- ON CONFLICT DO NOTHING，使水位后置后的失败重试与 pgAdvisorRun 手工重跑幂等。
CREATE TABLE IF NOT EXISTS token_advisor_reports_dedup_backup (
    id            BIGINT,
    period_start  DATE,
    period_end    DATE,
    rule_id       TEXT,
    task_id       TEXT,
    profile_name  TEXT,
    worker        TEXT,
    metric_value  DOUBLE PRECISION,
    threshold     DOUBLE PRECISION,
    suggestion    TEXT,
    status        TEXT,
    created_at    TIMESTAMPTZ,
    deduped_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    kept_id       BIGINT
);
-- 既有库迁移：唯一索引不存在时，先对历史重复行一次性去重并全量备份（每组
-- 保留 operator 已处置的行优先、其次最早插入行），不破坏现有合法数据与证据；
-- 索引就位后本块为纯 no-op（幂等）。
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_indexes
    WHERE schemaname = current_schema()
      AND tablename = 'token_advisor_reports'
      AND indexname = 'uq_token_advisor_finding'
  ) THEN
    WITH ranked AS (
      SELECT id,
             first_value(id) OVER w AS kept_id,
             row_number()  OVER w AS rn
      FROM token_advisor_reports
      WINDOW w AS (
        PARTITION BY period_start, period_end, rule_id,
                     COALESCE(task_id,''), COALESCE(profile_name,''), COALESCE(worker,'')
        ORDER BY CASE WHEN status = 'open' THEN 1 ELSE 0 END, id ASC
      )
    ), deleted AS (
      DELETE FROM token_advisor_reports r
      USING ranked k
      WHERE r.id = k.id AND k.rn > 1
      RETURNING r.id, r.period_start, r.period_end, r.rule_id, r.task_id, r.profile_name,
                r.worker, r.metric_value, r.threshold, r.suggestion, r.status, r.created_at, k.kept_id
    )
    INSERT INTO token_advisor_reports_dedup_backup
      (id, period_start, period_end, rule_id, task_id, profile_name, worker,
       metric_value, threshold, suggestion, status, created_at, kept_id)
    SELECT id, period_start, period_end, rule_id, task_id, profile_name, worker,
           metric_value, threshold, suggestion, status, created_at, kept_id
    FROM deleted;
  END IF;
END $$;
CREATE UNIQUE INDEX IF NOT EXISTS uq_token_advisor_finding
    ON token_advisor_reports(period_start, period_end, rule_id,
                             COALESCE(task_id,''), COALESCE(profile_name,''), COALESCE(worker,''));
`

var tokenAdvisorSchemaReady sync.Map

// EnsureTokenAdvisorSchema 建建议表（幂等）。
func (d *DB) EnsureTokenAdvisorSchema() error {
	if _, ok := tokenAdvisorSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(tokenAdvisorSchema); err != nil {
		return fmt.Errorf("应用 token 顾问 schema 失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	tokenAdvisorSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// AdvisorFinding 是一条已评估出的建议（评估产物 = 表行）。
type AdvisorFinding struct {
	ID          int64     `json:"id"`
	PeriodStart string    `json:"period_start"` // YYYY-MM-DD（UTC）
	PeriodEnd   string    `json:"period_end"`
	RuleID      string    `json:"rule_id"`
	TaskID      string    `json:"task_id,omitempty"`
	ProfileName string    `json:"profile_name,omitempty"`
	Worker      string    `json:"worker,omitempty"`
	MetricValue float64   `json:"metric_value"` // 触发该建议的实测数字
	Threshold   float64   `json:"threshold"`    // 规则阈值（对照展示）
	Suggestion  string    `json:"suggestion"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
}

// SaveAdvisorFindings 单事务批量落一批建议（周期相同；顾问每周产出一批），
// 任一条失败整体回滚。按业务键 (period_start, period_end, rule_id, task_id,
// profile_name, worker) 做 ON CONFLICT DO NOTHING ⇒ 水位后置后中途失败重试
// 或 pgAdvisorRun 手工重复触发都不产生重复建议。返回本次实际插入条数。
func (d *DB) SaveAdvisorFindings(periodStart, periodEnd string, findings []AdvisorFinding) (int64, error) {
	if err := d.EnsureTokenAdvisorSchema(); err != nil {
		return 0, err
	}
	if len(findings) == 0 {
		return 0, nil
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	var n int64
	for _, f := range findings {
		res, err := tx.Exec(`
INSERT INTO token_advisor_reports(period_start, period_end, rule_id, task_id, profile_name, worker, metric_value, threshold, suggestion)
VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),$7,$8,$9)
ON CONFLICT (period_start, period_end, rule_id, COALESCE(task_id,''), COALESCE(profile_name,''), COALESCE(worker,'')) DO NOTHING`,
			periodStart, periodEnd, f.RuleID, f.TaskID, f.ProfileName, f.Worker,
			f.MetricValue, f.Threshold, f.Suggestion)
		if err != nil {
			return 0, err
		}
		if c, err := res.RowsAffected(); err == nil {
			n += c
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// AdvisorReports 列建议清单（status 为空 = 全部；open 优先、新在前）。
func (d *DB) AdvisorReports(status string, limit int) ([]AdvisorFinding, error) {
	if err := d.EnsureTokenAdvisorSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := `SELECT id, period_start::text, period_end::text, rule_id, COALESCE(task_id,''),
COALESCE(profile_name,''), COALESCE(worker,''), metric_value, threshold, suggestion, status, created_at
FROM token_advisor_reports`
	var args []any
	if status != "" {
		q += ` WHERE status=$1`
		args = append(args, status)
	}
	q += fmt.Sprintf(` ORDER BY CASE WHEN status='open' THEN 0 ELSE 1 END, id DESC LIMIT %d`, limit)
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdvisorFinding{}
	for rows.Next() {
		var f AdvisorFinding
		if err := rows.Scan(&f.ID, &f.PeriodStart, &f.PeriodEnd, &f.RuleID, &f.TaskID,
			&f.ProfileName, &f.Worker, &f.MetricValue, &f.Threshold, &f.Suggestion,
			&f.Status, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UpdateAdvisorReportStatus 是建议的唯一状态流转口：open → done/ignored。
// 只由 operator 触发（管理接口），不存在任何自动流转——「忽略」是人的决定。
func (d *DB) UpdateAdvisorReportStatus(id int64, status string) error {
	if status != AdvisorStatusDone && status != AdvisorStatusIgnored {
		return fmt.Errorf("目标状态只能是 done|ignored，得 %q", status)
	}
	res, err := d.Exec(`UPDATE token_advisor_reports SET status=$2 WHERE id=$1`, id, status)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
