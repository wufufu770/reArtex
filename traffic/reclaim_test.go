package traffic

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// bulkRecord fills the index with inline bodies — the ones that actually make
// index.sqlite grow. Binary content type keeps them out of the full-text index so
// the test stays fast; the FTS side is covered by TestReclaimMergesFTSTombstones.
func bulkRecord(tr *Traffic, host string, n, size int) {
	body := []byte(strings.Repeat("A", size))
	for i := 0; i < n; i++ {
		tr.record(newFlow(host, "GET", fmt.Sprintf("/blob/%d", i), nil, body,
			withRespType("application/octet-stream")))
	}
}

func TestNewIndexEnablesIncrementalVacuum(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Fatal("新建索引库未启用增量回收")
	}
	var mode int
	if err := tr.DB().QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != autoVacuumIncremental {
		t.Fatalf("auto_vacuum=%d，应为 %d", mode, autoVacuumIncremental)
	}
}

// TestDeleteReclaimsIndexSpace is the regression: deleting traffic used to leave
// index.sqlite at its high-water mark forever, because SQLite only chains freed
// pages onto its freelist and nothing ever returned them to the filesystem.
func TestDeleteReclaimsIndexSpace(t *testing.T) {
	tr, _ := openTraffic(t)
	const host = "bulk.example.com"
	// 30 × 200KB stays under maxInlineBody, so every body lands in the database
	// itself rather than the blob store — that is where the growth was invisible.
	bulkRecord(tr, host, 30, 200*1024)
	grown := tr.indexBytes()
	if grown < 5<<20 {
		t.Fatalf("索引只有 %d 字节，样本不足以验证回收", grown)
	}

	if n, err := tr.DeleteHostsExact([]string{host}); err != nil || n != 30 {
		t.Fatalf("DeleteHostsExact=(%d,%v)，应为 (30,nil)", n, err)
	}
	tr.reaping.Wait() // 回收在后台分块进行

	after := tr.indexBytes()
	if after > grown/4 {
		t.Fatalf("删除后索引仍占 %d 字节（删除前 %d），空间没有还给文件系统", after, grown)
	}
	// A handful of pages incremental_vacuum could not move to the end of the file
	// is a normal residual; the ~1500 that the deletion freed must be gone.
	var free int
	if err := tr.DB().QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if free > 64 {
		t.Fatalf("仍有 %d 个空闲页未回收", free)
	}
}

// TestReclaimMergesFTSTombstones covers the second half of the leak: ex_fts is a
// contentless_delete index, so a DELETE only writes tombstones. Without a merge
// the index keeps growing on every deletion — deleting traffic made it bigger.
func TestReclaimMergesFTSTombstones(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.fts {
		t.Skip("驱动未启用 FTS5")
	}
	// Deleted in batches, which is what leaves tombstones spread over many
	// segments rather than emptying the index in one shot.
	for round := 0; round < 4; round++ {
		host := fmt.Sprintf("fts%d.example.com", round)
		for i := 0; i < 20; i++ {
			tr.record(newFlow(host, "GET", fmt.Sprintf("/p/%d", i), nil,
				[]byte(strings.Repeat("secret token 中文正文 padding ", 200))))
		}
		if _, err := tr.DeleteHostsExact([]string{host}); err != nil {
			t.Fatal(err)
		}
		tr.reaping.Wait()
	}

	var exchanges, segments int
	if err := tr.DB().QueryRow(`SELECT COUNT(*) FROM exchanges`).Scan(&exchanges); err != nil {
		t.Fatal(err)
	}
	if err := tr.DB().QueryRow(`SELECT COUNT(*) FROM ex_fts_data`).Scan(&segments); err != nil {
		t.Fatal(err)
	}
	if exchanges != 0 {
		t.Fatalf("还剩 %d 条流量", exchanges)
	}
	// A fully merged, empty contentless index keeps only its structure rows.
	if segments > 8 {
		t.Fatalf("全文索引残留 %d 行段数据，tombstone 未被合并回收", segments)
	}
}

// TestReclaimOnLegacyIndexIsHarmless covers installs created before
// auto_vacuum=incremental became the default: incremental_vacuum is a silent
// no-op there, so reclamation must report the situation and finish rather than
// spin or fail. Only a full compaction can convert such a file.
func TestReclaimOnLegacyIndexIsHarmless(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "_index"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Create the tables first, with auto_vacuum left at its default 0 — exactly the
	// shape Open used to leave behind.
	legacy, err := sql.Open("sqlite", filepath.Join(dir, "_index", "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(indexSchema); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if tr.incrementalVacuum {
		t.Fatal("旧库不应报告已启用增量回收")
	}

	const host = "legacy.example.com"
	bulkRecord(tr, host, 8, 200*1024)
	if n, err := tr.DeleteHostsExact([]string{host}); err != nil || n != 8 {
		t.Fatalf("DeleteHostsExact=(%d,%v)，应为 (8,nil)", n, err)
	}
	tr.reaping.Wait() // 必须收敛，不能卡在预算里

	// The freelist stays populated: that is the whole reason a compaction entry
	// point is needed for pre-existing databases.
	var free int
	if err := tr.DB().QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if free == 0 {
		t.Fatal("旧库居然回收了空闲页，说明测试没有真的构造出旧库")
	}
}

// TestDeleteAllPurgesAndCompacts covers the page's clear-everything action: it
// must leave nothing behind — including host directories the index no longer
// knows about — and it must hand the index space back, since an emptied index is
// the one moment a full rewrite is cheap.
func TestDeleteAllPurgesAndCompacts(t *testing.T) {
	tr, dir := openTraffic(t)
	bulkRecord(tr, "a.example.com", 10, 200*1024)
	bulkRecord(tr, "b.example.com", 10, 200*1024)
	// A text body so the full-text index has real content, and a spilled one so a
	// blob exists to collect.
	tr.record(newFlow("c.example.com", "GET", "/page", nil, []byte(strings.Repeat("secret-token ", 500))))
	tr.record(newFlow("c.example.com", "GET", "/big", nil,
		[]byte(strings.Repeat("B", maxInlineBody+1024)), withRespType("application/sql")))
	// An orphaned legacy directory: no index row points at it, so only a
	// clear-everything should take it.
	orphan := filepath.Join(dir, "orphan.example.com")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	grown := tr.indexBytes()
	if grown < 5<<20 {
		t.Fatalf("索引只有 %d 字节，样本不足", grown)
	}

	deleted, reclaimed, err := tr.DeleteAll()
	if err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if deleted != 22 {
		t.Fatalf("deleted=%d，应为 22", deleted)
	}
	tr.reaping.Wait()

	if reclaimed < grown/2 {
		t.Fatalf("只回收了 %d 字节（删除前索引 %d）", reclaimed, grown)
	}
	if after := tr.indexBytes(); after > grown/8 {
		t.Fatalf("清空后索引仍占 %d 字节（删除前 %d）", after, grown)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM exchanges`,
		`SELECT COUNT(*) FROM exchange_bodies`,
		`SELECT COUNT(*) FROM blob_refs`,
	} {
		var c int
		if err := tr.DB().QueryRow(q).Scan(&c); err != nil {
			t.Fatal(err)
		}
		if c != 0 {
			t.Fatalf("%s = %d，应为 0", q, c)
		}
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("孤立的历史 host 目录未被清理：%v", err)
	}
	// Recording must keep working against the freshly rewritten file.
	tr.record(newFlow("d.example.com", "GET", "/after", nil, []byte("清空后仍可录制")))
	if n, err := tr.Count(); err != nil || n != 1 {
		t.Fatalf("清空后 Count=(%d,%v)，应为 (1,nil)", n, err)
	}
}

// TestDeleteAllConvertsLegacyIndex is why the purge compacts rather than just
// deleting: auto_vacuum cannot be switched on after the fact except through a
// VACUUM, and an emptied index is the cheapest place to pay for one. After this,
// ordinary deletions reclaim space on their own.
func TestDeleteAllConvertsLegacyIndex(t *testing.T) {
	dir := t.TempDir()
	old := openLegacyIndex(t, dir)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if tr.incrementalVacuum {
		t.Fatal("旧库不应报告已启用增量回收")
	}

	bulkRecord(tr, "legacy.example.com", 10, 200*1024)
	if _, _, err := tr.DeleteAll(); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if !tr.incrementalVacuum {
		t.Fatal("清空后旧库未被转换为增量回收模式")
	}

	// The converted database now reclaims on an ordinary host deletion.
	bulkRecord(tr, "again.example.com", 10, 200*1024)
	grown := tr.indexBytes()
	if _, err := tr.DeleteHostsExact([]string{"again.example.com"}); err != nil {
		t.Fatal(err)
	}
	tr.reaping.Wait()
	if after := tr.indexBytes(); after > grown/4 {
		t.Fatalf("转换后普通删除仍未回收：%d 字节（删除前 %d）", after, grown)
	}
}

// TestReclaimStatusReportsState 覆盖 K-08 缺口一（可观测性）：新建库报告增量
// 回收已启用；删除触发后台回收后，上次回收时间与释放页数有值、freelist 收敛。
func TestReclaimStatusReportsState(t *testing.T) {
	tr, _ := openTraffic(t)
	before, err := tr.ReclaimStatus()
	if err != nil {
		t.Fatalf("ReclaimStatus: %v", err)
	}
	if !before.IncrementalVacuum || before.AutoVacuum != autoVacuumIncremental {
		t.Fatalf("新建库应报告增量回收已启用: %+v", before)
	}
	if before.IndexFileBytes <= 0 {
		t.Fatalf("索引文件大小应 > 0: %+v", before)
	}
	if before.LastReclaimAt != 0 || before.LastReclaimedPages != 0 {
		t.Fatalf("从未回收时计数应为零值: %+v", before)
	}

	const host = "status.example.com"
	bulkRecord(tr, host, 12, 200*1024)
	if n, err := tr.DeleteHostsExact([]string{host}); err != nil || n != 12 {
		t.Fatalf("DeleteHostsExact=(%d,%v)，应为 (12,nil)", n, err)
	}
	tr.reaping.Wait() // 回收在后台分块进行

	after, err := tr.ReclaimStatus()
	if err != nil {
		t.Fatalf("ReclaimStatus: %v", err)
	}
	if after.LastReclaimAt == 0 {
		t.Fatalf("回收后应记录上次回收时间: %+v", after)
	}
	if after.LastReclaimedPages <= 0 {
		t.Fatalf("回收后应记录释放页数: %+v", after)
	}
	// 12×200KB ≈ 1500+ 页的删除量，回收后残留必须很小（TestDeleteReclaimsIndexSpace
	// 同口径：少量搬不动的残留页是正常结果）。
	if after.FreelistPages > 64 {
		t.Fatalf("仍有 %d 个空闲页未回收", after.FreelistPages)
	}
}

// TestCompactIndexConvertsLegacyIndex 覆盖 K-08 缺口二（老库主动转换）：存量
// auto_vacuum=0 的库不必清空（DeleteAll）也能通过人工压实转为增量回收——
// 压实后 freelist 收敛、文件缩小、录制照常工作。
func TestCompactIndexConvertsLegacyIndex(t *testing.T) {
	dir := t.TempDir()
	old := openLegacyIndex(t, dir)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if tr.incrementalVacuum {
		t.Fatal("旧库不应报告已启用增量回收")
	}

	const host = "compact.example.com"
	bulkRecord(tr, host, 6, 200*1024)
	if n, err := tr.DeleteHostsExact([]string{host}); err != nil || n != 6 {
		t.Fatalf("DeleteHostsExact=(%d,%v)，应为 (6,nil)", n, err)
	}
	tr.reaping.Wait()
	// freelist 仍满载——这正是需要人工压实入口的原因（TestReclaimOnLegacyIndexIsHarmless 同款）。
	mid, err := tr.ReclaimStatus()
	if err != nil {
		t.Fatal(err)
	}
	if mid.IncrementalVacuum {
		t.Fatalf("压实前旧库不应报告增量回收: %+v", mid)
	}
	if mid.FreelistPages == 0 {
		t.Fatal("旧库居然回收了空闲页，说明测试没有真的构造出旧库")
	}

	if err := tr.CompactIndex(); err != nil {
		t.Fatalf("CompactIndex: %v", err)
	}
	after, err := tr.ReclaimStatus()
	if err != nil {
		t.Fatal(err)
	}
	if !after.IncrementalVacuum || after.AutoVacuum != autoVacuumIncremental {
		t.Fatalf("压实后应转换为增量回收: %+v", after)
	}
	if after.FreelistPages >= mid.FreelistPages {
		t.Fatalf("压实后 freelist 应下降: %d → %d", mid.FreelistPages, after.FreelistPages)
	}
	if after.IndexFileBytes > mid.IndexFileBytes {
		t.Fatalf("压实后文件应缩小: %d → %d", mid.IndexFileBytes, after.IndexFileBytes)
	}
	// 压实（重写文件）之后录制必须照常工作。
	tr.record(newFlow("post.example.com", "GET", "/after", nil, []byte("压实后录制")))
	if n, err := tr.Count(); err != nil || n != 1 {
		t.Fatalf("压实后 Count=(%d,%v)，应为 (1,nil)", n, err)
	}
}

// TestReclaimDoesNotBlockRecording 覆盖 K-08 缺口三（剪枝不阻塞抓包）：删除
// 大批流量触发后台回收期间，录制（record 也走 wmu）持续成功——回收每步只持
// wmu 一个分片（reclaimChunkPages 上限），绝不在整个回收期间锁死写入端。
func TestReclaimDoesNotBlockRecording(t *testing.T) {
	tr, _ := openTraffic(t)
	const host = "reclaim-block.example.com"
	bulkRecord(tr, host, 40, 200*1024) // ≈8MB 索引 → 删除后回收要跑多块

	// 并发录制：删除触发回收的同时持续写入新流量。
	stop := make(chan struct{})
	done := make(chan struct{})
	var written atomic.Int64
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			tr.record(newFlow("live.example.com", "GET", fmt.Sprintf("/live/%d", i), nil,
				[]byte(strings.Repeat("L", 64*1024))))
			written.Add(1)
		}
	}()

	if n, err := tr.DeleteHostsExact([]string{host}); err != nil || n != 40 {
		t.Fatalf("DeleteHostsExact=(%d,%v)，应为 (40,nil)", n, err)
	}
	tr.reaping.Wait() // 本轮删除触发的回收跑完
	close(stop)
	<-done

	// 删除的 40 条不在了，并发录制的每一条都必须在——丢一条即失败。
	if n, err := tr.Count(); err != nil {
		t.Fatalf("Count: %v", err)
	} else if n != int(written.Load()) {
		t.Fatalf("exchanges=%d，并发录制=%d——回收期间录制丢数据", n, written.Load())
	}
	if written.Load() == 0 {
		t.Fatal("并发录制一条都没写成，测试没有构造出并发")
	}
}
