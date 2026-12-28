package traffic

// S3-23D 发现 1 修复（先钉断言再改实现）：归档恢复绕过 blob 0700/0600 加固。
// 覆盖 ImportArchive 新建 blob 目录/文件权限、既有宽松目录收紧、预置软链拒写，
// 以及 spill 路径 Lstat/O_NOFOLLOW 不跟随软链 chmod。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func r23cArchiveBody() []byte {
	return []byte(strings.Repeat("R23C-SENSITIVE-BODY-", maxInlineBody/19+64))
}

func r23cMakeArchive(t *testing.T, body []byte) (string, string) {
	t.Helper()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blobs", hash+".bin"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := ArchiveSnapshot{
		Version: 1,
		Blobs:   []string{hash},
		Exchanges: []ArchiveExchange{{
			ID:          "r23c-archive-1",
			TS:          1,
			Host:        "r23c.example",
			Method:      "GET",
			URLTemplate: "/",
			URL:         "http://r23c.example/",
			Status:      200,
			ContentType: "application/octet-stream",
			RespLen:     len(body),
			RespBlob:    hash,
		}},
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "traffic.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, hash
}

func r23cOpenTraffic(t *testing.T) *Traffic {
	t.Helper()
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func TestR23CImportArchiveHardensNewBlobTree(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	archive, hash := r23cMakeArchive(t, body)

	imported, err := tr.ImportArchive(archive)
	if err != nil || imported != 1 {
		t.Fatalf("ImportArchive imported=%d err=%v", imported, err)
	}
	blob := filepath.Join(tr.dir, "_blobs", "sha256", hash[:2], hash+".bin")
	for _, d := range []string{
		filepath.Join(tr.dir, "_blobs"),
		filepath.Join(tr.dir, "_blobs", "sha256"),
		filepath.Dir(blob),
	} {
		st, err := os.Lstat(d)
		if err != nil {
			t.Fatalf("归档恢复后目录 %s 不存在: %v", d, err)
		}
		if !st.IsDir() || st.Mode().Perm() != 0o700 {
			t.Fatalf("归档恢复后目录 %s 权限=%04o(isDir=%v)，期望 0700", d, st.Mode().Perm(), st.IsDir())
		}
	}
	st, err := os.Lstat(blob)
	if err != nil {
		t.Fatalf("归档恢复后 blob 不存在: %v", err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("归档恢复后 blob 权限=%04o，期望常规文件 0600", st.Mode().Perm())
	}
	got, err := os.ReadFile(blob)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("归档恢复 blob 内容不一致 err=%v", err)
	}
}

func TestR23CImportArchiveHardensExistingLooseBucket(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	archive, hash := r23cMakeArchive(t, body)
	bucket := filepath.Join(tr.dir, "_blobs", "sha256", hash[:2])
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bucket, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.ImportArchive(archive); err != nil {
		t.Fatalf("ImportArchive err=%v", err)
	}
	st, err := os.Lstat(bucket)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("既有宽松桶目录未收紧: perm=%v err=%v", st.Mode().Perm(), err)
	}
	blob := filepath.Join(bucket, hash+".bin")
	st, err = os.Lstat(blob)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("恢复的 blob 权限不符: perm=%v err=%v", st.Mode().Perm(), err)
	}
}

func TestR23CImportArchiveRejectsSymlinkBlob(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	archive, hash := r23cMakeArchive(t, body)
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
	if _, err := tr.ImportArchive(archive); err == nil {
		t.Fatal("ImportArchive 未拒绝预置 blob 符号链接")
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "attacker-controlled" {
		t.Fatalf("符号链接目标被改写: %q err=%v", got, err)
	}
	st, err := os.Lstat(dest)
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("目标路径不再是符号链接: mode=%v err=%v", st.Mode(), err)
	}
}

func TestR23CImportArchiveRejectsSymlinkBucket(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	archive, hash := r23cMakeArchive(t, body)
	outside := filepath.Join(t.TempDir(), "outside-bucket")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tr.dir, "_blobs", "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}
	bucket := filepath.Join(tr.dir, "_blobs", "sha256", hash[:2])
	if err := os.Symlink(outside, bucket); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.ImportArchive(archive); err == nil {
		t.Fatal("ImportArchive 未拒绝预置 blob 桶目录符号链接")
	}
	if _, err := os.Lstat(filepath.Join(outside, hash+".bin")); !os.IsNotExist(err) {
		t.Fatalf("归档恢复写入了软链桶外部目录: err=%v", err)
	}
}

func TestR23CSpillNoFollowSymlink(t *testing.T) {
	tr := r23cOpenTraffic(t)
	body := r23cArchiveBody()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	bucket := filepath.Join(tr.dir, "_blobs", "sha256", hash[:2])
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, []byte("harmless"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(bucket, hash+".bin")
	if err := os.Symlink(outside, dest); err != nil {
		t.Fatal(err)
	}
	sb := tr.spill(body, "application/octet-stream")
	// 叶软链不得跟随，也不得声称已落盘该 hash（读取侧 Lstat 排除软链）。
	if sb.hash != "" {
		t.Fatalf("spill 对预置叶软链声称了 hash=%q，期望回退内联（hash 空）", sb.hash)
	}
	if len(sb.inline) == 0 {
		t.Fatal("spill 回退内联后正文为空")
	}
	st, err := os.Lstat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("spill 跟随软链修改了外部目标权限=%04o，期望保持 0644", st.Mode().Perm())
	}
	st, err = os.Lstat(dest)
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("spill 覆盖了预置软链: mode=%v err=%v", st.Mode(), err)
	}
}
