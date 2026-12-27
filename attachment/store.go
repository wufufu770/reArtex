// Package attachment 是 finding 附件的存取与自动转图（0.15.184 F-09）：截图/
// Word/Excel/PPT/PDF 上传后自动转图片进证据链——报告与详情页直接看图，不用
// 下载原文件再打开；转换失败原附件保留、错误可见，不丢证据。
//
// 目录纪律：字节按 finding_id 分目录落盘（<dir>/<finding_id>/<sha256>），行内
// 元数据归 db.finding_attachments。文件名清洗（拒绝穿越/分隔符/控制字符——
// pathguard 的「解析真实路径后再比对」口径落到 Resolve：取回路径必须仍在该
// finding 目录内）。类型 allowlist + 单文件/单 finding 配额在 Save 强制。
package attachment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/Autumn-27/artex/db"
)

// 配额默认值（卡面口径）：单文件 50MB、单 finding 附件总量 200MB。
const (
	MaxFileSizeDefault    = 50 << 20
	MaxFindingTotalAppend = 200 << 20
)

// findingLockStripes 是进程内按 findingID 分片的互斥路数（固定上界，无无界 map 增长）。
const findingLockStripes = 64

// findingLocks 让同一 finding 的 Save/Delete 串行：消除「并发预检都看到旧 used ⇒
// 同时放行」穿透 MaxFindingTotal 的窗口，也避免 Delete 的 SHA 引用对账与 Save 落盘
// 竞争。跨进程并发仍需 DB 侧事务预占兜底（本进程内互斥的已知局限）。
var findingLocks [findingLockStripes]sync.Mutex

func lockFinding(findingID int64) *sync.Mutex {
	return &findingLocks[uint64(findingID)%findingLockStripes]
}

// 可区分错误：allowlist 拒绝 / 配额超限 / 文件名非法 / 同名冲突——调用方
// （端点）按错误类型映射 415/413/400/409，不靠字符串匹配。
var (
	ErrTypeNotAllowed = errors.New("附件类型不在允许清单")
	ErrTooLarge       = errors.New("附件超过单文件上限")
	ErrQuotaExceeded  = errors.New("附件总量超过单 finding 上限")
	ErrBadName        = errors.New("文件名非法")
	ErrDuplicateName  = errors.New("同名附件已存在")
)

// Store 是 finding 附件存取层。MaxFileSize/MaxFindingTotal 可注入（测试用
// 小配额），零值 = 默认。
type Store struct {
	DB              *db.DB
	Dir             string
	MaxFileSize     int64
	MaxFindingTotal int64
}

// New 返回以 dir 为根的附件存取层（目录惰性创建）。
func New(pg *db.DB, dir string) *Store {
	return &Store{DB: pg, Dir: dir, MaxFileSize: MaxFileSizeDefault, MaxFindingTotal: MaxFindingTotalAppend}
}

// KindByExt 按扩展名分类（allowlist 单源）：余者返回空串=不在清单。
// .jpg/.jpeg 归 image；.doc/.docx 归 word；.xls/.xlsx 归 excel；.ppt/.pptx
// 归 ppt；.pdf 归 pdf；.png 归 image。
func KindByExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg":
		return "image"
	case ".doc", ".docx":
		return "word"
	case ".xls", ".xlsx":
		return "excel"
	case ".ppt", ".pptx":
		return "ppt"
	case ".pdf":
		return "pdf"
	}
	return ""
}

// SanitizeName 文件名清洗：拒绝目录分隔符/相对段/控制字符/空名，限 255 字节
// （卡面「../../etc/passwd 被清洗/拒绝」——这里选拒绝：清洗改名会让证据名与
// 操作者所见不一致，拒绝更诚实）。
func SanitizeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("%w: 文件名为空", ErrBadName)
	}
	if len(name) > 255 {
		return "", fmt.Errorf("%w: 文件名超 255 字节", ErrBadName)
	}
	if strings.ContainsAny(name, "/\\") || name == "." || name == ".." ||
		strings.Contains(name, "..") {
		return "", fmt.Errorf("%w: %q 含路径分隔符或相对段", ErrBadName, name)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: %q 含控制字符", ErrBadName, name)
		}
	}
	return name, nil
}

// findingDir 某 finding 的附件目录。
func (s *Store) findingDir(findingID int64) string {
	return filepath.Join(s.Dir, fmt.Sprint(findingID))
}

// fileFor 附件字节路径：<dir>/<finding_id>/<sha256>（内容寻址于 finding 目录
// 内——同名不同字节并存由 sha 区分，DB 行 UNIQUE(name) 管名字唯一）。
func (s *Store) fileFor(findingID int64, shaHex string) string {
	return filepath.Join(s.findingDir(findingID), shaHex)
}

// Save 存附件：清洗文件名 → 类型 allowlist → 限额读入（边读边算 sha/字节，
// 超单文件上限即断）→ 配额预检 → 落盘 → 元数据落库。返回带 id 的元数据。
func (s *Store) Save(ctx context.Context, findingID int64, name string, r io.Reader) (*db.FindingAttachment, error) {
	name, err := SanitizeName(name)
	if err != nil {
		return nil, err
	}
	kind := KindByExt(name)
	if kind == "" {
		return nil, fmt.Errorf("%w: %s", ErrTypeNotAllowed, filepath.Ext(name))
	}
	// 同 finding 串行：配额预检 + 落盘 + DB 行插入全程在锁内，防并发预检穿透。
	mu := lockFinding(findingID)
	mu.Lock()
	defer mu.Unlock()
	// 同名预检先于一切写盘动作（并发窗口由 UNIQUE 约束兜底再拒一次）。
	if exists, err := s.DB.HasFindingAttachment(findingID, name); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("%w: %s 已存在", ErrDuplicateName, name)
	}
	maxFile := s.MaxFileSize
	if maxFile <= 0 {
		maxFile = MaxFileSizeDefault
	}
	maxTotal := s.MaxFindingTotal
	if maxTotal <= 0 {
		maxTotal = MaxFindingTotalAppend
	}
	// 配额预检（存量 + 本文件）。
	used, err := s.DB.SumFindingAttachmentSize(findingID)
	if err != nil {
		return nil, err
	}
	if used >= maxTotal {
		return nil, fmt.Errorf("%w: 已用 %d / %d 字节", ErrQuotaExceeded, used, maxTotal)
	}
	// 边读边算：超限即断（不把 60MB 读完再拒）。
	h := sha256.New()
	limited := io.LimitReader(r, maxFile+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxFile {
		return nil, fmt.Errorf("%w: 上限 %d 字节", ErrTooLarge, maxFile)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.Write(raw)
	shaHex := hex.EncodeToString(h.Sum(nil))
	size := int64(len(raw))
	if used+size > maxTotal {
		return nil, fmt.Errorf("%w: 已用 %d + 本文件 %d > %d 字节", ErrQuotaExceeded, used, size, maxTotal)
	}
	// 落盘（原子：临时文件 + rename）。
	fdir := s.findingDir(findingID)
	if err := os.MkdirAll(fdir, 0o755); err != nil {
		return nil, err
	}
	dst := s.fileFor(findingID, shaHex)
	if _, err := os.Stat(dst); err != nil {
		// 唯一临时文件：并发同内容 Save 不共用固定 .tmp（否则互相覆盖/重命名竞态）。
		tmp, err := os.CreateTemp(fdir, "."+shaHex+".*.tmp")
		if err != nil {
			return nil, err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(raw); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return nil, err
		}
		if err := tmp.Chmod(0o644); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return nil, err
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return nil, err
		}
		if err := os.Rename(tmpName, dst); err != nil {
			os.Remove(tmpName)
			return nil, err
		}
	}
	// 元数据落库（同名冲突 = 显式拒绝，不覆盖；PG 唯一约束 SQLSTATE 23505
	// 映射成类型化错误，端点据此回 409）。
	att, err := s.DB.InsertFindingAttachment(db.InsertFindingAttachmentInput{
		FindingID: findingID, Name: name, SHA256: shaHex, Size: size, Kind: kind,
	})
	if err != nil {
		if strings.Contains(err.Error(), "23505") {
			return nil, fmt.Errorf("%w: %s 已存在", ErrDuplicateName, name)
		}
		return nil, err
	}
	return att, nil
}

// List 列某 finding 的附件（新→旧）。
func (s *Store) List(ctx context.Context, findingID int64) ([]db.FindingAttachment, error) {
	return s.DB.ListFindingAttachments(findingID)
}

// Resolve 按名取回附件：DB 查行 → 组路径 → 校验真实路径仍在该 finding 目录
// 内（pathguard 口径）→ 返回路径与元数据。名字不在库里 = 不存在，绝不按名拼
// 路径碰磁盘。
func (s *Store) Resolve(ctx context.Context, findingID int64, name string) (string, *db.FindingAttachment, error) {
	name, err := SanitizeName(name)
	if err != nil {
		return "", nil, err
	}
	atts, err := s.DB.ListFindingAttachments(findingID)
	if err != nil {
		return "", nil, err
	}
	for i := range atts {
		if atts[i].Name == name {
			path := s.fileFor(findingID, atts[i].SHA256)
			// 真实路径复核：clean 后必须仍在 finding 目录内。
			absRoot, err := filepath.Abs(s.findingDir(findingID))
			if err != nil {
				return "", nil, err
			}
			absPath, err := filepath.Abs(path)
			if err != nil {
				return "", nil, err
			}
			if absPath != absRoot && !strings.HasPrefix(absPath, absRoot+string(filepath.Separator)) {
				return "", nil, fmt.Errorf("路径越界拒绝: %s", name)
			}
			return path, &atts[i], nil
		}
	}
	return "", nil, os.ErrNotExist
}

// Delete 删附件行与字节文件；同 finding 不同名同字节的附件共享
// <finding_id>/<sha256> 文件，仅当该 (finding_id, sha256) 已不再被任何附件行
// 引用时才移除字节文件（与 Orphans 的 SHA 引用集对账口径一致），避免误删存活
// 附件的字节。render_images 的页图不删（证据链不断，卡面验收）。
func (s *Store) Delete(ctx context.Context, findingID, id int64) error {
	mu := lockFinding(findingID)
	mu.Lock()
	defer mu.Unlock()
	att, err := s.DB.DeleteFindingAttachment(findingID, id)
	if err != nil {
		return err
	}
	atts, err := s.DB.ListFindingAttachments(findingID)
	if err != nil {
		return err
	}
	for _, a := range atts {
		if a.SHA256 == att.SHA256 {
			return nil // 仍有行引用共享内容寻址文件
		}
	}
	if err := os.Remove(s.fileFor(findingID, att.SHA256)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Orphans 列磁盘有、库里无的孤儿文件（GC 对账口；只报告不动手删——清理是
// 显式动作，不藏在查询里）。
func (s *Store) Orphans(ctx context.Context, findingID int64) ([]string, error) {
	entries, err := os.ReadDir(s.findingDir(findingID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	atts, err := s.DB.ListFindingAttachments(findingID)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(atts))
	for _, a := range atts {
		known[a.SHA256] = true
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !known[e.Name()] {
			out = append(out, filepath.Join(s.findingDir(findingID), e.Name()))
		}
	}
	return out, nil
}
