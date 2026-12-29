package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Autumn-27/artex/blobstore"
	"github.com/Autumn-27/artex/traffic"
)

// P0-2：BlobStore TTL 回收接线与 traffic 物理 blob 保护。
// 断言：
//  1. 被 traffic SQLite blob_refs 引用但不在 PG live 集合的 hash 不被 GC 删除；
//  2. 过期 temp 引用与无保护物理文件被回收（经调度器周期清扫触发）；
//  3. Protected 读错时 fail-closed 不删（SQLite 句柄关闭 / 缺失）。

type w1GCFixture struct {
	s   *Server
	m   *Manager
	sc  *Scheduler
	dir string
	tr  *traffic.Traffic
}

func w1NewGCFixture(t *testing.T) *w1GCFixture {
	t.Helper()
	dir := t.TempDir()
	m, err := NewManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	tr, err := traffic.Open(filepath.Join(dir, "traffic"), ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	m.traffic = tr
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx, m, t.TempDir(), dir, t.TempDir())
	// 停掉 New 起的后台循环，避免与定向断言互踩；定向 step 用独立活 ctx。
	cancel()
	// 测试共用同一派生库：清掉 GC 水位，保证每个用例首轮都能触发清扫。
	if err := m.pg.SetSchedState(schedKeyBlobStoreGC, ""); err != nil {
		t.Fatal(err)
	}
	sc := newScheduler(s)
	sc.lifecycle = context.Background()
	return &w1GCFixture{s: s, m: m, sc: sc, dir: dir, tr: tr}
}

func w1GCTask(t *testing.T, fx *w1GCFixture, name string) int64 {
	t.Helper()
	expID, err := fx.m.pg.CreateExploration(name+" exploration", "w1 gc test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = fx.m.pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	var id int64
	if err := fx.m.pg.QueryRow(`INSERT INTO tasks(name,description,goal,exploration_id)
VALUES($1,'w1 gc test','w1 gc test',$2) RETURNING id`, name, expID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.m.pg.DeleteTask(id) })
	return id
}

func w1GCBlobPath(dir, hash string) string {
	return filepath.Join(dir, "traffic", "_blobs", "sha256", hash[:2], hash+".bin")
}

func w1GCExpire(t *testing.T, fx *w1GCFixture, taskID int64, ref blobstore.BlobRef, old time.Time) string {
	t.Helper()
	if _, err := fx.m.pg.Exec(`UPDATE blobstore_refs SET unreferenced_at=$1 WHERE task_id=$2 AND blob_hash=$3`,
		old, taskID, ref.Hash); err != nil {
		t.Fatal(err)
	}
	p := w1GCBlobPath(fx.dir, ref.Hash)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func w1GCSeedTrafficRef(t *testing.T, fx *w1GCFixture, hash string, taskID int64, id string) {
	t.Helper()
	if _, err := fx.tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,1,'w1.local','GET','/','http://w1.local/',200,'text/plain',0,10,'')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.tr.DB().Exec(`INSERT INTO blob_refs(hash,exchange_id,task_id) VALUES(?,?,?)`, hash, id, taskID); err != nil {
		t.Fatal(err)
	}
}

func w1GCPGRefs(t *testing.T, fx *w1GCFixture, taskID int64, hash string) int {
	t.Helper()
	var n int
	if err := fx.m.pg.QueryRow(`SELECT count(*) FROM blobstore_refs WHERE task_id=$1 AND blob_hash=$2`,
		taskID, hash).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestW1GCProductionWiringAndTrafficProtection 钉死生产装配：
// Protected 已注入、GC 已接到调度器周期清扫，且 traffic SQLite 引用的物理 blob
// 在过期 temp 引用被回收后依然存活；无保护孤儿物理文件被回收。
func TestW1GCProductionWiringAndTrafficProtection(t *testing.T) {
	fx := w1NewGCFixture(t)
	if fx.s.blobStore == nil {
		t.Fatal("server.New 未装配 blobStore")
	}
	if fx.s.blobStore.Protected == nil {
		t.Fatal("blobStore.Protected 未注入 traffic SQLite 保护回调")
	}
	task := w1GCTask(t, fx, "w1-gc-protect")
	old := time.Now().Add(-48 * time.Hour)

	protectedBody := []byte("captured packet body referenced by traffic SQLite\n")
	protectedRef, err := fx.s.blobStore.Put(task, protectedBody)
	if err != nil {
		t.Fatal(err)
	}
	w1GCSeedTrafficRef(t, fx, protectedRef.Hash, task, "w1-gc-ex-protected")
	protectedPath := w1GCExpire(t, fx, task, protectedRef, old)

	orphanRef, err := fx.s.blobStore.Put(task, []byte("orphan temp body with no protection\n"))
	if err != nil {
		t.Fatal(err)
	}
	orphanPath := w1GCExpire(t, fx, task, orphanRef, old)

	freshRef, err := fx.s.blobStore.Put(task, []byte("fresh temp body still referenced\n"))
	if err != nil {
		t.Fatal(err)
	}
	freshPath := w1GCBlobPath(fx.dir, freshRef.Hash)

	// 走调度器周期清扫入口，而不是测试直接调 store.GC。
	fx.sc.sweepBlobStoreGC()

	if n := w1GCPGRefs(t, fx, task, orphanRef.Hash); n != 0 {
		t.Fatalf("过期 temp 逻辑引用应回收，实际剩余 %d", n)
	}
	if _, err := os.Lstat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("无保护过期物理文件应被回收，实际 err=%v", err)
	}
	if n := w1GCPGRefs(t, fx, task, protectedRef.Hash); n != 0 {
		t.Fatalf("过期 temp 逻辑引用应回收，实际剩余 %d", n)
	}
	got, err := os.ReadFile(protectedPath)
	if err != nil {
		t.Fatalf("被 traffic SQLite blob_refs 引用的物理 blob 不得删除: %v", err)
	}
	if string(got) != string(protectedBody) {
		t.Fatalf("抓包正文不得被复写: got=%q want=%q", got, protectedBody)
	}
	if n := w1GCPGRefs(t, fx, task, freshRef.Hash); n != 1 {
		t.Fatalf("未到期 temp 逻辑引用应保留，实际 %d", n)
	}
	if _, err := os.Lstat(freshPath); err != nil {
		t.Fatalf("未到期物理文件应保留: %v", err)
	}
	if watermark, err := fx.sc.readState(schedKeyBlobStoreGC); err != nil || watermark == "" {
		t.Fatalf("GC 节流水位应推进: watermark=%q err=%v", watermark, err)
	}
}

// TestW1GCWiredInSchedulerStep 钉死 GC 挂在监督环 step() 上（有界、失败不影响主链）。
func TestW1GCWiredInSchedulerStep(t *testing.T) {
	fx := w1NewGCFixture(t)
	task := w1GCTask(t, fx, "w1-gc-step")
	old := time.Now().Add(-48 * time.Hour)
	ref, err := fx.s.blobStore.Put(task, []byte("step-sweep orphan\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := w1GCExpire(t, fx, task, ref, old)
	fx.sc.step()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("scheduler.step() 应触发 BlobStore GC 回收孤儿: err=%v", err)
	}
	if watermark, err := fx.sc.readState(schedKeyBlobStoreGC); err != nil || watermark == "" {
		t.Fatalf("GC 节流水位应推进: watermark=%q err=%v", watermark, err)
	}
}

// TestW1GCThrottleSkipsSecondSweep 钉死水位节流：同周期内不重复清扫。
func TestW1GCThrottleSkipsSecondSweep(t *testing.T) {
	fx := w1NewGCFixture(t)
	task := w1GCTask(t, fx, "w1-gc-throttle")
	old := time.Now().Add(-48 * time.Hour)
	ref, err := fx.s.blobStore.Put(task, []byte("second-sweep orphan\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := w1GCExpire(t, fx, task, ref, old)
	fx.sc.sweepBlobStoreGC()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("首轮 GC 应回收孤儿: err=%v", err)
	}
	// 同水位再来一轮：不可删除任何新文件。
	keepBody := []byte("created inside throttle window\n")
	keep, err := fx.s.blobStore.Put(task, keepBody)
	if err != nil {
		t.Fatal(err)
	}
	keepPath := w1GCExpire(t, fx, task, keep, old)
	fx.sc.sweepBlobStoreGC()
	if _, err := os.Lstat(keepPath); err != nil {
		t.Fatalf("节流窗口内不应再次执行 GC: %v", err)
	}
}

// TestW1GCProtectedFailClosedOnReadError 钉死 Protected 读错时的 fail-closed：
// SQLite 句柄关闭 / 缺失后查询失败必须返回 protected=true 且记日志，绝不删物理 blob。
func TestW1GCProtectedFailClosedOnReadError(t *testing.T) {
	fx := w1NewGCFixture(t)
	task := w1GCTask(t, fx, "w1-gc-failclosed")
	old := time.Now().Add(-48 * time.Hour)
	ref, err := fx.s.blobStore.Put(task, []byte("fail-closed protected body\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := w1GCExpire(t, fx, task, ref, old)

	protected, err := fx.s.trafficBlobProtected(ref.Hash)
	if err != nil || protected {
		t.Fatalf("正常无 SQLite 引用时应返回 (false,nil)，实际 (%v,%v)", protected, err)
	}
	// 模拟 traffic SQLite 读错（关闭句柄后 QueryRow 返回 sql: database is closed）。
	if err := fx.tr.Close(); err != nil {
		t.Fatal(err)
	}
	protected, err = fx.s.trafficBlobProtected(ref.Hash)
	if err != nil || !protected {
		t.Fatalf("读错必须 fail-closed 返回 (true,nil)，实际 (%v,%v)", protected, err)
	}
	if err := fx.s.blobStore.GC(context.Background()); err != nil {
		t.Fatalf("Protected fail-closed 不应让 GC 报错中断: %v", err)
	}
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("Protected 读错时不得删除物理 blob: %v", err)
	}
	// N-3：traffic 未装配时不存在抓包引用，不应全保护致 GC 永久空转；
	// 句柄存在但查询失败才继续 fail-closed（见上方断言）。
	fx.m.traffic = nil
	protected, err = fx.s.trafficBlobProtected(ref.Hash)
	if err != nil || protected {
		t.Fatalf("traffic 未装配应返回 (false,nil)，实际 (%v,%v)", protected, err)
	}
	protected, err = trafficBlobRefsProtected(nil, ref.Hash)
	if err != nil || protected {
		t.Fatalf("nil 句柄应返回 (false,nil)，实际 (%v,%v)", protected, err)
	}
}
