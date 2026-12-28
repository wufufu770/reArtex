package traffic

// S3-25 P2 残余 2（先钉断言再改实现）：读侧 blobPath 未逐段校验中间桶软链、
// ExportHosts 走 os.ReadFile(blobPath) 存在 TOCTOU；Open/hardenBlobTree 须
// 对 _blobs 树内目录型软链报错且不跟随。

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// r25PlantBucketSymlink 在 _blobs/sha256/<2hex> 预置指向外部目录的软链，
// 外部目录内放 <hash>.bin 供读侧误读；返回外部目录与外部文件路径。
func r25PlantBucketSymlink(t *testing.T, tr *Traffic, hash string) (string, string) {
	t.Helper()
	outside := t.TempDir()
	secret := "R25-OUTSIDE-SECRET-DO-NOT-LEAK"
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	externalBlob := filepath.Join(outside, hash+".bin")
	if err := os.WriteFile(externalBlob, []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	shaRoot := filepath.Join(tr.dir, "_blobs", "sha256")
	if err := os.MkdirAll(shaRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	bucket := filepath.Join(shaRoot, hash[:2])
	if err := os.Symlink(outside, bucket); err != nil {
		t.Fatal(err)
	}
	return outside, externalBlob
}

func TestR25BlobPathAndBlobRejectIntermediateBucketSymlink(t *testing.T) {
	tr := r23cOpenTraffic(t)
	hash := strings.Repeat("a", 64)
	_, externalBlob := r25PlantBucketSymlink(t, tr, hash)

	if p, err := tr.blobPath(hash); err == nil {
		t.Fatalf("blobPath 返回了经由中间桶软链的路径: %s", p)
	}
	if f, _, err := tr.Blob(hash); err == nil {
		_ = f.Close()
		t.Fatal("Blob 跟随中间桶软链读取了外部文件")
	}
	if _, _, err := tr.BlobRange(hash, 0, 8); err == nil {
		t.Fatal("BlobRange 跟随中间桶软链读取了外部文件")
	}
	got, err := os.ReadFile(externalBlob)
	if err != nil || string(got) != "R25-OUTSIDE-SECRET-DO-NOT-LEAK" {
		t.Fatalf("外部文件内容被改动: %q err=%v", got, err)
	}
}

func TestR25ExportHostsRejectsIntermediateBucketSymlink(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	const host = "r25-symlink.example"
	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, "r25-export-1", 1, host, "GET", "/", "https://"+host+"/", 200,
		"application/octet-stream", 0, len(body), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,resp_blob)
VALUES(?,?,?,?)`, "r25-export-1", "", "", hash); err != nil {
		t.Fatal(err)
	}
	_, externalBlob := r25PlantBucketSymlink(t, tr, hash)

	archiveDir := filepath.Join(t.TempDir(), "out")
	count, err := tr.ExportHosts([]string{host}, archiveDir)
	if err == nil || count != 0 {
		t.Fatalf("ExportHosts 未拒绝中间桶软链: count=%d err=%v", count, err)
	}
	exported := filepath.Join(archiveDir, "blobs", hash+".bin")
	if data, rerr := os.ReadFile(exported); !os.IsNotExist(rerr) {
		t.Fatalf("ExportHosts 泄漏外部文件内容到归档: %q err=%v", data, rerr)
	}
	if _, rerr := os.Stat(filepath.Join(archiveDir, "traffic.json")); !os.IsNotExist(rerr) {
		t.Fatalf("ExportHosts 失败后仍写出归档清单: err=%v", rerr)
	}
	got, err := os.ReadFile(externalBlob)
	if err != nil || string(got) != "R25-OUTSIDE-SECRET-DO-NOT-LEAK" {
		t.Fatalf("外部文件内容被改动: %q err=%v", got, err)
	}
}

func TestR25OpenRejectsDirectorySymlinkInsideBlobTree(t *testing.T) {
	for _, rel := range []string{filepath.Join("_blobs", "sha256"), filepath.Join("_blobs", "sha256", "aa")} {
		t.Run(rel, func(t *testing.T) {
			outside := t.TempDir()
			if err := os.Chmod(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(dir, rel)); err != nil {
				t.Fatal(err)
			}
			if tr, err := Open(dir, "127.0.0.1:0"); err == nil {
				_ = tr.Close()
				t.Fatalf("Open 未拒绝 _blobs 树内目录软链 %s", rel)
			}
			st, err := os.Lstat(outside)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o755 {
				t.Fatalf("Open/hardenBlobTree 透过软链改动外部目录权限=%04o，期望 0755", st.Mode().Perm())
			}
			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("Open/hardenBlobTree 透过软链在外部目录写入了 %d 项", len(entries))
			}
		})
	}
}
