package server

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 卡3：生产侧 traffic 保护回调只读查 PG blobstore_refs；仅 PG 引用的 hash 判真，
// 无引用判假，读错一律 fail-closed 返回 (true, nil)。
func TestCard3BlobstoreRefsProtected(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "卡3 PG blobstore_refs 保护")
	if protected, err := blobstoreRefsProtected(pg, "nonexistent"); err != nil || protected {
		t.Fatalf("无引用 hash 应返回 false: protected=%v err=%v", protected, err)
	}
	if protected, err := blobstoreRefsProtected(nil, "any"); err != nil || protected {
		t.Fatalf("PG 未装配应返回 false: protected=%v err=%v", protected, err)
	}

	const hash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := pg.Exec(`INSERT INTO blobstore_refs(task_id, blob_hash, byte_size, state)
		VALUES($1,$2,7,'evidence') ON CONFLICT (task_id, blob_hash) DO NOTHING`,
		taskIDNum(t, task.ID), hash); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM blobstore_refs WHERE blob_hash=$1`, hash) })
	if protected, err := blobstoreRefsProtected(pg, hash); err != nil || !protected {
		t.Fatalf("仅 PG blobstore_refs 引用的 hash 必须受保护: protected=%v err=%v", protected, err)
	}

	dsn, _, err := db.DSN()
	if err != nil || strings.TrimSpace(dsn) == "" {
		t.Fatalf("无法取得 DSN 以构造读错句柄: %v", err)
	}
	closed, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if protected, err := blobstoreRefsProtected(closed, hash); err != nil || !protected {
		t.Fatalf("PG 读取失败必须 fail-closed 返回 true: protected=%v err=%v", protected, err)
	}
}
