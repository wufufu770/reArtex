package db

// finding 附件元数据层（0.15.184 F-09）：字节归 attachment.Store（按 finding
// 分目录落盘），这里管行与转换状态。同 finding 文件名 UNIQUE——重传同名显式
// 拒绝不静默覆盖；附件删除只删行与字节，render_images 页图不动（证据链不断）。

import (
	_ "embed"
	"fmt"
	"sync"
	"time"
)

//go:embed schema_finding_attachments.sql
var findingAttachmentsSchemaSQL string

// findingAttachmentsSchemaReady 记录某个连接已经应用过附件 DDL。
var findingAttachmentsSchemaReady sync.Map

// EnsureFindingAttachmentsSchema 应用附件 DDL（幂等）。
func (d *DB) EnsureFindingAttachmentsSchema() error {
	if _, ok := findingAttachmentsSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(findingAttachmentsSchemaSQL); err != nil {
		return fmt.Errorf("应用附件 schema 失败: %w", err)
	}
	findingAttachmentsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensureFindingAttachmentsSchema() error { return d.EnsureFindingAttachmentsSchema() }

// FindingAttachment 是一条附件元数据。
type FindingAttachment struct {
	ID           int64     `json:"id"`
	TaskID       *int64    `json:"task_id,omitempty"`
	FindingID    int64     `json:"finding_id"`
	Name         string    `json:"name"`
	SHA256       string    `json:"sha256"`
	Size         int64     `json:"size"`
	Kind         string    `json:"kind"` // image | word | excel | ppt | pdf
	Converted    bool      `json:"converted"`
	ConvertError string    `json:"convert_error,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// InsertFindingAttachmentInput 是入库入参（字节已落盘后调用）。
type InsertFindingAttachmentInput struct {
	TaskID    *int64
	FindingID int64
	Name      string
	SHA256    string
	Size      int64
	Kind      string
}

// InsertFindingAttachment 登记附件。同 finding 同名冲突返回可识别错误
// （unique 约束兜底，调用方先查后插也行——并发下以约束为准）。
func (d *DB) InsertFindingAttachment(in InsertFindingAttachmentInput) (*FindingAttachment, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return nil, err
	}
	if in.Name == "" || in.SHA256 == "" {
		return nil, fmt.Errorf("name / sha256 必填")
	}
	switch in.Kind {
	case "image", "word", "excel", "ppt", "pdf":
	default:
		return nil, fmt.Errorf("kind 只能是 image|word|excel|ppt|pdf，得到 %q", in.Kind)
	}
	var att FindingAttachment
	var taskID *int64
	err := d.QueryRow(`INSERT INTO finding_attachments (task_id, finding_id, name, sha256, size, kind)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING id, task_id, finding_id, name, sha256, size, kind, converted, convert_error, created_at`,
		in.TaskID, in.FindingID, in.Name, in.SHA256, in.Size, in.Kind).
		Scan(&att.ID, &taskID, &att.FindingID, &att.Name, &att.SHA256, &att.Size,
			&att.Kind, &att.Converted, &att.ConvertError, &att.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("登记附件失败: %w", err)
	}
	att.TaskID = taskID
	return &att, nil
}

// ListFindingAttachments 列某 finding 的附件（新→旧）。
func (d *DB) ListFindingAttachments(findingID int64) ([]FindingAttachment, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, task_id, finding_id, name, sha256, size, kind, converted, convert_error, created_at
		FROM finding_attachments WHERE finding_id = $1 ORDER BY created_at DESC, id DESC`, findingID)
	if err != nil {
		return nil, fmt.Errorf("查询附件失败: %w", err)
	}
	defer rows.Close()
	var out []FindingAttachment
	for rows.Next() {
		var a FindingAttachment
		if err := rows.Scan(&a.ID, &a.TaskID, &a.FindingID, &a.Name, &a.SHA256, &a.Size,
			&a.Kind, &a.Converted, &a.ConvertError, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetFindingAttachment 按 id 取单行。
func (d *DB) GetFindingAttachment(findingID, id int64) (*FindingAttachment, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return nil, err
	}
	var a FindingAttachment
	err := d.QueryRow(`SELECT id, task_id, finding_id, name, sha256, size, kind, converted, convert_error, created_at
		FROM finding_attachments WHERE finding_id = $1 AND id = $2`, findingID, id).
		Scan(&a.ID, &a.TaskID, &a.FindingID, &a.Name, &a.SHA256, &a.Size,
			&a.Kind, &a.Converted, &a.ConvertError, &a.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// HasFindingAttachment 同 finding 同名是否已存在（Save 落盘前的预检——
// 不然重名字节先落盘、DB 插入才失败，会留孤儿文件；并发窗口由 UNIQUE
// 约束兜底）。
func (d *DB) HasFindingAttachment(findingID int64, name string) (bool, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return false, err
	}
	var exists bool
	err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM finding_attachments WHERE finding_id = $1 AND name = $2)`,
		findingID, name).Scan(&exists)
	return exists, err
}

// SumFindingAttachmentSize 汇总某 finding 已登记附件总字节（配额预检用）。
func (d *DB) SumFindingAttachmentSize(findingID int64) (int64, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return 0, err
	}
	var total int64
	err := d.QueryRow(`SELECT COALESCE(SUM(size),0) FROM finding_attachments WHERE finding_id = $1`,
		findingID).Scan(&total)
	return total, err
}

// MarkFindingAttachmentConverted 写转换状态：成功（err 空）置 converted=true；
// 失败记原因原样可见（fail-visible），附件行不删。
func (d *DB) MarkFindingAttachmentConverted(findingID, id int64, convertErr string) error {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE finding_attachments
		SET converted = ($3 = ''), convert_error = $3
		WHERE finding_id = $1 AND id = $2`, findingID, id, convertErr)
	return err
}

// DeleteFindingAttachment 删单行（调用方按返回的 sha256 自行删字节文件）。
func (d *DB) DeleteFindingAttachment(findingID, id int64) (*FindingAttachment, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return nil, err
	}
	att, err := d.GetFindingAttachment(findingID, id)
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`DELETE FROM finding_attachments WHERE finding_id = $1 AND id = $2`,
		findingID, id); err != nil {
		return nil, err
	}
	return att, nil
}
