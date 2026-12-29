package db

// 渲染图索引（0.15.183 F-08）：图片字节由 renderstore 内容寻址落盘，这里只
// 记索引与来源关联（kind=annotation 是红框标注图，kind=attachment_page 是
// F-09 附件转换页）。行随 finding 级联删除，字节文件归 renderstore GC 对账。

import (
	_ "embed"
	"fmt"
	"sync"
	"time"
)

//go:embed schema_render_images.sql
var renderImagesSchemaSQL string

// renderImagesSchemaReady 记录某个连接已经应用过渲染图 DDL。
var renderImagesSchemaReady sync.Map

// EnsureRenderImagesSchema 应用渲染图 DDL（幂等）。
func (d *DB) EnsureRenderImagesSchema() error {
	if _, ok := renderImagesSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(renderImagesSchemaSQL); err != nil {
		return fmt.Errorf("应用渲染图 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	renderImagesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensureRenderImagesSchema() error { return d.EnsureRenderImagesSchema() }

// 渲染图类别：红框标注图 / 附件转换页（F-09 复用同一张表与存图通道）。
const (
	RenderImageAnnotation     = "annotation"
	RenderImageAttachmentPage = "attachment_page"
)

// RenderImage 是一张已入库渲染图的索引行。
type RenderImage struct {
	ID         int64     `json:"id"`
	FindingID  int64     `json:"finding_id"`
	Kind       string    `json:"kind"`
	Side       string    `json:"side"`
	SnapshotID string    `json:"snapshot_id"`
	Summary    string    `json:"summary"`
	Hash       string    `json:"hash"`
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	Size       int64     `json:"size"`
	Page       int       `json:"page"`        // 附件页页码（1 基）；标注图为 0
	SourceName string    `json:"source_name"` // attachment_page：源附件文件名
	CreatedAt  time.Time `json:"created_at"`
}

// InsertRenderImageInput 是入库入参；Kind 只认 annotation/attachment_page。
type InsertRenderImageInput struct {
	FindingID  int64
	Kind       string
	Side       string
	SnapshotID string
	Summary    string
	Hash       string
	Width      int
	Height     int
	Size       int64
	Page       int    // 附件页页码（1 基）；标注图留 0
	SourceName string // attachment_page：源附件文件名
}

// InsertRenderImage 登记一张已存盘的渲染图。finding 必须已存在（FK 兜底）
// ——标注挂在发现上，没有悬空图。
func (d *DB) InsertRenderImage(in InsertRenderImageInput) (int64, error) {
	if err := d.ensureRenderImagesSchema(); err != nil {
		return 0, err
	}
	if in.Kind != RenderImageAnnotation && in.Kind != RenderImageAttachmentPage {
		return 0, fmt.Errorf("kind 只能是 annotation|attachment_page，得到 %q", in.Kind)
	}
	if in.Hash == "" {
		return 0, fmt.Errorf("hash 不能为空")
	}
	if in.Width <= 0 || in.Height <= 0 {
		return 0, fmt.Errorf("尺寸非法：%dx%d", in.Width, in.Height)
	}
	var id int64
	err := d.QueryRow(`INSERT INTO render_images
		(finding_id, kind, side, snapshot_id, summary, hash, width, height, size, page, source_name)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id`,
		in.FindingID, in.Kind, in.Side, in.SnapshotID, in.Summary,
		in.Hash, in.Width, in.Height, in.Size, in.Page, in.SourceName).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("登记渲染图失败: %w", err)
	}
	return id, nil
}

// ListRenderImagesForFinding 列出某发现的渲染图（kind 为空 = 全部），按时间
// 正序——DOCX 嵌图按入库顺序排。
func (d *DB) ListRenderImagesForFinding(findingID int64, kind string) ([]RenderImage, error) {
	if err := d.ensureRenderImagesSchema(); err != nil {
		return nil, err
	}
	const renderImageCols = `id, finding_id, kind, side, snapshot_id, summary, hash, width, height, size, page, source_name, created_at`
	q := `SELECT ` + renderImageCols + ` FROM render_images WHERE finding_id = $1`
	args := []any{findingID}
	if kind != "" {
		q += ` AND kind = $2`
		args = append(args, kind)
	}
	q += ` ORDER BY id`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("查询渲染图失败: %w", err)
	}
	defer rows.Close()
	var out []RenderImage
	for rows.Next() {
		var m RenderImage
		if err := rows.Scan(&m.ID, &m.FindingID, &m.Kind, &m.Side, &m.SnapshotID, &m.Summary,
			&m.Hash, &m.Width, &m.Height, &m.Size, &m.Page, &m.SourceName, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListAttachmentPagesForAttachment 按源附件名回查页图（1 基页序）——附件列表
// 接口展示转换结果用。
func (d *DB) ListAttachmentPagesForAttachment(findingID int64, sourceName string) ([]RenderImage, error) {
	if err := d.ensureRenderImagesSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, finding_id, kind, side, snapshot_id, summary, hash, width, height, size, page, source_name, created_at
		FROM render_images
		WHERE finding_id = $1 AND kind = $2 AND source_name = $3 AND page > 0
		ORDER BY page`, findingID, RenderImageAttachmentPage, sourceName)
	if err != nil {
		return nil, fmt.Errorf("查询附件页图失败: %w", err)
	}
	defer rows.Close()
	var out []RenderImage
	for rows.Next() {
		var m RenderImage
		if err := rows.Scan(&m.ID, &m.FindingID, &m.Kind, &m.Side, &m.SnapshotID, &m.Summary,
			&m.Hash, &m.Width, &m.Height, &m.Size, &m.Page, &m.SourceName, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetRenderImage 按 id 取单行（下载端点用）。
func (d *DB) GetRenderImage(id int64) (*RenderImage, error) {
	if err := d.ensureRenderImagesSchema(); err != nil {
		return nil, err
	}
	var m RenderImage
	err := d.QueryRow(`SELECT id, finding_id, kind, side, snapshot_id, summary, hash, width, height, size, page, source_name, created_at
		FROM render_images WHERE id = $1`, id).
		Scan(&m.ID, &m.FindingID, &m.Kind, &m.Side, &m.SnapshotID, &m.Summary,
			&m.Hash, &m.Width, &m.Height, &m.Size, &m.Page, &m.SourceName, &m.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// DeleteRenderImage 删除单行（字节文件由调用方按 hash 自行对账清理）。
func (d *DB) DeleteRenderImage(id int64) error {
	if err := d.ensureRenderImagesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`DELETE FROM render_images WHERE id = $1`, id)
	return err
}
