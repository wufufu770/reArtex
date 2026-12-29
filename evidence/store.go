// Package evidence preserves finding evidence independently of disposable traffic.
package evidence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

type Store struct {
	DB      *db.DB
	Traffic *traffic.Traffic
	Dir     string
}

func New(pg *db.DB, tr *traffic.Traffic, dir string) *Store {
	return &Store{DB: pg, Traffic: tr, Dir: dir}
}

func hashPath(dir, hash string) (string, error) {
	if len(hash) != 64 {
		return "", errors.New("invalid evidence hash")
	}
	if _, err := hex.DecodeString(hash); err != nil || strings.ToLower(hash) != hash {
		return "", errors.New("invalid evidence hash")
	}
	return filepath.Join(dir, "blobs", hash[:2], hash+".bin"), nil
}

func verifyFile(path, hash string, length int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if n != length || hex.EncodeToString(h.Sum(nil)) != hash {
		return fmt.Errorf("证据正文校验失败: %s", hash)
	}
	return nil
}

// A new body becomes visible only after a durable write. Failed SQL commits may
// leave unreferenced files; GC reaps those after a full day's grace period.
const maxEvidenceBodyBytes = 32 << 20

func (s *Store) writeBody(r io.Reader, expectedLength int64, expectedHash string) (hash string, err error) {
	// P2-26：读前按期望长度/硬上限约束，防止恶意或损坏归档先写满磁盘再校验。
	if expectedLength > maxEvidenceBodyBytes {
		return "", fmt.Errorf("正文超过单文件上限 %d 字节", maxEvidenceBodyBytes)
	}
	stage := filepath.Join(s.Dir, ".staging")
	if err = os.MkdirAll(stage, 0o700); err != nil {
		return
	}
	f, err := os.CreateTemp(stage, "body-")
	if err != nil {
		return "", err
	}
	defer func() { f.Close(); os.Remove(f.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, maxEvidenceBodyBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxEvidenceBodyBytes {
		return "", fmt.Errorf("正文超过单文件上限 %d 字节", maxEvidenceBodyBytes)
	}
	hash = hex.EncodeToString(h.Sum(nil))
	if n != expectedLength {
		return "", fmt.Errorf("正文不完整: 预期 %d 字节，读取 %d 字节", expectedLength, n)
	}
	if expectedHash != "" && expectedHash != hash {
		return "", errors.New("原始流量正文哈希不匹配")
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return "", err
	}
	if _, err = os.Stat(path); err == nil {
		if err = verifyFile(path, hash, n); err != nil {
			return "", err
		}
		// Refresh the grace period for a restored but not-yet-committed body.
		now := time.Now()
		return hash, os.Chtimes(path, now, now)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return "", err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer d.Close()
	return hash, d.Sync()
}

// StageFindingsExport freezes bindings/report versions and makes private body
// copies before the HTTP response is started. The caller owns and removes dest.
// 锁内只做必须串行的元数据快照，O(body size) 的正文拷贝移到锁外（理由见 CopySnapshots）。
func (s *Store) StageFindingsExport(ctx context.Context, findings []*db.DBFinding, dest string, copyBodies bool) error {
	var snapshots []db.TrafficEvidenceSnapshot
	if err := s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		// CARD-04：全局咨询锁内 3N 条 SQL 收敛为 3 条（版本+绑定批查 + 正文批查），
		// 字段与顺序与逐条 FindingTrafficTx 完全等价。
		ids := make([]int64, 0, len(findings))
		for _, f := range findings {
			ids = append(ids, f.ID)
		}
		traffic, err := db.FindingTrafficBatchTx(tx, ids)
		if err != nil {
			return err
		}
		for _, f := range findings {
			list := traffic[f.ID]
			f.TrafficBindings = list.Bindings
			f.TrafficCount = len(list.Bindings)
			f.EvidenceVersion = list.Version
			f.ReportEvidenceVersion = list.ReportVersion
			for _, b := range list.Bindings {
				snapshots = append(snapshots, b.Snapshot)
			}
		}
		if len(findings) > 0 {
			ph := make([]string, len(findings))
			args := make([]any, len(findings))
			for i, f := range findings {
				ph[i] = fmt.Sprintf("$%d", i+1)
				args[i] = f.ID
			}
			rows, err := tx.Query(`SELECT id, COALESCE(report,'') FROM findings WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
			if err != nil {
				return err
			}
			reports := map[int64]string{}
			for rows.Next() {
				var id int64
				var report string
				if err := rows.Scan(&id, &report); err != nil {
					rows.Close()
					return err
				}
				reports[id] = report
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, f := range findings {
				f.Report = reports[f.ID]
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if copyBodies {
		return s.copySnapshots(snapshots, dest)
	}
	return nil
}

func (s *Store) prepare(ctx context.Context, refs []db.TrafficRef) ([]db.PreparedTrafficEvidence, error) {
	refs, err := db.NormalizeTrafficRefs(refs)
	if err != nil {
		return nil, err
	}
	out := make([]db.PreparedTrafficEvidence, 0, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	ids := make([]string, len(refs))
	byID := map[string]db.TrafficRef{}
	for i, ref := range refs {
		ids[i] = ref.TrafficID
		byID[ref.TrafficID] = ref
	}
	err = s.Traffic.ReadEvidence(ctx, ids, func(e traffic.EvidenceExchange) error {
		rh, err := s.writeBody(e.Request, e.ReqLen, e.ReqHash)
		if err != nil {
			return err
		}
		ph, err := s.writeBody(e.Response, e.RespLen, e.RespHash)
		if err != nil {
			return err
		}
		v := db.TrafficEvidenceSnapshot{SourceTrafficID: e.ID, CapturedAt: e.TS, URL: e.URL, Method: e.Method, Status: e.Status, ContentType: e.ContentType,
			ReqHead: e.ReqHead, RespHead: e.RespHead, ReqHash: rh, RespHash: ph, ReqLen: e.ReqLen, RespLen: e.RespLen}
		// Raw wire bytes: normalize once here so the ID, the stored row and every
		// downstream consumer (archive, API responses) all see the same text.
		v = v.Normalize()
		v.ID = db.TrafficSnapshotID(v)
		out = append(out, db.PreparedTrafficEvidence{Ref: byID[e.ID], Snapshot: v})
		return nil
	})
	return out, err
}

func (s *Store) Record(ctx context.Context, in db.RecordFindingInput, refs []db.TrafficRef) (out *db.RecordedFinding, err error) {
	// REPRO-TOOL-1：reproduction 与 findings 行由 RecordFindingTx 在同一
	// WithEvidenceTx 事务内原子落库；任一门/去重拒绝即整体回滚，不留半截。
	// 列在老库可能缺失，事务开始前幂等补列（避免持锁期间跨连接 DDL 等待）。
	if len(bytes.TrimSpace(in.Reproduction)) > 0 {
		if err := s.DB.EnsureFindingReproductionSchema(); err != nil {
			return nil, err
		}
	}
	var verifyErr error
	err = s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		if err := db.LockTaskEvidenceTx(tx, in.TaskID); err != nil {
			return err
		}
		prepared, err := s.prepare(ctx, refs)
		if err != nil {
			return err
		}
		// DEDUP-1：root_cause_key 与 evidence_status 必须在 INSERT 之前算好并随行
		// 写入（不再 INSERT 后补 UPDATE——两次之间崩溃会永久丢 key，查重闸也拿不到
		// 时间顺序上的 key）。证据交叉验证只依赖 exploration/evidence 与事务内
		// activity，不依赖 finding id，因此可以前置到 RecordFindingTx 之前。
		// E-03（0.15.170）：验证失败不静默——错误带出事务，提交后补审计留痕
		//（状态已 fail-closed 落 'na'，审计只补「为什么 na」的出处）。
		status, verr := s.VerifyEvidenceAgainstActivity(ctx, tx, in.ExplorationID, in.Evidence)
		if verr != nil {
			verifyErr = verr
			status = "na"
		}
		in.RootCauseKey = RootCauseKeyFromEvidence(in.VulnClass, in.Evidence)
		in.EvidenceStatus = status
		out, err = s.DB.RecordFindingTx(ctx, tx, in, prepared)
		if err != nil {
			return err
		}
		return nil
	})
	if err == nil && verifyErr != nil {
		payload, _ := json.Marshal(map[string]any{
			"finding_id": out.FindingID, "exploration_id": in.ExplorationID, "error": verifyErr.Error(),
		})
		_, _ = s.DB.AppendAuditEvent(db.AuditEvent{
			Actor: "platform", Action: "evidence_verify_failed", Source: "server",
			ToolName: "report_finding",
			Reason:   "evidence 交叉验证失败，fail-closed 记 na（不阻塞落库）",
			Payload:  payload,
		})
	}
	return
}

func (s *Store) Bind(ctx context.Context, findingID int64, refs []db.TrafficRef) (out *db.FindingTraffic, err error) {
	err = s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		if err := db.LockFindingEvidenceTx(tx, findingID, nil); err != nil {
			return err
		}
		prepared, err := s.prepare(ctx, refs)
		if err != nil {
			return err
		}
		if err = db.AddFindingTrafficTx(tx, findingID, prepared); err != nil {
			return err
		}
		out, err = db.FindingTrafficTx(tx, findingID)
		return err
	})
	return
}

func (s *Store) WithBinding(ctx context.Context, findingID, bindingID int64, fn func(db.FindingTrafficBinding) error) error {
	return s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		list, err := db.FindingTrafficTx(tx, findingID)
		if err != nil {
			return err
		}
		for _, b := range list.Bindings {
			if b.ID == bindingID {
				return fn(b)
			}
		}
		return db.ErrEvidenceNotFound
	})
}

// Binding resolves one binding's metadata under the evidence lock and releases
// the lock before returning. Callers that then stream a body to a client must
// use this instead of WithBinding: verifyFile+io.Copy is O(body size), so a
// large download (or a slow client) holding WithEvidenceTx would block every
// evidence write process-wide. Reading the blob afterwards is safe — blobs are
// content-addressed and GC only reaps unreferenced files after a 24h grace
// period, and an already-open fd survives an unlink regardless.
func (s *Store) Binding(ctx context.Context, findingID, bindingID int64) (db.FindingTrafficBinding, error) {
	var out db.FindingTrafficBinding
	err := s.WithBinding(ctx, findingID, bindingID, func(b db.FindingTrafficBinding) error {
		out = b
		return nil
	})
	return out, err
}

// OpenBody may be called without holding the evidence lock; see Binding.
func (s *Store) OpenBody(snapshot db.TrafficEvidenceSnapshot, side string) (*os.File, int64, error) {
	hash, length := snapshot.ReqHash, snapshot.ReqLen
	if side == "response" {
		hash, length = snapshot.RespHash, snapshot.RespLen
	} else if side != "request" {
		return nil, 0, errors.New("side 必须为 request 或 response")
	}
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return nil, 0, err
	}
	// P2-24：单 fd 完成常规文件/长度/哈希校验并 Seek(0)，消除
	// verifyFile → 二次 os.Open 的 TOCTOU 窗口。
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("证据正文不是常规文件: %s", hash)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil || n != length || hex.EncodeToString(h.Sum(nil)) != hash {
		f.Close()
		return nil, 0, fmt.Errorf("证据正文校验失败: %s", hash)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, length, nil
}

// CopySnapshots is used by both report downloads and portable task archives.
// The destination owns real copies, never links into either disposable store.
// 正文拷贝是 O(body size) 的重 IO，刻意不占全局 advisory lock：blob 内容寻址、
// 逐份 verifyFile 校验，GC 只在 24h 宽限期后回收未引用文件，已打开的 fd 也不受
// unlink 影响；锁内仅保留必须串行的元数据/索引操作（写入、批查、回收标记）。
func (s *Store) CopySnapshots(_ context.Context, snapshots []db.TrafficEvidenceSnapshot, dest string) error {
	return s.copySnapshots(snapshots, dest)
}

func (s *Store) copySnapshots(snapshots []db.TrafficEvidenceSnapshot, dest string) error {
	for _, v := range snapshots {
		for _, side := range []string{"request", "response"} {
			if err := func() error {
				f, length, err := s.OpenBody(v, side)
				if err != nil {
					return err
				}
				defer f.Close()
				hash := v.ReqHash
				if side == "response" {
					hash = v.RespHash
				}
				target, err := hashPath(dest, hash)
				if err != nil {
					return err
				}
				if err = os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
					return err
				}
				out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
				if os.IsExist(err) {
					return verifyFile(target, hash, length)
				}
				if err != nil {
					return err
				}
				_, copyErr := io.Copy(out, f)
				syncErr := out.Sync()
				closeErr := out.Close()
				return errors.Join(copyErr, syncErr, closeErr)
			}(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) InstallSnapshots(ctx context.Context, snapshots []db.TrafficEvidenceSnapshot, source string) error {
	return s.WithInstalledSnapshots(ctx, snapshots, source, func() error { return nil })
}

// WithInstalledSnapshots pins installed bodies until the metadata restore finishes.
// The callback must not acquire another evidence advisory lock.
const (
	maxEvidenceSnapshots   = 1000
	maxEvidenceTotalBytes  = 256 << 20
)

func (s *Store) WithInstalledSnapshots(ctx context.Context, snapshots []db.TrafficEvidenceSnapshot, source string, restore func() error) error {
	// P2-26：条目数/总字节上限前置校验，拒绝恶意或损坏归档打满磁盘。
	if len(snapshots) > maxEvidenceSnapshots {
		return fmt.Errorf("归档证据快照数 %d 超过上限 %d", len(snapshots), maxEvidenceSnapshots)
	}
	var total int64
	for _, v := range snapshots {
		total += v.ReqLen + v.RespLen
		if total > maxEvidenceTotalBytes {
			return fmt.Errorf("归档证据总字节超过上限 %d", maxEvidenceTotalBytes)
		}
	}
	return s.DB.WithEvidenceTx(ctx, func(*sql.Tx) error {
		for _, v := range snapshots {
			if v.ID != db.TrafficSnapshotID(v) {
				return errors.New("归档证据快照元数据哈希不匹配")
			}
			for _, body := range []struct {
				hash   string
				length int64
			}{{v.ReqHash, v.ReqLen}, {v.RespHash, v.RespLen}} {
				if err := func() error {
					path, err := hashPath(source, body.hash)
					if err != nil {
						return err
					}
					f, err := os.Open(path)
					if err != nil {
						return err
					}
					defer f.Close()
					_, err = s.writeBody(f, body.length, body.hash)
					return err
				}(); err != nil {
					return err
				}
			}
		}
		return restore()
	})
}

// Collect 在全局 advisory lock 内仅做必须串行的 SQL 元数据/引用索引操作，
// 目录遍历与文件删除移出锁外：24h 宽限期内未修改的文件才回收，而 writeBody
// 在锁内写入并刷新既有 blob 的 mtime，因此锁外清扫不会误删并发入库/恢复的正文。
func (s *Store) Collect(ctx context.Context, now time.Time) error {
	var refs map[string]bool
	if err := s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE traffic_evidence_snapshots s SET unreferenced_at=$1
WHERE unreferenced_at IS NULL AND NOT EXISTS(SELECT 1 FROM finding_traffic_bindings b WHERE b.snapshot_id=s.id)`, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM traffic_evidence_snapshots s WHERE unreferenced_at<$1
AND NOT EXISTS(SELECT 1 FROM finding_traffic_bindings b WHERE b.snapshot_id=s.id)`, now.Add(-24*time.Hour)); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT req_hash FROM traffic_evidence_snapshots UNION SELECT resp_hash FROM traffic_evidence_snapshots`)
		if err != nil {
			return err
		}
		refs = map[string]bool{}
		for rows.Next() {
			var hash string
			if err := rows.Scan(&hash); err != nil {
				rows.Close()
				return err
			}
			refs[hash] = true
		}
		err = rows.Err()
		rows.Close()
		return err
	}); err != nil {
		return err
	}
	for _, root := range []string{filepath.Join(s.Dir, "blobs"), filepath.Join(s.Dir, ".staging")} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			// 只回收符合 evidence/rebuild.go:350 命名口径的 blob（64hex + ".bin"）：
			// 显式排除 CAS 索引 BlobIndexName（index.jsonl），且绝不碰 .staging 临时
			// 文件或其它非 blob 产物，避免离线重建的索引 24h 后被静默删掉。
			if entry.Name() == BlobIndexName || !isBlobFileName(entry.Name()) {
				return nil
			}
			if refs[strings.TrimSuffix(entry.Name(), ".bin")] {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if now.Sub(info.ModTime()) < 24*time.Hour {
				return nil
			}
			return os.Remove(path)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) RunGC(ctx context.Context) {
	timer := time.NewTicker(time.Hour)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-timer.C:
			if err := s.Collect(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("[evidence] cleanup failed: %v", err)
			}
		}
	}
}

// ── 证据交叉验证 + root_cause 标记（0.15.35，批次 G1）─────────────────────────

// VerifyEvidenceAgainstActivity 把 finding.evidence 的证据行与活动流里最近的
// 工具输出做逐字比对：任一证据行（≥8 字符非空白行，规范化空白后）作为子串
// 出现在真实 tool_result 输出中 = verified。返回 verified / unverified / na：
//   - verified：至少一行命中（证据与实际执行输出对得上）；
//   - unverified：活动流有输出但没有任何证据行命中（声称的输出没发生过）；
//   - na：无可解析证据行 / 活动流为空（无任务上下文或尚未执行）。
func (s *Store) VerifyEvidenceAgainstActivity(ctx context.Context, tx *sql.Tx, explorationID int64, evidence string) (string, error) {
	rows := evidenceClaimLines(evidence)
	if len(rows) == 0 {
		return "na", nil
	}
	const scanLimit = 500
	dbRows, err := tx.QueryContext(ctx, `
SELECT COALESCE(detail,'') FROM activity
WHERE exploration_id=$1 AND kind='tool_result'
ORDER BY id DESC LIMIT $2`, explorationID, scanLimit)
	if err != nil {
		return "na", err
	}
	defer dbRows.Close()
	var outputs []string
	for dbRows.Next() {
		var d string
		if err := dbRows.Scan(&d); err != nil {
			return "na", err
		}
		outputs = append(outputs, normalizeEvidenceLine(d))
	}
	if err := dbRows.Err(); err != nil {
		return "na", err
	}
	if len(outputs) == 0 {
		return "na", nil
	}
	for _, line := range rows {
		for O := range outputs {
			if strings.Contains(outputs[O], line) {
				return "verified", nil
			}
		}
	}
	return "unverified", nil
}

// evidenceClaimLines 抽证据行：规范化空白后 ≥8 rune 的行，最多 8 行
// （防超长 evidence 拖慢比对——头部行通常是核心证据）。
func evidenceClaimLines(evidence string) []string {
	var out []string
	for _, raw := range strings.Split(evidence, "\n") {
		line := normalizeEvidenceLine(raw)
		if len([]rune(line)) < 8 {
			continue
		}
		out = append(out, line)
		if len(out) >= 8 {
			break
		}
	}
	return out
}

// normalizeEvidenceLine 折叠空白（比对时空白差异不构成「证据不实」）。
func normalizeEvidenceLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// markEvidenceAndRootCause 的逻辑已并入 Store.Record（E-03，0.15.170）：验证失败
// 需带出事务补审计留痕（fail-closed 落 na 不变，审计补「为什么 na」的出处）。
