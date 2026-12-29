package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// 红断言：HTTP blob 下载强制 (task_id, blob_hash) 归属，
// 与 agent 工具层同口径，杜绝凭 hash 读取他任务明文正文（P2-1）。
func TestHTTPBlobDownloadRequiresTaskOwnership(t *testing.T) {
	fx := w1NewGCFixture(t)
	taskA := w1GCTask(t, fx, "blob-owner-a")
	taskB := w1GCTask(t, fx, "blob-owner-b")
	payload := []byte("secret oversized body")
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])
	p := w1GCBlobPath(fx.dir, hash)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	w1GCSeedTrafficRef(t, fx, hash, taskA, "blob-owner-exchange")

	call := func(qs string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		fx.s.getTrafficBlob(rec, httptest.NewRequest("GET", "/api/traffic/blob?"+qs, nil))
		return rec
	}
	if rec := call("hash=" + hash); rec.Code != 400 {
		t.Fatalf("缺 task_id 应 400，实得 %d", rec.Code)
	}
	if rec := call("hash=" + hash + "&task_id=" + itoa(taskB)); rec.Code != 403 {
		t.Fatalf("他任务 task_id 应 403，实得 %d", rec.Code)
	}
	rec := call("hash=" + hash + "&task_id=" + itoa(taskA))
	if rec.Code != 200 || rec.Body.String() != string(payload) {
		t.Fatalf("归属任务应 200 且正文一致，实得 %d %q", rec.Code, rec.Body.String())
	}
}
