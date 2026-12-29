package db

// finding 附件元数据层（0.15.184 F-09）：字节归 attachment.Store（按 finding
// 分目录落盘），这里管行与转换状态。同 finding 文件名 UNIQUE——重传同名显式
// 拒绝不静默覆盖；附件删除只删行与字节，render_images 页图不动（证据链不断）。

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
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
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(findingAttachmentsSchemaSQL); err != nil {
		return fmt.Errorf("应用附件 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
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
//
// 归属守卫：findings.task_id 是附件任务归属的唯一权威。入参给了 TaskID 时
// 必须与 finding 所属任务一致；未给时直接从 finding 继承，绝不写进与 finding
// 冲突的任务 id。INSERT 自带 WHERE EXISTS 条件，避免读后写的归属竞态。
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
	var owner sql.NullInt64
	if err := d.QueryRow(`SELECT task_id FROM findings WHERE id=$1`, in.FindingID).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("finding %d 不存在，拒绝登记附件", in.FindingID)
		}
		return nil, fmt.Errorf("校验 finding 归属失败: %w", err)
	}
	taskID := in.TaskID
	if in.TaskID != nil {
		if !owner.Valid || owner.Int64 != *in.TaskID {
			return nil, fmt.Errorf("附件 task_id=%d 与 finding %d 所属任务不一致", *in.TaskID, in.FindingID)
		}
	} else if owner.Valid {
		v := owner.Int64
		taskID = &v
	}
	var att FindingAttachment
	var storedTaskID *int64
	err := d.QueryRow(`INSERT INTO finding_attachments (task_id, finding_id, name, sha256, size, kind)
		SELECT $1,$2,$3,$4,$5,$6
		WHERE EXISTS (SELECT 1 FROM findings f WHERE f.id=$2 AND f.task_id IS NOT DISTINCT FROM $1::bigint)
		RETURNING id, task_id, finding_id, name, sha256, size, kind, converted, convert_error, created_at`,
		taskID, in.FindingID, in.Name, in.SHA256, in.Size, in.Kind).
		Scan(&att.ID, &storedTaskID, &att.FindingID, &att.Name, &att.SHA256, &att.Size,
			&att.Kind, &att.Converted, &att.ConvertError, &att.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("登记附件失败: %w", err)
	}
	att.TaskID = storedTaskID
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
// 条件 DELETE ... RETURNING 单语句完成归属判定与删除并检查影响行数，
// 不再 Get+DELETE 两步竞态；行不存在或不属于该 finding 返回 sql.ErrNoRows。
func (d *DB) DeleteFindingAttachment(findingID, id int64) (*FindingAttachment, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return nil, err
	}
	var att FindingAttachment
	err := d.QueryRow(`DELETE FROM finding_attachments WHERE finding_id = $1 AND id = $2
		RETURNING id, task_id, finding_id, name, sha256, size, kind, converted, convert_error, created_at`,
		findingID, id).
		Scan(&att.ID, &att.TaskID, &att.FindingID, &att.Name, &att.SHA256, &att.Size,
			&att.Kind, &att.Converted, &att.ConvertError, &att.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("附件 #%d 不属于 finding %d 或已删除: %w", id, findingID, sql.ErrNoRows)
	}
	if err != nil {
		return nil, fmt.Errorf("删除附件失败: %w", err)
	}
	return &att, nil
}

// AttachmentPageInput 是一页待登记的转换结果（PNG 字节已由 renderstore 按 Hash 落盘）。
type AttachmentPageInput struct {
	Hash   string // 64 位小写 hex SHA-256
	Width  int
	Height int
	Size   int64
}

// ReplaceAttachmentPagesInput 是一次受控替换的入参。AttachmentID/TaskID 用于
// 在 db 层复核归属，禁止上层用裸 SQL 绕过校验直接写 render_images。
type ReplaceAttachmentPagesInput struct {
	FindingID    int64
	AttachmentID int64
	TaskID       *int64
	SourceName   string
	Pages        []AttachmentPageInput
}

// ReplaceAttachmentPagesResult 含新登记页的 image_id 与替换后全局无引用的旧 hash。
// StaleHashes 仅取自本 (finding_id, source_name) 的旧页图集合，供调用方在事务
// 提交成功后对 renderstore 物理字节做有界 GC；仍被任何 render_images 行引用的
// hash 绝不会出现在这里。
type ReplaceAttachmentPagesResult struct {
	ImageIDs    []int64
	StaleHashes []string
}

// maxAttachmentPagesPerReplace 是单事务可登记页数的硬上界（与 attachment 的
// maxPDFPages=50 留出余量），避免无界 INSERT 与无界后续 GC。
const maxAttachmentPagesPerReplace = 100

// validateAttachmentPageHash 与 renderstore.hashPath 同口径：64 位小写 hex。
func validateAttachmentPageHash(hash string) error {
	if len(hash) != 64 {
		return fmt.Errorf("页图 hash 非法：长度 %d", len(hash))
	}
	if _, err := hex.DecodeString(hash); err != nil || strings.ToLower(hash) != hash {
		return fmt.Errorf("页图 hash 非法：不是 64 位小写 hex")
	}
	return nil
}

// ReplaceAttachmentPages 在单事务内替换某 (finding_id, source_name) 的全部
// attachment_page 索引行：先按 findings.task_id 与 finding_attachments 行复核归属
// （与 InsertFindingAttachment 同口径），再删旧插新，最后按 DB 现存 render_images
// 全局引用集合算出无引用的旧 hash。任一失败整体回滚；WithEvidenceTx 的事务级咨询
// 锁串行化并发替换与 GC 引用判定，避免重复转换产生半套行或误删共享字节。
func (d *DB) ReplaceAttachmentPages(ctx context.Context, in ReplaceAttachmentPagesInput) (*ReplaceAttachmentPagesResult, error) {
	if err := d.ensureFindingAttachmentsSchema(); err != nil {
		return nil, err
	}
	if err := d.ensureRenderImagesSchema(); err != nil {
		return nil, err
	}
	if in.FindingID <= 0 || in.AttachmentID <= 0 || in.SourceName == "" {
		return nil, fmt.Errorf("finding_id / attachment_id / source_name 必填")
	}
	if len(in.Pages) == 0 || len(in.Pages) > maxAttachmentPagesPerReplace {
		return nil, fmt.Errorf("附件页数量非法：%d", len(in.Pages))
	}
	for i, pg := range in.Pages {
		if err := validateAttachmentPageHash(pg.Hash); err != nil {
			return nil, fmt.Errorf("第 %d 页: %w", i+1, err)
		}
		if pg.Width <= 0 || pg.Height <= 0 || pg.Size < 0 {
			return nil, fmt.Errorf("第 %d 页尺寸/体积非法：%dx%d %d", i+1, pg.Width, pg.Height, pg.Size)
		}
	}
	// findings.task_id 是任务归属的唯一权威；与 InsertFindingAttachment 一致。
	var owner sql.NullInt64
	if err := d.QueryRowContext(ctx, `SELECT task_id FROM findings WHERE id=$1`, in.FindingID).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("finding %d 不存在，拒绝登记附件页图", in.FindingID)
		}
		return nil, fmt.Errorf("校验 finding 归属失败: %w", err)
	}
	taskID := in.TaskID
	if in.TaskID != nil {
		if !owner.Valid || owner.Int64 != *in.TaskID {
			return nil, fmt.Errorf("附件 task_id=%d 与 finding %d 所属任务不一致", *in.TaskID, in.FindingID)
		}
	} else if owner.Valid {
		v := owner.Int64
		taskID = &v
	}

	res := &ReplaceAttachmentPagesResult{ImageIDs: make([]int64, 0, len(in.Pages))}
	err := d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		// 附件行必须真实属于该 finding 且同名，排除跨 finding 借用 id/名字写入。
		var owned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM finding_attachments a
			JOIN findings f ON f.id = a.finding_id
			WHERE a.id=$1 AND a.finding_id=$2 AND a.name=$3
			  AND f.task_id IS NOT DISTINCT FROM $4::bigint)`,
			in.AttachmentID, in.FindingID, in.SourceName, taskID).Scan(&owned); err != nil {
			return fmt.Errorf("校验附件归属失败: %w", err)
		}
		if !owned {
			return fmt.Errorf("附件 #%d/%s 不属于 finding %d 或归属不一致，拒绝登记页图",
				in.AttachmentID, in.SourceName, in.FindingID)
		}
		// 旧 hash 集合严格限于本 (finding_id, source_name) 的 attachment_page 行。
		oldRows, err := tx.QueryContext(ctx, `SELECT DISTINCT hash FROM render_images
			WHERE finding_id=$1 AND source_name=$2 AND kind=$3`,
			in.FindingID, in.SourceName, RenderImageAttachmentPage)
		if err != nil {
			return fmt.Errorf("读取旧附件页图 hash 失败: %w", err)
		}
		var oldHashes []string
		for oldRows.Next() {
			var h string
			if err := oldRows.Scan(&h); err != nil {
				oldRows.Close()
				return err
			}
			oldHashes = append(oldHashes, h)
		}
		if err := oldRows.Err(); err != nil {
			oldRows.Close()
			return err
		}
		oldRows.Close()

		if _, err := tx.ExecContext(ctx, `DELETE FROM render_images
			WHERE finding_id=$1 AND source_name=$2 AND kind=$3`,
			in.FindingID, in.SourceName, RenderImageAttachmentPage); err != nil {
			return fmt.Errorf("清理旧附件页图索引失败: %w", err)
		}
		for i, pg := range in.Pages {
			var id int64
			err := tx.QueryRowContext(ctx, `INSERT INTO render_images
				(finding_id, kind, side, snapshot_id, summary, hash, width, height, size, page, source_name)
				SELECT $1,$2,'','',$3,$4,$5,$6,$7,$8,$9
				WHERE EXISTS (SELECT 1 FROM findings f WHERE f.id=$1 AND f.task_id IS NOT DISTINCT FROM $10::bigint)
				RETURNING id`,
				in.FindingID, RenderImageAttachmentPage,
				fmt.Sprintf("附件 %s 第 %d 页", in.SourceName, i+1),
				pg.Hash, pg.Width, pg.Height, pg.Size, i+1, in.SourceName, taskID).Scan(&id)
			if err != nil {
				return fmt.Errorf("登记渲染图失败: %w", err)
			}
			if id <= 0 {
				return fmt.Errorf("登记渲染图返回非法 image_id=%d", id)
			}
			res.ImageIDs = append(res.ImageIDs, id)
		}
		// 全局引用集合：同 hash 可被其它 finding 的页图或 annotation 共用，
		// 只有 render_images 中彻底无引用的旧 hash 才允许调用方 GC 字节。
		if len(oldHashes) > 0 {
			refRows, err := tx.QueryContext(ctx, `SELECT DISTINCT hash FROM render_images WHERE hash = ANY($1::text[])`, oldHashes)
			if err != nil {
				return fmt.Errorf("查询页图引用失败: %w", err)
			}
			referenced := make(map[string]bool, len(oldHashes))
			for refRows.Next() {
				var h string
				if err := refRows.Scan(&h); err != nil {
					refRows.Close()
					return err
				}
				referenced[h] = true
			}
			if err := refRows.Err(); err != nil {
				refRows.Close()
				return err
			}
			refRows.Close()
			for _, h := range oldHashes {
				if !referenced[h] {
					res.StaleHashes = append(res.StaleHashes, h)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// RenderImageHashReferenced 复核 render_images 中是否仍有行引用该 hash
// （物理 GC 前的二次闸，避免提交后新引用把字节带走）。
func (d *DB) RenderImageHashReferenced(hash string) (bool, error) {
	if err := validateAttachmentPageHash(hash); err != nil {
		return false, err
	}
	var exists bool
	err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM render_images WHERE hash=$1)`, hash).Scan(&exists)
	return exists, err
}
