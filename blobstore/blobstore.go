// Package blobstore 提供统一的内容寻址大输出存储（架构交付任务 1.1）。
//
// 物理布局只读复用 traffic 的 <root>/_blobs/sha256/<h[:2]>/<h>.bin（0700/0600、
// O_CREATE|O_EXCL|O_NOFOLLOW、逐段 Lstat 拒绝软链），不重写 traffic / renderstore /
// evidence 三套既有物理存储；逻辑归属与单任务配额落在 PostgreSQL 的
// (task_id, blob_hash) 引用表（db/schema_blobstore.sql）。
//
// 唯一真相源是 (task_id, blob_hash)：所有 ReadSlice / Search 必须携带有效任务身份
// 并通过归属校验，同内容不同任务只落一份物理文件但产生两条逻辑引用。
package blobstore

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// BlobRef 是对一份已登记逻辑引用的指针。Hash 为 64 位小写 sha256。
type BlobRef struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

// Match 是 Search 的一条命中，行号为 1 基。
type Match struct {
	Line   int      `json:"line"`
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

// BlobStore 是大输出卸载与回读的统一接口（任务 1.1；任务 1.2 据此接工具）。
type BlobStore interface {
	Put(taskID int64, data []byte) (BlobRef, error)
	ReadSlice(taskID int64, ref BlobRef, startLine, endLine int) ([]byte, error)
	Search(taskID int64, ref BlobRef, pattern string, contextLines int) ([]Match, error)
	GC(ctx context.Context) error
}

var (
	// ErrQuotaExceeded 表示单任务存储配额不足（fail-closed）。
	ErrQuotaExceeded = errors.New("单任务 blob 存储配额超限")
	// ErrBlobOwnership 表示任务身份缺失或 (task_id, blob_hash) 归属不匹配。
	ErrBlobOwnership = errors.New("blob 不存在或不属于当前任务")
	// ErrSymlinkRefused 表示 blob 物理路径（叶或中间段）出现符号链接。
	ErrSymlinkRefused = errors.New("blob 路径拒绝符号链接")
	// ErrInvalidRef 表示引用参数非法。
	ErrInvalidRef = errors.New("blob 引用非法")
)

const (
	// DefaultQuotaBytes 是单任务默认字节配额；可由 blobstore_task_quotas 覆盖。
	DefaultQuotaBytes int64 = 256 << 20
	// MaxBlobBytes 是单次 Put 的字节硬上限。
	MaxBlobBytes int64 = 256 << 20
	// MaxReadBytes 是 ReadSlice / Search 一次读取的物理字节上限。
	MaxReadBytes int64 = 16 << 20
	// MaxLineBytes 是单行的字节上限，防止超长行打爆内存。
	MaxLineBytes = 1 << 20
	// MaxMatches 是单次 Search 的命中上限；超限直接失败而非静默截断。
	MaxMatches = 500
	// MaxContextLines 是 Search 上下文行数的上限。
	MaxContextLines = 20
)

var blobHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Store 实现 BlobStore。mu 串行化本进程的 Put 与 GC，避免「先写物理、后写
// 逻辑引用」窗口内 GC 误删刚落盘的字节；跨进程由 GC 的 TTL + 引用集合兜底
// （P1-18：请求路径失败时绝不做跨进程 os.Remove）。
type Store struct {
	Root string
	DB   *db.DB
	// TTL 仅清理超期未挂证据的临时输出；<=0 时 GC 直接拒绝（fail-closed）。
	TTL time.Duration
	// DefaultQuotaBytes 是任务无配额行时的默认单任务字节上限；<=0 ⇒ 拒绝写入。
	DefaultQuotaBytes int64
	// Now 便于测试注入时钟；nil 使用 time.Now。
	Now func() time.Time

	// Protected 可选：让宿主（如 traffic 的 SQLite blob_refs）声明某个 hash
	// 仍被外部引用，GC 必须保留其物理文件（只读复用，不重写宿主存储）。
	Protected func(hash string) (bool, error)

	mu sync.Mutex
}

// New 返回一个以 root 为物理根、以 d 为归属与配额真相源的 Store。
func New(root string, d *db.DB) *Store {
	return &Store{
		Root:              root,
		DB:                d,
		TTL:               24 * time.Hour,
		DefaultQuotaBytes: DefaultQuotaBytes,
		Now:               time.Now,
	}
}

func (s *Store) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

// checkNoSymlinkPath 参照 traffic/archive.go:254 的逐段 Lstat 口径：
// root 存在时必须是非常规软链目录，target 相对 root 的每一段（含叶）都不得是软链；
// root 尚不存在（首次 Put 前）视为无软链，由写侧先建 0700 根。
func checkNoSymlinkPath(root, target string) error {
	rootInfo, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("blob 路径根不可用 %s: %w", root, err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return ErrSymlinkRefused
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ErrInvalidRef
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlinkRefused, cur)
		}
	}
	return nil
}

func (s *Store) blobsRoot() string { return filepath.Join(s.Root, "_blobs") }

// blobPath 返回当前一级桶布局路径；同时兼容 traffic 的历史两级桶布局（只读探测）。
func (s *Store) blobPath(hash string) (string, error) {
	if !blobHashRe.MatchString(hash) {
		return "", ErrInvalidRef
	}
	sha := filepath.Join(s.blobsRoot(), "sha256")
	for _, p := range []string{
		filepath.Join(sha, hash[:2], hash+".bin"),
		filepath.Join(sha, hash[:2], hash[2:4], hash+".bin"),
	} {
		if err := checkNoSymlinkPath(s.blobsRoot(), p); err != nil {
			return "", err
		}
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrBlobOwnership, hash)
}

// hardenDir 逐级确保 0700 目录，且每级 Lstat 排除软链（不跟随 chmod）。
func hardenDir(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ErrInvalidRef
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if err := os.MkdirAll(cur, 0o700); err != nil {
			return err
		}
		st, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return ErrSymlinkRefused
		}
		if st.Mode().Perm() != 0o700 {
			if err := os.Chmod(cur, 0o700); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeBlob 按内容寻址落一份物理文件。已存在同 hash 文件时校验长度与 sha256，
// 不重写正文，只收紧权限到 0600；任何软链/非常规文件/内容不符一律拒绝。
// 唯一的 os.Remove 只针对 O_EXCL 本调用独占新建但写失败的半截文件（其 hash
// 校验必然不过，不可能已有任何逻辑引用），绝不删已完整落盘的共享物理文件。
func writeBlob(root, hash string, data []byte) (created bool, err error) {
	// 先以 0700 建好 _blobs 根（Lstat 排除预置软链），再逐段检查目标路径。
	if err := hardenDir(root, filepath.Join(root, "_blobs")); err != nil {
		return false, err
	}
	blobs := filepath.Join(root, "_blobs")
	target := filepath.Join(blobs, "sha256", hash[:2], hash+".bin")
	if err := checkNoSymlinkPath(blobs, target); err != nil {
		return false, err
	}
	if err := hardenDir(root, filepath.Dir(target)); err != nil {
		return false, err
	}
	if err := checkNoSymlinkPath(blobs, target); err != nil {
		return false, err
	}
	st, err := os.Lstat(target)
	if err == nil {
		if !st.Mode().IsRegular() {
			return false, fmt.Errorf("%w: %s", ErrSymlinkRefused, target)
		}
		if st.Mode().Perm() != 0o600 {
			if err := os.Chmod(target, 0o600); err != nil {
				return false, err
			}
		}
		if st.Size() != int64(len(data)) {
			return false, fmt.Errorf("blob %s 既有文件大小与内容不符", hash)
		}
		existing, err := os.OpenFile(target, os.O_RDONLY|openNoFollow, 0)
		if err != nil {
			return false, err
		}
		sum := sha256.New()
		_, cerr := io.Copy(sum, existing)
		existing.Close()
		if cerr != nil {
			return false, cerr
		}
		if hex.EncodeToString(sum.Sum(nil)) != hash {
			return false, fmt.Errorf("blob %s 既有文件内容与 hash 不符", hash)
		}
		return false, nil
	}
	if !os.IsNotExist(err) {
		return false, err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|openNoFollow, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(target)
		if werr != nil {
			return false, werr
		}
		return false, cerr
	}
	return true, nil
}

// Put 写一份内容寻址字节，并在同一事务内校验单任务配额、登记 (task_id, blob_hash)
// 逻辑引用。同内容同任务重复 Put 幂等（不重复计配额）。
func (s *Store) Put(taskID int64, data []byte) (BlobRef, error) {
	if s == nil || s.DB == nil {
		return BlobRef{}, errors.New("blobstore 未装配数据库")
	}
	if taskID <= 0 {
		return BlobRef{}, ErrBlobOwnership
	}
	if int64(len(data)) > MaxBlobBytes {
		return BlobRef{}, ErrQuotaExceeded
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	ref := BlobRef{Hash: hash, Size: int64(len(data))}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.DB.EnsureBlobStoreSchema(); err != nil {
		return BlobRef{}, err
	}
	// P1-18：物理文件是跨进程内容寻址共享的，逻辑引用在下面的事务才提交。
	// 本进程事务失败时不得按「本进程可见的 count(*)=0」做 os.Remove ——
	// 另一进程可能恰好在同一物理文件上提交了引用（或紧接着提交），删除会制造
	// 悬空引用。失败只丢弃本进程局部状态（created 标记），已完整落盘的物理文件
	// 统一交给 GC 按 live 集合（blobstore_refs / traffic_evidence_snapshots /
	// Protected）+ TTL 回收。
	if _, err := writeBlob(s.Root, hash, data); err != nil {
		return BlobRef{}, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return BlobRef{}, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed
	// 行锁按任务串行化配额检查与写入（同时确认任务真实存在）。
	var lockID int64
	if err := tx.QueryRow(`SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&lockID); err != nil {
		return BlobRef{}, err
	}
	var already int
	if err := tx.QueryRow(`SELECT 1 FROM blobstore_refs WHERE task_id=$1 AND blob_hash=$2`, taskID, hash).Scan(&already); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return BlobRef{}, err
	}
	delta := ref.Size
	if already == 1 {
		delta = 0 // 同任务同内容幂等，不重复计配额
	}
	var used int64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(byte_size),0) FROM blobstore_refs WHERE task_id=$1`, taskID).Scan(&used); err != nil {
		return BlobRef{}, err
	}
	// P2-40：注释声明 <=0 拒绝写入；直接构造结构体时不得静默回落 256MB（fail-open）。
	// 需要默认配额的调用方应走 New()（它会显式赋 DefaultQuotaBytes）。
	if s.DefaultQuotaBytes <= 0 {
		return BlobRef{}, ErrQuotaExceeded
	}
	quota := s.DefaultQuotaBytes
	var dbQuota sql.NullInt64
	if err := tx.QueryRow(`SELECT quota_bytes FROM blobstore_task_quotas WHERE task_id=$1`, taskID).Scan(&dbQuota); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return BlobRef{}, err
	}
	if dbQuota.Valid {
		quota = dbQuota.Int64
	}
	if quota <= 0 || used+delta > quota {
		return BlobRef{}, ErrQuotaExceeded
	}
	now := s.now()
	if _, err := tx.Exec(`INSERT INTO blobstore_refs(task_id,blob_hash,byte_size,state,unreferenced_at,created_at)
VALUES($1,$2,$3,'temp',$4,$4) ON CONFLICT (task_id, blob_hash) DO NOTHING`,
		taskID, hash, ref.Size, now); err != nil {
		return BlobRef{}, err
	}
	if err := tx.Commit(); err != nil {
		return BlobRef{}, err
	}
	return ref, nil
}

// checkOwnership 是 ReadSlice / Search / AttachEvidence 的强制归属门：
// 无任务身份、hash 非法或 (task_id, blob_hash) 无记录/大小不符一律拒绝。
func (s *Store) checkOwnership(taskID int64, ref BlobRef) error {
	if s == nil || s.DB == nil {
		return errors.New("blobstore 未装配数据库")
	}
	if taskID <= 0 || !blobHashRe.MatchString(ref.Hash) || ref.Size < 0 {
		return ErrBlobOwnership
	}
	var size int64
	err := s.DB.QueryRow(`SELECT byte_size FROM blobstore_refs WHERE task_id=$1 AND blob_hash=$2`,
		taskID, ref.Hash).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBlobOwnership
	}
	if err != nil {
		return err
	}
	if size != ref.Size {
		return ErrBlobOwnership
	}
	return nil
}

// openBlob 逐段 Lstat 排除软链后以 O_NOFOLLOW 打开物理文件。
func (s *Store) openBlob(hash string) (*os.File, error) {
	p, err := s.blobPath(hash)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrInvalidRef
	}
	return f, nil
}

// readLines 流式读取文本行（去行尾 \r），受 MaxLineBytes / MaxReadBytes 约束。
func readLines(f *os.File) ([]string, bool, error) {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), MaxLineBytes)
	lines := []string{}
	var total int64
	for sc.Scan() {
		line := sc.Text()
		total += int64(len(line)) + 1
		if total > MaxReadBytes {
			return nil, false, fmt.Errorf("blob 超出单次读取上限 %d 字节", MaxReadBytes)
		}
		lines = append(lines, strings.TrimSuffix(line, "\r"))
	}
	if err := sc.Err(); err != nil {
		return nil, false, err
	}
	// Scanner 吞掉末尾换行符；通过文件末字节还原末尾换行形态。
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	trailing := false
	if st.Size() > 0 {
		var b [1]byte
		if _, err := f.ReadAt(b[:], st.Size()-1); err != nil {
			return nil, false, err
		}
		trailing = b[0] == '\n'
	}
	return lines, trailing, nil
}

// ReadSlice 按 1 基闭区间 [startLine, endLine] 返回归属任务的 blob 行切片。
func (s *Store) ReadSlice(taskID int64, ref BlobRef, startLine, endLine int) ([]byte, error) {
	if err := s.checkOwnership(taskID, ref); err != nil {
		return nil, err
	}
	if startLine < 1 || endLine < startLine {
		return nil, fmt.Errorf("%w: 行区间 [%d,%d] 非法", ErrInvalidRef, startLine, endLine)
	}
	f, err := s.openBlob(ref.Hash)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	lines, trailing, err := readLines(f)
	if err != nil {
		return nil, err
	}
	if startLine > len(lines) {
		return []byte{}, nil
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	out := []byte(strings.Join(lines[startLine-1:endLine], "\n"))
	if len(out) > 0 && trailing && endLine == len(lines) {
		out = append(out, '\n')
	}
	return out, nil
}

// Search 在归属任务的 blob 内做正则检索，返回 1 基行号与上下文行。
func (s *Store) Search(taskID int64, ref BlobRef, pattern string, contextLines int) ([]Match, error) {
	if err := s.checkOwnership(taskID, ref); err != nil {
		return nil, err
	}
	if len(pattern) == 0 || len(pattern) > 512 {
		return nil, fmt.Errorf("%w: pattern 长度非法", ErrInvalidRef)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRef, err)
	}
	if contextLines < 0 || contextLines > MaxContextLines {
		return nil, fmt.Errorf("%w: contextLines 超出 [0,%d]", ErrInvalidRef, MaxContextLines)
	}
	f, err := s.openBlob(ref.Hash)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	lines, _, err := readLines(f)
	if err != nil {
		return nil, err
	}
	matches := []Match{}
	for i, line := range lines {
		if !re.MatchString(line) {
			continue
		}
		if len(matches) >= MaxMatches {
			return nil, fmt.Errorf("检索命中超过上限 %d，请收窄 pattern", MaxMatches)
		}
		m := Match{Line: i + 1, Text: line}
		if contextLines > 0 {
			from := i - contextLines
			if from < 0 {
				from = 0
			}
			m.Before = append([]string(nil), lines[from:i]...)
			to := i + 1 + contextLines
			if to > len(lines) {
				to = len(lines)
			}
			m.After = append([]string(nil), lines[i+1:to]...)
		}
		matches = append(matches, m)
	}
	return matches, nil
}

// AttachEvidence 将一条归属逻辑引用升级为已挂证据对象（unreferenced_at=NULL），
// TTL GC 永不回收。无归属时拒绝，不创建任何新引用。
func (s *Store) AttachEvidence(taskID int64, ref BlobRef) error {
	if err := s.checkOwnership(taskID, ref); err != nil {
		return err
	}
	res, err := s.DB.Exec(`UPDATE blobstore_refs SET state='evidence', unreferenced_at=NULL
WHERE task_id=$1 AND blob_hash=$2`, taskID, ref.Hash)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrBlobOwnership
	}
	return nil
}

// SetTaskQuota 设置单任务字节配额（0 = 无可用配额，fail-closed）。
func (s *Store) SetTaskQuota(taskID, quotaBytes int64) error {
	if s == nil || s.DB == nil || taskID <= 0 || quotaBytes < 0 {
		return errors.New("配额参数非法")
	}
	if err := s.DB.EnsureBlobStoreSchema(); err != nil {
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO blobstore_task_quotas(task_id,quota_bytes) VALUES($1,$2)
ON CONFLICT (task_id) DO UPDATE SET quota_bytes=EXCLUDED.quota_bytes, updated_at=now()`, taskID, quotaBytes)
	return err
}

// GC 只回收超过 TTL 的 temp 未引用逻辑行及其不再被任何逻辑引用/证据/宿主保护
// 的物理文件（含 Put 事务失败留下的孤儿物理文件，见 P1-18）；已挂证据对象
// （state='evidence'）与未到期临时输出一律保留。
func (s *Store) GC(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return errors.New("blobstore 未装配数据库")
	}
	if s.TTL <= 0 {
		return errors.New("blobstore TTL 非法：拒绝执行 GC")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.DB.EnsureBlobStoreSchema(); err != nil {
		return err
	}
	cutoff := s.now().Add(-s.TTL)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed
	if _, err := tx.ExecContext(ctx, `DELETE FROM blobstore_refs WHERE state='temp' AND unreferenced_at < $1`, cutoff); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	live := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT blob_hash FROM blobstore_refs`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return err
		}
		live[h] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	// 只读复用：已挂到 traffic_evidence_snapshots 的 req_hash/resp_hash 视作证据对象保护。
	var present sql.NullString
	if err := s.DB.QueryRowContext(ctx, `SELECT to_regclass('public.traffic_evidence_snapshots')::text`).Scan(&present); err != nil {
		return err
	}
	if present.Valid {
		rows, err := s.DB.QueryContext(ctx, `SELECT req_hash FROM traffic_evidence_snapshots UNION SELECT resp_hash FROM traffic_evidence_snapshots`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				rows.Close()
				return err
			}
			live[h] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	root := filepath.Join(s.blobsRoot(), "sha256")
	var buckets []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlinkRefused, p)
		}
		if d.IsDir() {
			if p != root {
				buckets = append(buckets, p)
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".bin") {
			return nil
		}
		h := strings.TrimSuffix(d.Name(), ".bin")
		if !blobHashRe.MatchString(h) || live[h] {
			return nil
		}
		if s.Protected != nil {
			protected, err := s.Protected(h)
			if err != nil {
				return err
			}
			if protected {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.ModTime().Before(cutoff) {
			return nil
		}
		return os.Remove(p)
	})
	if err != nil {
		return err
	}
	sort.Slice(buckets, func(i, j int) bool { return len(buckets[i]) > len(buckets[j]) })
	for _, b := range buckets {
		_ = os.Remove(b) // 非空目录删除失败即保留在用 blob
	}
	return nil
}

var _ BlobStore = (*Store)(nil)
