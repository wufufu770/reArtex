package attachment

// W4b（替换后审查报告 §3.1 发现 3b + V3 复核）：上传转换并发闸与
// 页图 PNG 流式有界校验。先钉断言（基线无闸/整份读入 → 本文件必红），
// 再改实现。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const w4bConvertSlots = 4 // 期望的进程级转换闸容量（有界缓冲）

// w4bSparsePNG 造一份头部合法、体积超 32MiB 的稀疏 PNG（不占真实内存/磁盘块）。
func w4bSparsePNG(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "huge.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(fakePNG(8, 8)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	return path
}

func TestW4bConvertSlotCapacity(t *testing.T) {
	releases := make([]func(), 0, w4bConvertSlots)
	for i := 0; i < w4bConvertSlots; i++ {
		rel, err := AcquireConvertSlot()
		if err != nil {
			t.Fatalf("第 %d 个转换名额应可用: %v", i+1, err)
		}
		releases = append(releases, rel)
	}
	_, err := AcquireConvertSlot()
	if !errors.Is(err, ErrConverterBusy) {
		t.Fatalf("第 %d 个并发转换应拒 ErrConverterBusy，实际: %v", w4bConvertSlots+1, err)
	}
	if !strings.Contains(err.Error(), "并发") {
		t.Fatalf("应给明确并发饱和文案: %v", err)
	}
	// 归还一个名额后可再申请（闸不泄漏）。
	releases[0]()
	rel, err := AcquireConvertSlot()
	if err != nil {
		t.Fatalf("归还后应可再次获取名额: %v", err)
	}
	rel()
	for _, r := range releases[1:] {
		r()
	}
}

func TestW4bPagePNGBytesCap(t *testing.T) {
	if maxPageBytes != 32<<20 || maxTotalOutputBytes != 128<<20 {
		t.Fatalf("既有上限被改动: page=%d total=%d", maxPageBytes, maxTotalOutputBytes)
	}
	if ConvertTimeoutDefault != 120*time.Second {
		t.Fatalf("120s 单任务超时被改动: %v", ConvertTimeoutDefault)
	}
	huge := w4bSparsePNG(t, maxPageBytes+1)
	if _, err := readPNGCapped(huge, maxPageBytes); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("超 32MiB 页图应拒 ErrImageTooLarge，实际: %v", err)
	}
	// imageConverter 走同一流式上限：不在读入 33MiB 全量之后才拒。
	if _, err := (imageConverter{}).Convert(context.Background(), huge, t.TempDir()); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("超大 PNG 附件应拒 ErrImageTooLarge，实际: %v", err)
	}
	// 合法页图流式校验与 IHDR 头读取不回归。
	png := fakePNG(64, 32)
	small := filepath.Join(t.TempDir(), "page-1.png")
	if err := os.WriteFile(small, png, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := readPNGCapped(small, maxPageBytes)
	if err != nil || !bytesEqualForW4b(raw, png) {
		t.Fatalf("合法页图应完整读回: n=%d err=%v", len(raw), err)
	}
	w, h, err := readPNGHeader(small)
	if err != nil || w != 64 || h != 32 {
		t.Fatalf("IHDR 头读取: %dx%d err=%v", w, h, err)
	}
}

func bytesEqualForW4b(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
