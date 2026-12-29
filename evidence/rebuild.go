// 3B CAS blob 索引可重建：扫描 blobs/<hash[:2]>/<hash>.bin，逐文件重算 SHA-256
// 与长度，比对 DB 引用（若提供只读查询器），报告孤儿 / 损坏 / 缺失，并在非 dry-run
// 时仅追加可安全重建的本地索引条目（index.jsonl）。
// 绝不删除任何 blob；绝不覆盖已有有效索引行；不新增 DDL；不接任务/凭据/工具执行。
package evidence

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// BlobIndexName 是 CAS 目录内的只读可追加索引文件名（每行一条 JSON）。
const BlobIndexName = "index.jsonl"

// maxBlobIndexLineBytes 是索引单行长度上界；超长行记 index_invalid 继续核查，
// 不让一行毒数据使整次重建失败。
const maxBlobIndexLineBytes = 1024 * 1024

// blobIndexMu 串行化「读索引 → 计算 additions → 仅追加」临界区：
// O_APPEND 只保证单次 write 不撕裂，不保证并发重建不会算出重复 additions
// 并追加重复索引行（读-判-写 TOCTOU）。进程内单锁消除同进程重复追加。
var blobIndexMu sync.Mutex

// BlobIndexEntry 是经 SHA-256 与长度复核后的一条本地 CAS 索引。
type BlobIndexEntry struct {
	Hash       string `json:"hash"`
	Size       int64  `json:"size"`
	Shard      string `json:"shard"`
	VerifiedAt string `json:"verified_at"`
}

// RebuildIssue 是一条孤儿 / 损坏 / 缺失 / 索引异常记录（全部只报告、不处置）。
type RebuildIssue struct {
	Kind       string `json:"kind"` // corrupt | missing | orphan | length_mismatch | index_invalid
	Hash       string `json:"hash,omitempty"`
	Path       string `json:"path,omitempty"`
	Detail     string `json:"detail"`
	ActualHash string `json:"actual_hash,omitempty"`
	Size       int64  `json:"size,omitempty"`
	DBRefs     int    `json:"db_refs,omitempty"`
}

// RebuildReport 是一次扫描 +（可选）索引补全的结构化报告。
type RebuildReport struct {
	Root           string
	DryRun         bool
	DBAvailable    bool
	DBRefRows      int
	DBRefHashes    int
	Scanned        int
	Skipped        int
	Valid          int
	Referenced     int
	Orphan         int
	Corrupt        int
	LengthMismatch int
	Missing        int
	IndexPath      string
	IndexExisting  int
	IndexKept      int
	IndexAdded     int
	IndexInvalid   int
	IndexTotal     int
	Issues         []RebuildIssue
	GeneratedAt    time.Time
}

type scannedBlob struct {
	Hash       string
	Path       string
	Size       int64
	ActualHash string
	Err        error
}

// VerifyAndRebuildIndex 是纯本地入口：不连 DB（DB 引用比对未启用），
// dryRun=true 时只输出报告不写任何文件；dryRun=false 时仅追加缺失的索引条目。
func VerifyAndRebuildIndex(root string, dryRun bool) (*RebuildReport, error) {
	return VerifyAndRebuildIndexWithRefs(context.Background(), root, dryRun, nil)
}

// VerifyAndRebuildIndexWithDB 使用只读查询器加载 traffic_evidence_snapshots 的
// blob 引用后执行核查；q 为 nil 时退化为纯本地扫描。
func VerifyAndRebuildIndexWithDB(ctx context.Context, root string, dryRun bool, q db.BlobRefQuerier) (*RebuildReport, error) {
	if q == nil {
		return VerifyAndRebuildIndexWithRefs(ctx, root, dryRun, nil)
	}
	refs, err := db.ListTrafficSnapshotBlobRefs(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("读取证据快照 blob 引用失败: %w", err)
	}
	return VerifyAndRebuildIndexWithRefs(ctx, root, dryRun, refs)
}

// VerifyAndRebuildIndexWithRefs 允许调用方直接注入 DB 引用集合（离线复算/单测）。
// refs == nil 表示 DB 不可用，跳过引用比对；refs 为空切片表示 DB 可用且零引用。
func VerifyAndRebuildIndexWithRefs(ctx context.Context, root string, dryRun bool, refs []db.BlobRef) (*RebuildReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(root) == "" {
		return nil, ErrEmptyRoot
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("证据根目录不可用 %q: %w", absRoot, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("证据根目录不是目录: %q", absRoot)
	}
	report := &RebuildReport{
		Root:        absRoot,
		DryRun:      dryRun,
		DBAvailable: refs != nil,
		IndexPath:   filepath.Join(absRoot, "blobs", BlobIndexName),
		Issues:      []RebuildIssue{},
		GeneratedAt: time.Now().UTC(),
	}

	refCounts := map[string]int{}
	refLengths := map[string]map[int64]bool{}
	for _, ref := range refs {
		refCounts[ref.Hash]++
		if ref.Length >= 0 {
			if refLengths[ref.Hash] == nil {
				refLengths[ref.Hash] = map[int64]bool{}
			}
			refLengths[ref.Hash][ref.Length] = true
		}
	}
	report.DBRefRows = len(refs)
	report.DBRefHashes = len(refCounts)

	blobs, skipped, err := scanBlobFiles(ctx, absRoot)
	if err != nil {
		return nil, err
	}
	report.Skipped = skipped
	byHash := make(map[string]scannedBlob, len(blobs))
	for _, b := range blobs {
		byHash[b.Hash] = b
	}

	// 1) 逐文件核对 SHA-256 与长度（含 DB 声明长度）。
	lengthMismatch := map[string]bool{}
	for _, b := range blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		report.Scanned++
		dbRefs := refCounts[b.Hash]
		if b.Err != nil || b.ActualHash != b.Hash {
			report.Corrupt++
			detail := "正文 SHA-256 与文件名不一致或读取失败"
			if b.Err != nil {
				detail = b.Err.Error()
			}
			report.Issues = append(report.Issues, RebuildIssue{
				Kind: "corrupt", Hash: b.Hash, Path: b.Path, Detail: detail,
				ActualHash: b.ActualHash, Size: b.Size, DBRefs: dbRefs,
			})
			continue
		}
		report.Valid++
		if dbRefs > 0 {
			report.Referenced++
			if declared := refLengths[b.Hash]; len(declared) > 0 && !declared[b.Size] {
				report.LengthMismatch++
				lengthMismatch[b.Hash] = true
				report.Issues = append(report.Issues, RebuildIssue{
					Kind: "length_mismatch", Hash: b.Hash, Path: b.Path,
					Detail: fmt.Sprintf("文件长度 %d 与 DB 快照声明长度不一致（只报告，不写索引）", b.Size),
					Size:   b.Size, DBRefs: dbRefs,
				})
			}
		} else if report.DBAvailable {
			report.Orphan++
			report.Issues = append(report.Issues, RebuildIssue{
				Kind: "orphan", Hash: b.Hash, Path: b.Path,
				Detail: "磁盘 blob 无 DB 引用（只报告；是否回收交给 evidence.Store.Collect 的 24h 宽限）",
				Size:   b.Size, DBRefs: 0,
			})
		}
	}

	// 2) DB 引用缺失：有引用但磁盘上不存在对应 blob 文件。
	if report.DBAvailable {
		missingHashes := make([]string, 0)
		for hash := range refCounts {
			if _, ok := byHash[hash]; !ok {
				missingHashes = append(missingHashes, hash)
			}
		}
		sort.Strings(missingHashes)
		report.Missing = len(missingHashes)
		for _, hash := range missingHashes {
			path, err := hashPath(absRoot, hash)
			if err != nil {
				path = filepath.Join(absRoot, "blobs", "?")
			}
			report.Issues = append(report.Issues, RebuildIssue{
				Kind: "missing", Hash: hash, Path: path,
				Detail: "DB 引用对应的 blob 文件不存在（只报告，不删 DB 行）",
				DBRefs: refCounts[hash],
			})
		}
	}

	// 3) 索引核查与仅追加重建（读-判-写同一把锁，防并发重复索引行）。
	blobIndexMu.Lock()
	defer blobIndexMu.Unlock()
	unlock, err := lockIndexFile(report.IndexPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	entries, invalidLines, err := readBlobIndex(report.IndexPath)
	if err != nil {
		return nil, err
	}
	existing := map[string]BlobIndexEntry{}
	for _, entry := range entries {
		existing[entry.Hash] = entry
	}
	report.IndexExisting = len(entries)
	report.IndexInvalid = len(invalidLines)
	for _, line := range invalidLines {
		report.Issues = append(report.Issues, RebuildIssue{
			Kind: "index_invalid", Path: report.IndexPath, Detail: line,
		})
	}

	validBlobs := make([]scannedBlob, 0, report.Valid)
	for _, b := range blobs {
		if b.Err == nil && b.ActualHash == b.Hash && !lengthMismatch[b.Hash] {
			validBlobs = append(validBlobs, b)
		}
	}
	sort.Slice(validBlobs, func(i, j int) bool { return validBlobs[i].Hash < validBlobs[j].Hash })

	additions := make([]BlobIndexEntry, 0)
	for _, b := range validBlobs {
		entry, ok := existing[b.Hash]
		if ok {
			if entry.Size == b.Size && entry.Shard == b.Hash[:2] {
				report.IndexKept++ // 已有有效行：原样保留，绝不覆盖
			} else {
				report.IndexInvalid++
				report.Issues = append(report.Issues, RebuildIssue{
					Kind: "index_invalid", Hash: b.Hash, Path: report.IndexPath,
					Detail: fmt.Sprintf("已有索引行与磁盘 blob 不一致（size=%d, shard=%s），保留原行待人工核对", entry.Size, entry.Shard),
					Size:   b.Size,
				})
			}
			continue
		}
		additions = append(additions, BlobIndexEntry{
			Hash: b.Hash, Size: b.Size, Shard: b.Hash[:2],
			VerifiedAt: report.GeneratedAt.Format(time.RFC3339),
		})
	}
	report.IndexAdded = len(additions)
	report.IndexTotal = report.IndexKept + report.IndexAdded

	if !dryRun && len(additions) > 0 {
		if err := appendBlobIndex(report.IndexPath, additions); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// scanBlobFiles 只遍历 blobs/<两位小写十六进制>/<64位小写十六进制>.bin；
// 其它目录与符号链接一律跳过（不跟随、不读取）。
func scanBlobFiles(ctx context.Context, root string) ([]scannedBlob, int, error) {
	blobsDir := filepath.Join(root, "blobs")
	if _, err := os.Stat(blobsDir); err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	out := []scannedBlob{}
	skipped := 0
	err := filepath.WalkDir(blobsDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(blobsDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if entry.IsDir() {
			if len(parts) != 1 || !isLowerHexShard(parts[0]) {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			skipped++
			return nil
		}
		if len(parts) != 2 || !isLowerHexShard(parts[0]) || !isBlobFileName(parts[1]) {
			skipped++
			return nil
		}
		hash := strings.TrimSuffix(parts[1], ".bin")
		if hash[:2] != parts[0] {
			skipped++
			return nil
		}
		size, actual, readErr := hashBlobFile(path)
		out = append(out, scannedBlob{Hash: hash, Path: path, Size: size, ActualHash: actual, Err: readErr})
		return nil
	})
	if err != nil {
		return nil, skipped, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, skipped, nil
}

func hashBlobFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return n, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func isLowerHexShard(s string) bool {
	return len(s) == 2 && isLowerHex(s)
}

func isBlobFileName(name string) bool {
	if !strings.HasSuffix(name, ".bin") {
		return false
	}
	return len(name) == 64+len(".bin") && isLowerHex(strings.TrimSuffix(name, ".bin"))
}

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func readBlobIndex(path string) ([]BlobIndexEntry, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer f.Close()
	entries := []BlobIndexEntry{}
	invalid := []string{}
	reader := bufio.NewReader(f)
	lineNo := 0
	for {
		line, tooLong, err := readBlobIndexLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return entries, invalid, err
		}
		lineNo++
		if tooLong {
			invalid = append(invalid, fmt.Sprintf("第 %d 行超过 %d 字节上限（保留原行，不覆盖）", lineNo, maxBlobIndexLineBytes))
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry BlobIndexEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			invalid = append(invalid, fmt.Sprintf("第 %d 行 JSON 损坏（保留原行，不覆盖）", lineNo))
			continue
		}
		if len(entry.Hash) != 64 || !isLowerHex(entry.Hash) || entry.Shard != entry.Hash[:2] || entry.Size < 0 {
			invalid = append(invalid, fmt.Sprintf("第 %d 行字段非法（保留原行，不覆盖）", lineNo))
			continue
		}
		entries = append(entries, entry)
	}
	return entries, invalid, nil
}

// readBlobIndexLine 读一行（不含 \n）。超过 maxBlobIndexLineBytes 的行只标记
// tooLong 并丢弃其剩余字节（有界内存），不产生 bufio.ErrTooLong 中断整次重建。
func readBlobIndexLine(r *bufio.Reader) (string, bool, error) {
	var buf []byte
	tooLong := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(chunk) > maxBlobIndexLineBytes {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == nil {
			if tooLong {
				return "", true, nil
			}
			return strings.TrimSuffix(string(buf), "\n"), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if tooLong {
				return "", true, nil
			}
			if len(buf) == 0 {
				return "", false, io.EOF
			}
			return string(buf), false, nil
		}
		return "", false, err
	}
}

// appendBlobIndex 只追加新行：O_APPEND | O_EXCL 不使用，绝不截断或改写已有行。
func appendBlobIndex(path string, additions []BlobIndexEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, entry := range additions {
		line, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		line = append(line, '\n')
		if _, err := f.Write(line); err != nil {
			return err
		}
	}
	return f.Sync()
}

// String 输出人可读的核查报告。
func (r *RebuildReport) String() string {
	if r == nil {
		return "CAS 索引核查：无报告"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== CAS blob 索引核查（%s，dryRun=%v，DB 比对=%v）===\n",
		r.GeneratedAt.Format(time.RFC3339), r.DryRun, r.DBAvailable)
	fmt.Fprintf(&b, "根目录: %s\n", r.Root)
	fmt.Fprintf(&b, "扫描=%d（跳过非规范项=%d）；有效=%d（DB 引用=%d，孤儿=%d）；损坏=%d；长度不符=%d；DB 引用缺失=%d\n",
		r.Scanned, r.Skipped, r.Valid, r.Referenced, r.Orphan, r.Corrupt, r.LengthMismatch, r.Missing)
	if r.DBAvailable {
		fmt.Fprintf(&b, "DB 引用：%d 条快照引用 / %d 个不同 hash\n", r.DBRefRows, r.DBRefHashes)
	} else {
		b.WriteString("DB 引用：未启用（纯本地模式，跳过孤儿/缺失判定）\n")
	}
	fmt.Fprintf(&b, "索引 %s：已有=%d，有效保留=%d，待补=%d，异常行=%d，预计总数=%d\n",
		r.IndexPath, r.IndexExisting, r.IndexKept, r.IndexAdded, r.IndexInvalid, r.IndexTotal)
	if r.DryRun {
		b.WriteString("dry-run：未写任何文件；不删 blob、不覆盖已有有效行。\n")
	} else {
		fmt.Fprintf(&b, "已仅追加 %d 条缺失索引；未删任何 blob、未覆盖已有有效行。\n", r.IndexAdded)
	}
	if len(r.Issues) > 0 {
		b.WriteString("问题清单（只报告、不处置）：\n")
		for _, issue := range r.Issues {
			fmt.Fprintf(&b, "  [%s] hash=%s path=%s db_refs=%d actual=%s size=%d: %s\n",
				issue.Kind, issue.Hash, issue.Path, issue.DBRefs, issue.ActualHash, issue.Size, issue.Detail)
		}
	}
	return b.String()
}

// ErrEmptyRoot 保留给调用方做参数判空（根目录缺失时返回显式错误，不静默当成空库）。
var ErrEmptyRoot = errors.New("证据根目录不能为空")
