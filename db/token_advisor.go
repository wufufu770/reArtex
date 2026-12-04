package db

// G-08 优化顾问——token_advisor_reports 表（建议清单存储）。顾问本身是
// server/token_advisor.go 的确定性规则评估（只读聚合、零 LLM）；本文件只管
// 小表的惰性 DDL 与读写：周期、规则 id、定位（任务/通道/角色）、数字、建议、
// 状态（open → done/ignored，流转只由 operator 触发，不自动消失）。

import (
	"database/sql"
	"errors"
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

// SaveAdvisorFindings 批量落一批建议（周期相同；顾问每周产出一批）。返回落库条数。
func (d *DB) SaveAdvisorFindings(periodStart, periodEnd string, findings []AdvisorFinding) (int64, error) {
	if err := d.EnsureTokenAdvisorSchema(); err != nil {
		return 0, err
	}
	var n int64
	for _, f := range findings {
		res, err := d.Exec(`
INSERT INTO token_advisor_reports(period_start, period_end, rule_id, task_id, profile_name, worker, metric_value, threshold, suggestion)
VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),$7,$8,$9)`,
			periodStart, periodEnd, f.RuleID, f.TaskID, f.ProfileName, f.Worker,
			f.MetricValue, f.Threshold, f.Suggestion)
		if err != nil {
			return n, err
		}
		if c, err := res.RowsAffected(); err == nil {
			n += c
		}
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

// CountAdvisorReportsByStatus 按状态计数（管理页角标/测试断言用）。
func (d *DB) CountAdvisorReportsByStatus(status string) (int64, error) {
	var n int64
	err := d.QueryRow(`SELECT count(*) FROM token_advisor_reports WHERE status=$1`, status).Scan(&n)
	if err != nil && errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}
