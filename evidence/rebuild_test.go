package evidence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func mkBlob(t *testing.T, root string, body []byte) (string, string) {
	t.Helper()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	path := filepath.Join(root, "blobs", hash[:2], hash+".bin")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return hash, path
}

func readIndexLines(t *testing.T, path string) []string {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("索引文件应存在 %s: %v", path, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func issueKinds(r *RebuildReport) map[string]int {
	out := map[string]int{}
	for _, i := range r.Issues {
		out[i.Kind]++
	}
	return out
}

func TestRebuildDryRunAndIdempotent(t *testing.T) {
	root := t.TempDir()
	h1, p1 := mkBlob(t, root, []byte("evidence request body"))
	h2, p2 := mkBlob(t, root, []byte("evidence response body"))
	indexPath := filepath.Join(root, "blobs", BlobIndexName)

	dry, err := VerifyAndRebuildIndex(root, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.DryRun != true || dry.DBAvailable {
		t.Fatalf("dry-run 与纯本地标记不符: dryRun=%v db=%v", dry.DryRun, dry.DBAvailable)
	}
	if dry.Scanned != 2 || dry.Valid != 2 || dry.IndexAdded != 2 || dry.IndexExisting != 0 {
		t.Fatalf("dry-run 统计错误: %+v", dry)
	}
	if _, err := os.Stat(indexPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run 绝不能写索引文件，实际 stat err=%v", err)
	}

	built, err := VerifyAndRebuildIndex(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if built.IndexAdded != 2 || built.IndexKept != 0 || built.IndexTotal != 2 {
		t.Fatalf("首轮重建统计错误: %+v", built)
	}
	lines := readIndexLines(t, indexPath)
	if len(lines) != 2 {
		t.Fatalf("索引应有 2 行，实得 %d", len(lines))
	}
	got := map[string]BlobIndexEntry{}
	for _, line := range lines {
		var e BlobIndexEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("索引行非 JSON: %v", err)
		}
		got[e.Hash] = e
	}
	if got[h1].Size != int64(len("evidence request body")) || got[h1].Shard != h1[:2] {
		t.Fatalf("h1 索引条目错误: %+v", got[h1])
	}
	if got[h2].Size != int64(len("evidence response body")) || got[h2].Shard != h2[:2] {
		t.Fatalf("h2 索引条目错误: %+v", got[h2])
	}

	before, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	third, err := VerifyAndRebuildIndex(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if third.IndexAdded != 0 || third.IndexKept != 2 || third.IndexInvalid != 0 || third.IndexTotal != 2 {
		t.Fatalf("重建必须幂等: %+v", third)
	}
	after, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("幂等重建不得改写索引文件")
	}
	for _, p := range []string{p1, p2} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("blob 不得被删除: %s: %v", p, err)
		}
	}
}

func TestRebuildCorruptOrphanMissing(t *testing.T) {
	root := t.TempDir()
	good, _ := mkBlob(t, root, []byte("valid body"))
	orphan, _ := mkBlob(t, root, []byte("unreferenced body"))
	tampered, tamperedPath := mkBlob(t, root, []byte("original body"))
	if err := os.WriteFile(tamperedPath, []byte("tampered body!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := strings.Repeat("e", 64)
	refs := []db.BlobRef{
		{Hash: good, SnapshotID: "s1", Side: "request", Length: int64(len("valid body"))},
		{Hash: tampered, SnapshotID: "s2", Side: "response"},
		{Hash: missing, SnapshotID: "s3", Side: "request"},
		{Hash: missing, SnapshotID: "s4", Side: "response"},
	}

	report, err := VerifyAndRebuildIndexWithRefs(context.Background(), root, false, refs)
	if err != nil {
		t.Fatal(err)
	}
	if !report.DBAvailable || report.DBRefRows != 4 || report.DBRefHashes != 3 {
		t.Fatalf("DB 引用统计错误: %+v", report)
	}
	if report.Scanned != 3 || report.Valid != 2 || report.Corrupt != 1 || report.Orphan != 1 ||
		report.Referenced != 1 || report.Missing != 1 || report.IndexAdded != 2 {
		t.Fatalf("损坏/孤儿/缺失统计错误: %+v", report)
	}
	kinds := issueKinds(report)
	if kinds["corrupt"] != 1 || kinds["orphan"] != 1 || kinds["missing"] != 1 {
		t.Fatalf("问题清单分类错误: %+v", kinds)
	}
	lines := readIndexLines(t, filepath.Join(root, "blobs", BlobIndexName))
	joined := strings.Join(lines, "\n")
	if len(lines) != 2 || !strings.Contains(joined, good) || !strings.Contains(joined, orphan) {
		t.Fatalf("索引应补全部内容校验通过的 blob（含孤儿，绝不删），实得 %v", lines)
	}
	if strings.Contains(joined, tampered) {
		t.Fatalf("损坏 blob 不得写入索引: %v", lines)
	}
	// 绝不删 blob：篡改文件与孤儿文件都仍在原处。
	for _, p := range []string{tamperedPath, filepath.Join(root, "blobs", orphan[:2], orphan+".bin")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("绝不删 blob，缺失 %s: %v", p, err)
		}
	}
}

func TestRebuildLengthMismatch(t *testing.T) {
	root := t.TempDir()
	hash, path := mkBlob(t, root, []byte("length checked"))
	refs := []db.BlobRef{{Hash: hash, SnapshotID: "s1", Side: "request", Length: 999}}
	report, err := VerifyAndRebuildIndexWithRefs(context.Background(), root, false, refs)
	if err != nil {
		t.Fatal(err)
	}
	if report.Valid != 1 || report.LengthMismatch != 1 || report.IndexAdded != 0 || issueKinds(report)["length_mismatch"] != 1 {
		t.Fatalf("长度不符必须只报告且不写索引: %+v", report)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("绝不删 blob: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "blobs", BlobIndexName)); !os.IsNotExist(err) {
		t.Fatalf("无可安全重建条目时不应新建索引文件，stat err=%v", err)
	}
}

func TestRebuildNeverOverwritesValidIndexRow(t *testing.T) {
	root := t.TempDir()
	hA, _ := mkBlob(t, root, []byte("A"))
	hB, _ := mkBlob(t, root, []byte("B B"))
	hC, _ := mkBlob(t, root, []byte("C C C"))
	indexPath := filepath.Join(root, "blobs", BlobIndexName)
	customLine := `{"hash":"` + hA + `","size":1,"shard":"` + hA[:2] + `","verified_at":"2000-01-01T00:00:00Z"}`
	if err := os.WriteFile(indexPath, []byte(customLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	r1, err := VerifyAndRebuildIndex(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if r1.IndexKept != 1 || r1.IndexAdded != 2 || r1.IndexInvalid != 0 {
		t.Fatalf("首轮索引统计错误: %+v", r1)
	}
	lines := readIndexLines(t, indexPath)
	if len(lines) != 3 || lines[0] != customLine {
		t.Fatalf("已有有效行必须逐字节保留: %v", lines)
	}
	if !strings.Contains(strings.Join(lines[1:], "\n"), hB) || !strings.Contains(strings.Join(lines[1:], "\n"), hC) {
		t.Fatalf("缺失索引条目未补齐: %v", lines)
	}

	// 追加一条损坏行与一条与磁盘不一致的行，确认原样保留且只报告。
	badLine := "{not-json"
	staleLine := `{"hash":"` + hB + `","size":999,"shard":"` + hB[:2] + `","verified_at":"2000-01-01T00:00:00Z"}`
	f, err := os.OpenFile(indexPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(badLine + "\n" + staleLine + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	r2, err := VerifyAndRebuildIndex(root, false)
	if err != nil {
		t.Fatal(err)
	}
	lines2 := readIndexLines(t, indexPath)
	if len(lines2) != 5 || lines2[0] != customLine || lines2[3] != badLine || lines2[4] != staleLine {
		t.Fatalf("既有行（含异常行）不得被改写或删除: %v", lines2)
	}
	if r2.IndexInvalid < 2 || issueKinds(r2)["index_invalid"] < 2 {
		t.Fatalf("异常索引行必须进报告: %+v kinds=%v", r2, issueKinds(r2))
	}
	if r2.IndexAdded != 0 {
		t.Fatalf("已有行的 hash 不得重复追加: added=%d", r2.IndexAdded)
	}
}

func TestRebuildSkipsSymlinksAndNonCanonicalEntries(t *testing.T) {
	root := t.TempDir()
	valid, _ := mkBlob(t, root, []byte("canonical blob"))
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(root, "blobs", valid[:2])
	if err := os.Symlink(outside, filepath.Join(shard, strings.Repeat("a", 64)+".bin")); err != nil {
		t.Skipf("当前环境不支持符号链接: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "blobs", "README.txt"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := VerifyAndRebuildIndex(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if report.Skipped < 2 || report.Scanned != 1 || report.Valid != 1 || report.IndexAdded != 1 {
		t.Fatalf("非规范项/符号链接必须跳过: %+v", report)
	}
}

func TestRebuildWithDBRefs(t *testing.T) {
	dsn := os.Getenv("ARTEX_PG_DSN")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("无测试库 DSN")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Skipf("测试库不可用: %v", err)
	}
	defer d.Close()
	ctx := context.Background()
	root := t.TempDir()
	req, _ := mkBlob(t, root, []byte("req"))
	resp, _ := mkBlob(t, root, []byte("resp"))
	_, _ = mkBlob(t, root, []byte("orphan"))
	snapshotID := "d3-" + req[:12]
	if _, err := d.ExecContext(ctx, `INSERT INTO traffic_evidence_snapshots
(id, source_traffic_id, captured_at, url, method, status, content_type, req_head, resp_head, req_hash, resp_hash, req_len, resp_len)
VALUES ($1, 'tr-1', 0, 'http://example.test', 'GET', 200, '', '', '', $2, $3, $4, $5)`,
		snapshotID, req, resp, int64(len("req")), int64(len("resp"))); err != nil {
		t.Fatal(err)
	}
	report, err := VerifyAndRebuildIndexWithDB(ctx, root, true, d)
	if err != nil {
		t.Fatal(err)
	}
	if !report.DBAvailable || report.DBRefRows != 2 || report.DBRefHashes != 2 ||
		report.Valid != 3 || report.Referenced != 2 || report.Orphan != 1 ||
		report.Corrupt != 0 || report.LengthMismatch != 0 || report.Missing != 0 || report.IndexAdded != 3 {
		t.Fatalf("DB 引用比对异常: %+v", report)
	}
	if issueKinds(report)["orphan"] != 1 {
		t.Fatalf("孤儿应进报告: %v", issueKinds(report))
	}
	if _, err := os.Stat(filepath.Join(root, "blobs", BlobIndexName)); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不应写索引文件: %v", err)
	}
}

func TestRetentionReportReadOnly(t *testing.T) {
	dsn := os.Getenv("ARTEX_PG_DSN")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("无测试库 DSN")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Skipf("测试库不可用: %v", err)
	}
	defer d.Close()
	ctx := context.Background()
	if _, err := d.ExecContext(ctx,
		`INSERT INTO server_logs (created_at, level, tag, text) VALUES (now() - interval '90 days', 'info', 'retention_test', 'old log')`); err != nil {
		t.Fatal(err)
	}
	var before int64
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM server_logs`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	report, err := RetentionReport(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	text := report.String()
	if !report.ReadOnly || len(report.Tables) != 6 || len(report.Immutable) != 2 {
		t.Fatalf("盘点覆盖不全: tables=%d immutable=%d readOnly=%v", len(report.Tables), len(report.Immutable), report.ReadOnly)
	}
	for _, name := range []string{"server_logs", "activity", "llm_usage", "llm_records", "traffic_evidence_snapshots", "context_snapshots"} {
		if !strings.Contains(text, name) {
			t.Fatalf("报告缺少表 %s", name)
		}
	}
	for _, stat := range report.Immutable {
		if stat.Table == "audit_events" && !strings.Contains(stat.Note, "哈希链不可删、仅冷备+外部锚点归档") {
			t.Fatalf("audit_events 未标注哈希链不可删: %s", stat.Note)
		}
		if stat.Table == "audit_anchors" && !strings.Contains(stat.Note, "外部锚点归档") {
			t.Fatalf("audit_anchors 未标注锚点归档: %s", stat.Note)
		}
	}
	for _, action := range report.DryRun {
		if strings.Contains(strings.ToUpper(action.SQLPreview), "DELETE FROM") {
			t.Fatalf("dry-run 不得生成 DELETE 执行语句: %s", action.SQLPreview)
		}
	}
	var logs RetentionTableStat
	for _, s := range report.Tables {
		if s.Table == "server_logs" {
			logs = s
		}
	}
	if logs.Error != "" || logs.Rows < before || logs.ExpiredRows < 1 || logs.OldestTS == nil {
		t.Fatalf("server_logs 盘点异常: %+v", logs)
	}
	var after int64
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM server_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("RetentionReport 必须纯只读：行数 %d -> %d", before, after)
	}
}
