package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

//go:embed schema_reports.sql
var reportsSchemaSQL string

// reportsSchemaReady 记录某个连接已经应用过报告中心 DDL。
var reportsSchemaReady sync.Map

// EnsureReportsSchema 应用报告中心 DDL（幂等）。
func (d *DB) EnsureReportsSchema() error {
	if _, ok := reportsSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(reportsSchemaSQL); err != nil {
		return fmt.Errorf("应用报告中心 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	reportsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensureReportsSchema() error { return d.EnsureReportsSchema() }

// Report 是报告中心一行：最终报告的正文整篇存库（见 schema_reports.sql 头注释）。
type Report struct {
	ID         int64      `json:"id"`
	Title      string     `json:"title"`
	TaskID     *int64     `json:"task_id,omitempty"`
	SourcePath string     `json:"source_path,omitempty"`
	Tags       string     `json:"tags"` // 逗号分隔；系统标签 reartex:report forward-only（0.15.43 #8）
	Content    string     `json:"content"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"` // 0.15.182 F-07：归档时间（空=未归档）
}

// ReportMeta 是列表行（不带正文，列表不拖整篇内容）。
type ReportMeta struct {
	ID         int64      `json:"id"`
	Title      string     `json:"title"`
	TaskID     *int64     `json:"task_id,omitempty"`
	SourcePath string     `json:"source_path,omitempty"`
	Tags       string     `json:"tags"`
	Size       int        `json:"size"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"` // 0.15.182 F-07
}

// ReportSystemTag 是报告中心的系统标签（forward-only：人工更新不可移除）。
const ReportSystemTag = "reartex:report"

// ErrReportNotFound 表示 UpdateReport 目标报告不存在；API 层据此映射 404
// （而非把 sql.ErrNoRows 当 400 露给前端）。
var ErrReportNotFound = errors.New("报告不存在")

// CreateReport 新建一份报告；content 为空时给标题做占位正文；tags 逗号分隔。
func (d *DB) CreateReport(title, content, createdBy string, taskID *int64, sourcePath, tags string) (int64, error) {
	if err := d.ensureReportsSchema(); err != nil {
		return 0, err
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return 0, fmt.Errorf("报告标题不能为空")
	}
	if strings.TrimSpace(content) == "" {
		content = "# " + title + "\n"
	}
	var id int64
	err := d.QueryRow(`
INSERT INTO reports (title, task_id, source_path, content, created_by, tags)
VALUES ($1, $2, NULLIF($3,''), $4, $5, $6) RETURNING id`,
		title, taskID, sourcePath, content, createdBy, normalizeReportTags(tags)).Scan(&id)
	return id, err
}

// normalizeReportTags 折叠空白 + 去重 + 排序（稳定存储形态）。
func normalizeReportTags(tags string) string {
	parts := strings.Split(tags, ",")
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return strings.Join(out, ",")
}

// ListReportsOpts 是报告列表的筛选参数（0.15.182 F-07）。零值 = 不过滤。
// Q 走 title/content ILIKE（N-08 口径：无现成 FTS 先 ILIKE，数据量上来再建索引）。
type ListReportsOpts struct {
	Tag      string    // 命中标签之一即返回（逗号分隔集合的精确成员匹配）
	Q        string    // 标题/正文模糊检索
	DateFrom time.Time // created_at >= DateFrom（零值 = 不过滤）
	DateTo   time.Time // created_at <  DateTo（零值 = 不过滤）
	Archived bool      // false = 只看未归档（默认）；true = 只看已归档视图
}

// ListReports 列报告中心（元信息，按更新时间倒序）。tagFilter 非空时按标签过滤
// （命中标签之一即返回——标签是逗号分隔集合）。
func (d *DB) ListReports(limit int, tagFilter string) ([]ReportMeta, error) {
	return d.ListReportsFiltered(limit, ListReportsOpts{Tag: tagFilter})
}

// ListReportsFiltered 列报告中心（F-07 搜索筛选面）。所有条件参数化，绝不拼接 SQL。
func (d *DB) ListReportsFiltered(limit int, opts ListReportsOpts) ([]ReportMeta, error) {
	if err := d.ensureReportsSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := `
SELECT id, title, task_id, COALESCE(source_path,''), COALESCE(tags,''), LENGTH(content), created_by, created_at, updated_at, archived_at
FROM reports`
	var conds []string
	args := []any{limit} // $1 = LIMIT（放在 WHERE 占位之后引用，Postgres 允许乱序）
	ph := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if tf := strings.TrimSpace(opts.Tag); tf != "" {
		// 参数化精确匹配：tags 是归一化逗号集合（normalizeReportTags）。
		p := ph(tf)
		conds = append(conds, fmt.Sprintf("%s = ANY(string_to_array(tags, ','))", p))
	}
	if query := strings.TrimSpace(opts.Q); query != "" {
		// ILIKE 兜底（N-08 口径：无现成 FTS 先 ILIKE，数据量上来再建索引）；
		// 同一占位可引用两次（标题或正文命中即返回）。
		p := ph("%" + query + "%")
		conds = append(conds, fmt.Sprintf("(title ILIKE %s OR content ILIKE %s)", p, p))
	}
	if !opts.DateFrom.IsZero() {
		conds = append(conds, fmt.Sprintf("created_at >= %s", ph(opts.DateFrom)))
	}
	if !opts.DateTo.IsZero() {
		conds = append(conds, fmt.Sprintf("created_at < %s", ph(opts.DateTo)))
	}
	if opts.Archived {
		conds = append(conds, "archived_at IS NOT NULL")
	} else {
		conds = append(conds, "archived_at IS NULL")
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY updated_at DESC, id DESC LIMIT $1`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportMeta{}
	for rows.Next() {
		var m ReportMeta
		if err := rows.Scan(&m.ID, &m.Title, &m.TaskID, &m.SourcePath, &m.Tags, &m.Size, &m.CreatedBy, &m.CreatedAt, &m.UpdatedAt, &m.ArchivedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ArchiveReport 归档/还原一份报告（状态变更不删数据）。返回是否真的改了。
func (d *DB) ArchiveReport(id int64, archived bool) (bool, error) {
	if err := d.ensureReportsSchema(); err != nil {
		return false, err
	}
	tag, err := d.Exec(`UPDATE reports SET archived_at = CASE WHEN $2 THEN now() ELSE NULL END WHERE id=$1`, id, archived)
	if err != nil {
		return false, err
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取报告归档结果失败: %w", err)
	}
	return n > 0, nil
}

// GetReport 读整篇（编辑器/下载用）。不存在 ⇒ (nil, nil)。
func (d *DB) GetReport(id int64) (*Report, error) {
	if err := d.ensureReportsSchema(); err != nil {
		return nil, err
	}
	var r Report
	err := d.QueryRow(`
SELECT id, title, task_id, COALESCE(source_path,''), COALESCE(tags,''), content, created_by, created_at, updated_at, archived_at
FROM reports WHERE id=$1`, id).
		Scan(&r.ID, &r.Title, &r.TaskID, &r.SourcePath, &r.Tags, &r.Content, &r.CreatedBy, &r.CreatedAt, &r.UpdatedAt, &r.ArchivedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}

// UpdateReport 改标题/正文/标签（可空 = 不改）；updated_at 刷新。
// forward-only（0.15.43 #8）：原报告带系统标签 reartex:report 时，人工更新
// 的新标签集里若不含它则强制保留——系统标签只能由系统产生，不可被洗掉。
func (d *DB) UpdateReport(id int64, title, content, tags *string) (int64, error) {
	if err := d.ensureReportsSchema(); err != nil {
		return 0, err
	}
	if title != nil {
		*title = strings.TrimSpace(*title)
		if *title == "" {
			return 0, fmt.Errorf("报告标题不能为空")
		}
	}
	// 系统标签 forward-only：在同一事务里 FOR UPDATE 锁住报告行后读原 tags，
	// 含系统标签则并入新集合，再更新；并发两次改 tags 不会互相覆盖、也不会把
	// reartex:report 洗掉。
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var oldTags string
	if err := tx.QueryRow(`SELECT COALESCE(tags,'') FROM reports WHERE id=$1 FOR UPDATE`, id).Scan(&oldTags); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrReportNotFound
		}
		return 0, err
	}
	if tags != nil {
		merged := *tags
		if strings.Contains(","+oldTags+",", ","+ReportSystemTag+",") &&
			!strings.Contains(","+normalizeReportTags(merged)+",", ","+ReportSystemTag+",") {
			merged = merged + "," + ReportSystemTag
		}
		*tags = normalizeReportTags(merged)
	}
	var n int64
	err = tx.QueryRow(`
UPDATE reports SET
  title = COALESCE(NULLIF($2,''), title),
  content = COALESCE($3, content),
  tags = COALESCE($4, tags),
  updated_at = now()
WHERE id=$1 RETURNING id`,
		id, derefOrEmpty(title), content, tags).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrReportNotFound
	}
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteReport 删除一份报告；返回是否真的删了。
func (d *DB) DeleteReport(id int64) (bool, error) {
	if err := d.ensureReportsSchema(); err != nil {
		return false, err
	}
	tag, err := d.Exec(`DELETE FROM reports WHERE id=$1`, id)
	if err != nil {
		return false, err
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取报告删除结果失败: %w", err)
	}
	return n > 0, nil
}

func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
