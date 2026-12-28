package traffic

// S3-24C 发现 4 修复（先钉断言再改实现）：blob 树根软链与读侧叶软链。
// checkNoSymlinkPath 须先 Lstat(root) 要求非软链且目录；blobPath / Blob 读取侧
// 须 Lstat 排除符号链接，Open 不得透过预置软链 chmod 外部目录。

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestR24CCheckNoSymlinkPathRejectsRootSymlink(t *testing.T) {
	outside := t.TempDir()
	root := filepath.Join(t.TempDir(), "_blobs")
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "sha256", "ab", strings.Repeat("a", 64)+".bin")
	if err := checkNoSymlinkPath(root, target); err == nil {
		t.Fatal("checkNoSymlinkPath 未拒绝 root 自身符号链接")
	}
	fileRoot := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkNoSymlinkPath(fileRoot, filepath.Join(fileRoot, "x")); err == nil {
		t.Fatal("checkNoSymlinkPath 未拒绝非目录 root")
	}
}

func TestR24CImportArchiveRejectsBlobsRootSymlink(t *testing.T) {
	body := r23cArchiveBody()
	archive, hash := r23cMakeArchive(t, body)
	outside := t.TempDir()
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "_blobs")); err != nil {
		t.Fatal(err)
	}
	// 用已初始化的 Traffic 换到预置根软链目录，命中 ImportArchive 的
	// checkNoSymlinkPath 根检查（不依赖 Open 启动期守卫）；
	// 被拒后外部目录不得出现任何归档 blob。
	tr := r23cOpenTraffic(t)
	tr.dir = dir
	imported, err := tr.ImportArchive(archive)
	if err == nil || imported != 0 {
		t.Fatalf("ImportArchive 未拒绝 _blobs 根软链: imported=%d err=%v", imported, err)
	}
	external := filepath.Join(outside, "sha256", hash[:2], hash+".bin")
	if _, statErr := os.Lstat(external); !os.IsNotExist(statErr) {
		t.Fatalf("归档恢复写穿根软链到外部文件: %s (err=%v)", external, statErr)
	}
}

func TestR24COpenRejectsSymlinkBlobRoot(t *testing.T) {
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "_blobs")); err != nil {
		t.Fatal(err)
	}
	if tr, err := Open(dir, "127.0.0.1:0"); err == nil {
		_ = tr.Close()
		t.Fatal("Open 未拒绝 _blobs 根软链")
	}
	st, err := os.Lstat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("Open 透过根软链改动了外部目录权限=%04o，期望保持 0755", st.Mode().Perm())
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("Open 透过根软链在外部目录写入了 %d 项", len(entries))
	}
}

func TestR24CBlobPathRejectsLeafSymlink(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	bucket := filepath.Join(tr.dir, "_blobs", "sha256", hash[:2])
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, []byte("attacker-controlled"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(bucket, hash+".bin")
	if err := os.Symlink(outside, dest); err != nil {
		t.Fatal(err)
	}
	if p, err := tr.blobPath(hash); err == nil {
		t.Fatalf("blobPath 返回了叶软链路径: %s", p)
	}
	if _, _, err := tr.Blob(hash); err == nil {
		t.Fatal("Blob 跟随叶软链读取了外部文件")
	}
	if _, _, err := tr.BlobRange(hash, 0, 8); err == nil {
		t.Fatal("BlobRange 跟随叶软链读取了外部文件")
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "attacker-controlled" {
		t.Fatalf("外部目标内容被改动: %q err=%v", got, err)
	}
}
