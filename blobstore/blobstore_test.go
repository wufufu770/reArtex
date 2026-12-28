// Package blobstore tests pin the task 1.1 invariants before the implementation:
// cross-task read/search refusal, physical dedup with per-task logical refs,
// per-task quota, TTL GC that only reclaims expired unreferenced temp outputs,
// and 0700/0600 + symlink-refusal on the physical blob tree.
package blobstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func testDB(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("派生测试库 DSN 异常：%v", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("打开派生测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func testTask(t *testing.T, d *db.DB, name string) int64 {
	t.Helper()
	expID, err := d.CreateExploration(name+" exploration", "blobstore task 1.1 test")
	if err != nil {
		t.Fatalf("建 exploration: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	var id int64
	if err := d.QueryRow(`INSERT INTO tasks(name, description, goal, exploration_id)
VALUES($1,'blobstore task 1.1 test','blobstore task 1.1 test',$2) RETURNING id`, name, expID).Scan(&id); err != nil {
		t.Fatalf("建 task: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(id) })
	return id
}

func testStore(t *testing.T, quota int64) (*Store, *db.DB, int64, int64) {
	t.Helper()
	d := testDB(t)
	taskA := testTask(t, d, "bs-a-"+fmt.Sprint(time.Now().UnixNano()))
	taskB := testTask(t, d, "bs-b-"+fmt.Sprint(time.Now().UnixNano()))
	s := New(t.TempDir(), d)
	s.DefaultQuotaBytes = quota
	s.TTL = time.Hour
	return s, d, taskA, taskB
}

func blobFilePath(root, hash string) string {
	return filepath.Join(root, "_blobs", "sha256", hash[:2], hash+".bin")
}

// TestBlobStoreCrossTaskReadSliceAndSearchRefused pins that the logical
// (task_id, blob_hash) ownership check gates both ReadSlice and Search.
func TestBlobStoreCrossTaskReadSliceAndSearchRefused(t *testing.T) {
	s, _, taskA, taskB := testStore(t, 1<<20)
	content := "first line\nSECRET_CREDENTIAL=alpha\nlast line\n"
	ref, err := s.Put(taskA, []byte(content))
	if err != nil {
		t.Fatalf("Put(taskA): %v", err)
	}
	if _, err := s.ReadSlice(taskB, ref, 1, 3); err == nil {
		t.Fatalf("跨任务 ReadSlice 必须拒绝")
	} else if strings.Contains(err.Error(), "SECRET_CREDENTIAL") {
		t.Fatalf("拒绝错误不得泄露 blob 内容：%v", err)
	}
	if _, err := s.Search(taskB, ref, "SECRET_CREDENTIAL", 1); err == nil {
		t.Fatalf("跨任务 Search 必须拒绝")
	}
	// 同任务可读可搜；行切片按 1 基闭区间。
	got, err := s.ReadSlice(taskA, ref, 2, 2)
	if err != nil || !strings.Contains(string(got), "SECRET_CREDENTIAL=alpha") {
		t.Fatalf("同任务 ReadSlice 失败: got=%q err=%v", got, err)
	}
	matches, err := s.Search(taskA, ref, "SECRET_CREDENTIAL", 1)
	if err != nil || len(matches) != 1 || matches[0].Line != 2 || len(matches[0].Before) != 1 || len(matches[0].After) != 1 {
		t.Fatalf("同任务 Search 失败: matches=%+v err=%v", matches, err)
	}
	// 无归属（taskID<=0）同样必须拒绝。
	if _, err := s.ReadSlice(0, ref, 1, 1); err == nil {
		t.Fatalf("无任务身份 ReadSlice 必须拒绝")
	}
	if _, err := s.Search(0, ref, "SECRET", 0); err == nil {
		t.Fatalf("无任务身份 Search 必须拒绝")
	}
}

// TestBlobStoreSameContentSinglePhysicalFileTwoLogicalRefs pins CAS dedup:
// one physical file for identical bytes, one logical ref row per owning task.
func TestBlobStoreSameContentSinglePhysicalFileTwoLogicalRefs(t *testing.T) {
	s, d, taskA, taskB := testStore(t, 1<<20)
	data := []byte("identical shared artifact body\n")
	refA, err := s.Put(taskA, data)
	if err != nil {
		t.Fatalf("Put(taskA): %v", err)
	}
	refB, err := s.Put(taskB, data)
	if err != nil {
		t.Fatalf("Put(taskB): %v", err)
	}
	if refA.Hash != refB.Hash || refA.Size != refB.Size || refA.Size != int64(len(data)) {
		t.Fatalf("同内容应得到同一 BlobRef: %+v vs %+v", refA, refB)
	}
	var files int
	if err := filepath.WalkDir(filepath.Join(s.Root, "_blobs"), func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() {
			files++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if files != 1 {
		t.Fatalf("同内容只应落 1 份物理文件，实际 %d", files)
	}
	var refs int
	if err := d.QueryRow(`SELECT count(*) FROM blobstore_refs WHERE blob_hash=$1`, refA.Hash).Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if refs != 2 {
		t.Fatalf("同内容不同任务应产生 2 条逻辑引用，实际 %d", refs)
	}
	if _, err := s.ReadSlice(taskB, refB, 1, 1); err != nil {
		t.Fatalf("任务 B 应能读自己的引用: %v", err)
	}
}

// TestBlobStorePerTaskQuota pins that quota is charged per task over logical
// refs, dedup is not double-charged, and exceeding quota fails closed.
func TestBlobStorePerTaskQuota(t *testing.T) {
	s, _, taskA, taskB := testStore(t, 100)
	first := []byte(strings.Repeat("A", 60))
	second := []byte(strings.Repeat("B", 60))
	if _, err := s.Put(taskA, first); err != nil {
		t.Fatalf("Put(taskA, 60B): %v", err)
	}
	if _, err := s.Put(taskA, second); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("超出单任务配额必须拒绝（ErrQuotaExceeded），实际 err=%v", err)
	}
	// 同内容重复 Put 不额外占用逻辑配额。
	if _, err := s.Put(taskA, first); err != nil {
		t.Fatalf("同内容重复 Put 不应增加配额占用: %v", err)
	}
	// 配额按任务独立：任务 B 仍可写。
	if _, err := s.Put(taskB, second); err != nil {
		t.Fatalf("任务 B 不应受任务 A 配额影响: %v", err)
	}
}

// TestBlobStoreGCReclaimsOnlyExpiredUnreferencedTemp pins TTL semantics:
// expired unreferenced temp output (ref row + physical file) is reclaimed,
// while live temp output and evidence-attached objects are preserved.
func TestBlobStoreGCReclaimsOnlyExpiredUnreferencedTemp(t *testing.T) {
	s, d, taskA, _ := testStore(t, 1<<20)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }

	expired, err := s.Put(taskA, []byte("expired temp output\n"))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Put(taskA, []byte("fresh temp output\n"))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := s.Put(taskA, []byte("attached evidence output\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AttachEvidence(taskA, evidence); err != nil {
		t.Fatalf("AttachEvidence: %v", err)
	}
	// 把过期临时行的 unreferenced_at 调到 TTL 之外，并把所有物理 mtime 调旧，
	// 证明 GC 依据的是引用状态而不是文件年龄。
	cutoff := now.Add(-2 * s.TTL)
	if _, err := d.Exec(`UPDATE blobstore_refs SET unreferenced_at=$1 WHERE task_id=$2 AND blob_hash=$3`,
		cutoff, taskA, expired.Hash); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []BlobRef{expired, fresh, evidence} {
		p := blobFilePath(s.Root, ref.Hash)
		old := now.Add(-2 * s.TTL)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.GC(context.Background()); err != nil {
		t.Fatalf("GC: %v", err)
	}
	var expiredRefs int
	if err := d.QueryRow(`SELECT count(*) FROM blobstore_refs WHERE task_id=$1 AND blob_hash=$2`, taskA, expired.Hash).Scan(&expiredRefs); err != nil {
		t.Fatal(err)
	}
	if expiredRefs != 0 {
		t.Fatalf("过期未引用临时输出应删除逻辑引用，实际剩余 %d", expiredRefs)
	}
	if _, err := os.Lstat(blobFilePath(s.Root, expired.Hash)); !os.IsNotExist(err) {
		t.Fatalf("过期未引用临时输出物理文件应被回收，实际 err=%v", err)
	}
	for _, ref := range []BlobRef{fresh, evidence} {
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM blobstore_refs WHERE task_id=$1 AND blob_hash=$2`, taskA, ref.Hash).Scan(&n); err != nil || n != 1 {
			t.Fatalf("保留对象逻辑引用丢失: hash=%s n=%d err=%v", ref.Hash, n, err)
		}
		if _, err := os.Lstat(blobFilePath(s.Root, ref.Hash)); err != nil {
			t.Fatalf("保留对象物理文件丢失: hash=%s err=%v", ref.Hash, err)
		}
	}
}

// TestBlobStorePhysicalPermissionsAndSymlinkRefusal pins 0700/0600 on the
// physical tree and fail-closed rejection of leaf/intermediate symlinks.
func TestBlobStorePhysicalPermissionsAndSymlinkRefusal(t *testing.T) {
	s, _, taskA, _ := testStore(t, 1<<20)
	data := []byte("permission and symlink check\n")
	ref, err := s.Put(taskA, data)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	p := blobFilePath(s.Root, ref.Hash)
	for _, dir := range []string{
		filepath.Join(s.Root, "_blobs"),
		filepath.Join(s.Root, "_blobs", "sha256"),
		filepath.Join(s.Root, "_blobs", "sha256", ref.Hash[:2]),
	} {
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
			t.Fatalf("目录权限必须为 0700: %s st=%v err=%v", dir, st, err)
		}
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("blob 文件权限必须为 0600 常规文件: %s st=%v err=%v", p, st, err)
	}

	// 叶软链：不得跟随、不得覆盖外部目标。
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, []byte("external secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadSlice(taskA, ref, 1, 1); err == nil {
		t.Fatalf("叶软链 ReadSlice 必须拒绝")
	}
	if _, err := s.Search(taskA, ref, "external", 0); err == nil {
		t.Fatalf("叶软链 Search 必须拒绝")
	}
	if _, err := s.Put(taskA, data); err == nil {
		t.Fatalf("叶软链 Put 必须拒绝")
	}
	got, err := os.ReadFile(outside)
	if err != nil || !bytes.Equal(got, []byte("external secret")) {
		t.Fatalf("外部目标被篡改: got=%q err=%v", got, err)
	}

	// 中间桶软链：逐段 Lstat 必须拒绝。
	bucket := filepath.Join(s.Root, "_blobs", "sha256", ref.Hash[:2])
	externalDir := t.TempDir()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bucket); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, bucket); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadSlice(taskA, ref, 1, 1); err == nil {
		t.Fatalf("中间桶软链 ReadSlice 必须拒绝")
	}
	if _, err := s.Put(taskA, data); err == nil {
		t.Fatalf("中间桶软链 Put 必须拒绝")
	}
	if _, err := os.Lstat(filepath.Join(externalDir, ref.Hash+".bin")); !os.IsNotExist(err) {
		t.Fatalf("不得向软链指向的外部目录写文件: err=%v", err)
	}
}
