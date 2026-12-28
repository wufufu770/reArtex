// Package blobstore tests pin P1-18: Put 失败时绝不做跨进程 os.Remove，
// 否则进程 A 事务失败后的清理会在可见性窗口内误删进程 B 刚提交引用的
// 同 hash 物理文件；孤儿物理文件统一由带 live 集合的 TTL GC 回收。
package blobstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// TestP118PutFailureNeverRemovesSharedPhysicalBlob 确定性地复现跨进程可见性窗口：
// 进程 A（独立 Store / 独立 mu / 滞后的 blobstore_refs 视图）先 O_EXCL 创建物理文件，
// 事务被任务行锁阻塞的间隙，进程 B 校验同一物理文件并提交真实逻辑引用；
// A 事务失败后不得因自身视图里 count=0 就 os.Remove 共享物理文件。
func TestP118PutFailureNeverRemovesSharedPhysicalBlob(t *testing.T) {
	s, d, taskA, taskB := testStore(t, 1<<20)
	if err := s.SetTaskQuota(taskA, 0); err != nil { // A 事务恢复后必然配额失败
		t.Fatal(err)
	}
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal(err)
	}
	shadow := fmt.Sprintf("p118_stale_%d", time.Now().UnixNano())
	if _, err := d.Exec(`CREATE SCHEMA ` + shadow); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DROP SCHEMA IF EXISTS ` + shadow + ` CASCADE`) })
	// 影子表模拟进程 A 尚未看到进程 B 提交的逻辑引用（跨进程可见性滞后）。
	if _, err := d.Exec(`CREATE TABLE ` + shadow + `.blobstore_refs (LIKE public.blobstore_refs)`); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1) // 钉住会话级 search_path
	staleDB := &db.DB{DB: sqlDB}
	if err := staleDB.EnsureBlobStoreSchema(); err != nil {
		t.Fatal(err)
	}
	if _, err := staleDB.Exec(`SET search_path TO ` + shadow + `, public`); err != nil {
		t.Fatal(err)
	}
	var path string
	if err := staleDB.QueryRow(`SELECT current_setting('search_path')`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if path != shadow+", public" {
		t.Fatalf("影子会话 search_path 未生效: %q", path)
	}
	sA := New(s.Root, staleDB) // 与 s 共享物理树、独立 mu = 模拟另一进程

	// 持住 taskA 行锁，让 sA.Put 完成 writeBlob 后停在事务内，使交错完全确定。
	hold, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback() //nolint:errcheck
	var locked int64
	if err := hold.QueryRow(`SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, taskA).Scan(&locked); err != nil {
		t.Fatal(err)
	}

	data := []byte("P1-18 shared CAS body\nsecond line\n")
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	p := blobFilePath(s.Root, hash)

	type putResult struct {
		ref BlobRef
		err error
	}
	done := make(chan putResult, 1)
	go func() {
		ref, err := sA.Put(taskA, data)
		done <- putResult{ref: ref, err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(p); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("模拟进程 A 未在超时内落盘物理文件: %s", p)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 进程 B 看到 A 落好的同 hash 物理文件，校验通过并提交自己的逻辑引用。
	refB, err := s.Put(taskB, data)
	if err != nil {
		t.Fatalf("进程 B 同 hash Put 应成功: %v", err)
	}
	if refB.Hash != hash {
		t.Fatalf("同内容 hash 不一致: got=%s want=%s", refB.Hash, hash)
	}
	got, err := s.ReadSlice(taskB, refB, 1, 1)
	if err != nil || string(got) != "P1-18 shared CAS body" {
		t.Fatalf("进程 B 提交后应能读回: got=%q err=%v", got, err)
	}

	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if !errors.Is(res.err, ErrQuotaExceeded) {
		t.Fatalf("模拟进程 A 事务应因配额失败，实际 err=%v", res.err)
	}

	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("P1-18: 进程 A Put 失败不得 os.Remove 进程 B 仍在引用的物理文件: %v", err)
	}
	got, err = s.ReadSlice(taskB, refB, 1, 1)
	if err != nil || string(got) != "P1-18 shared CAS body" {
		t.Fatalf("P1-18: 进程 B 的逻辑引用不得因进程 A Put 失败悬空: got=%q err=%v", got, err)
	}
	matches, err := s.Search(taskB, refB, "shared CAS", 0)
	if err != nil || len(matches) != 1 || matches[0].Line != 1 {
		t.Fatalf("P1-18: 进程 B Search 应正常命中: matches=%+v err=%v", matches, err)
	}
}

// TestP118ConcurrentSameHashPutFailuresAndGCReclaim 钉死多并发同 hash
// Put 失败不产生悬空引用，且失败留下的无引用孤儿仍由 TTL GC 回收。
func TestP118ConcurrentSameHashPutFailuresAndGCReclaim(t *testing.T) {
	s, d, taskA, taskB := testStore(t, 1<<20)
	if err := s.SetTaskQuota(taskA, 0); err != nil {
		t.Fatal(err)
	}
	s2 := New(s.Root, d) // 独立 mu 模拟另一进程，共享物理根与 PG

	const rounds = 8
	var wg sync.WaitGroup
	errCh := make(chan error, rounds*8)
	for i := 0; i < rounds; i++ {
		data := []byte(fmt.Sprintf("P1-18 concurrent round %d\nsecond line\n", i))
		refB, err := s2.Put(taskB, data)
		if err != nil {
			t.Fatalf("round %d: taskB Put: %v", i, err)
		}
		for g := 0; g < 4; g++ {
			wg.Add(2)
			go func(body []byte) {
				defer wg.Done()
				if _, err := s.Put(taskA, body); !errors.Is(err, ErrQuotaExceeded) {
					errCh <- fmt.Errorf("taskA 期望 ErrQuotaExceeded，实际 %v", err)
				}
			}(data)
			go func(body []byte, want BlobRef) {
				defer wg.Done()
				got, err := s2.Put(taskB, body)
				if err != nil {
					errCh <- fmt.Errorf("taskB 并发 Put 失败: %v", err)
				} else if got != want {
					errCh <- fmt.Errorf("taskB 并发 Put 引用漂移: %+v vs %+v", got, want)
				}
			}(data, refB)
		}
		wg.Wait()
		got, err := s.ReadSlice(taskB, refB, 1, 1)
		if err != nil || string(got) != fmt.Sprintf("P1-18 concurrent round %d", i) {
			t.Fatalf("round %d: 并发 Put 失败后 B 读回异常: got=%q err=%v", i, got, err)
		}
	}
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 失败 Put 留下的完全无引用物理文件（无 B 参与）仍由 TTL GC 回收。
	orphan := []byte("P1-18 orphan from failed Put\n")
	if _, err := s.Put(taskA, orphan); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("孤儿 Put 应拒绝: %v", err)
	}
	sum := sha256.Sum256(orphan)
	orphanPath := blobFilePath(s.Root, hex.EncodeToString(sum[:]))
	if _, err := os.Lstat(orphanPath); err != nil {
		t.Fatalf("失败 Put 的物理文件应留在磁盘等待 GC: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(orphanPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.GC(context.Background()); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if _, err := os.Lstat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("过期无引用物理文件应由 GC 回收，实际 err=%v", err)
	}
	var refs int
	if err := d.QueryRow(`SELECT count(*) FROM blobstore_refs WHERE task_id=$1`, taskB).Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if refs != rounds {
		t.Fatalf("并发成功的逻辑引用不得丢失: got=%d want=%d", refs, rounds)
	}
}
