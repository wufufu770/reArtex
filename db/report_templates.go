package db

// 报告模板（0.15.182 F-07）：Markdown 模板 + {{变量}} 占位，report_gen 指定
// template_id 时按模板渲染报告正文；渲染失败回退默认确定性拼装并记错误
// ——不出半份报告。增删改走 /api/report-templates（模板是全局件，不分任务）。

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

//go:embed schema_report_templates.sql
var reportTemplatesSchemaSQL string

// reportTemplatesSchemaReady 记录某个连接已经应用过模板 DDL。
var reportTemplatesSchemaReady sync.Map

// EnsureReportTemplatesSchema 应用模板 DDL（幂等）。
func (d *DB) EnsureReportTemplatesSchema() error {
	if _, ok := reportTemplatesSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(reportTemplatesSchemaSQL); err != nil {
		return fmt.Errorf("应用报告模板 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	reportTemplatesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensureReportTemplatesSchema() error { return d.EnsureReportTemplatesSchema() }

// ReportTemplate 是一份 Markdown 报告模板。
type ReportTemplate struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Body        string    `json:"body"` // Markdown，含 {{变量}} 占位
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CreateReportTemplate 新建模板；name/body 必填，name 全局唯一。
func (d *DB) CreateReportTemplate(name, description, body, createdBy string) (int64, error) {
	if err := d.ensureReportTemplatesSchema(); err != nil {
		return 0, err
	}
	name = strings.TrimSpace(name)
	body = strings.TrimSpace(body)
	if name == "" {
		return 0, fmt.Errorf("模板名不能为空")
	}
	if body == "" {
		return 0, fmt.Errorf("模板正文不能为空")
	}
	if createdBy == "" {
		createdBy = "operator"
	}
	var id int64
	err := d.QueryRow(`
INSERT INTO report_templates (name, description, body, created_by)
VALUES ($1, $2, $3, $4)
ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description, body = EXCLUDED.body, updated_at = now()
RETURNING id`, name, description, body, createdBy).Scan(&id)
	return id, err
}

// UpdateReportTemplate 改模板（可空 = 不改）；updated_at 刷新。返回是否真的改了。
func (d *DB) UpdateReportTemplate(id int64, name, description, body *string) (bool, error) {
	if err := d.ensureReportTemplatesSchema(); err != nil {
		return false, err
	}
	if name != nil {
		*name = strings.TrimSpace(*name)
		if *name == "" {
			return false, fmt.Errorf("模板名不能为空")
		}
	}
	if body != nil && strings.TrimSpace(*body) == "" {
		return false, fmt.Errorf("模板正文不能为空")
	}
	tag, err := d.Exec(`
UPDATE report_templates SET
  name = COALESCE(NULLIF($2,''), name),
  description = COALESCE($3, description),
  body = COALESCE($4, body),
  updated_at = now()
WHERE id=$1`, id, derefOrEmpty(name), description, body)
	if err != nil {
		return false, err
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取报告模板更新结果失败: %w", err)
	}
	return n > 0, nil
}

// DeleteReportTemplate 删除模板；返回是否真的删了。
func (d *DB) DeleteReportTemplate(id int64) (bool, error) {
	if err := d.ensureReportTemplatesSchema(); err != nil {
		return false, err
	}
	tag, err := d.Exec(`DELETE FROM report_templates WHERE id=$1`, id)
	if err != nil {
		return false, err
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取报告模板删除结果失败: %w", err)
	}
	return n > 0, nil
}

// ListReportTemplates 列全部模板（按名字排序；模板量小，不设分页）。
func (d *DB) ListReportTemplates() ([]ReportTemplate, error) {
	if err := d.ensureReportTemplatesSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`
SELECT id, name, COALESCE(description,''), body, created_by, created_at, updated_at
FROM report_templates ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportTemplate{}
	for rows.Next() {
		var t ReportTemplate
		if err := rows.Scan(&t.ID, &t.Name, &t.Description, &t.Body, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetReportTemplate 读一份模板。不存在 ⇒ (nil, nil)。
func (d *DB) GetReportTemplate(id int64) (*ReportTemplate, error) {
	if err := d.ensureReportTemplatesSchema(); err != nil {
		return nil, err
	}
	var t ReportTemplate
	err := d.QueryRow(`
SELECT id, name, COALESCE(description,''), body, created_by, created_at, updated_at
FROM report_templates WHERE id=$1`, id).
		Scan(&t.ID, &t.Name, &t.Description, &t.Body, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}
