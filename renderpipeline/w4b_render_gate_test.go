package renderpipeline

// W4b（替换后审查报告 §3.1 发现 3a + V3 复核）：进程级渲染并发闸与
// 截图 PNG 入内存字节上限。先钉断言（基线无闸/无上限 → 本文件必红），
// 再改实现。夹具用假 npx，不依赖真实 chromium，也不碰 PG。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/renderstore"
)

// w4bFakeNpx 生成假 npx：--version 应答成功；probe 截图写小 PNG；
// 真实截图（--full-page）先落 marker 再按 delay 休眠，最后写小 PNG 或
// 17MiB 超大 PNG（用于上限断言）。全部由环境变量驱动，零外部二进制依赖。
func w4bFakeNpx(t *testing.T, delay string, big bool, markerDir string) string {
	t.Helper()
	dir := t.TempDir()
	small := filepath.Join(dir, "small.png")
	if err := os.WriteFile(small, fakePNG(8, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"playwright\" ] && [ \"$2\" = \"--version\" ]; then echo \"Version 1.0.0-fake\"; exit 0; fi\n" +
		"last=''\n" +
		"full=0\n" +
		"for a in \"$@\"; do last=\"$a\"; if [ \"$a\" = '--full-page' ]; then full=1; fi; done\n" +
		"if [ \"$full\" = '1' ]; then\n" +
		"  if [ -n \"$ARTEX_W4B_MARKER\" ]; then touch \"$ARTEX_W4B_MARKER/$$\"; fi\n" +
		"  sleep \"$ARTEX_W4B_DELAY\"\n" +
		"  if [ \"$ARTEX_W4B_BIG\" = '1' ]; then\n" +
		"    { printf '\\211PNG\\r\\n\\032\\n'; dd if=/dev/zero bs=1048576 count=17 2>/dev/null; } > \"$last\"\n" +
		"  else\n" +
		"    cp \"$ARTEX_W4B_PNG\" \"$last\"\n" +
		"  fi\n" +
		"else\n" +
		"  cp \"$ARTEX_W4B_PNG\" \"$last\"\n" +
		"fi\n"
	npx := filepath.Join(dir, "fake-npx")
	if err := os.WriteFile(npx, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_W4B_PNG", small)
	t.Setenv("ARTEX_W4B_DELAY", delay)
	if big {
		t.Setenv("ARTEX_W4B_BIG", "1")
	} else {
		t.Setenv("ARTEX_W4B_BIG", "0")
	}
	if markerDir != "" {
		t.Setenv("ARTEX_W4B_MARKER", markerDir)
	} else {
		t.Setenv("ARTEX_W4B_MARKER", "")
	}
	return npx
}

func w4bWaitMarkers(t *testing.T, dir string, want int) int {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(dir)
		if len(entries) >= want {
			return len(entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
	entries, _ := os.ReadDir(dir)
	return len(entries)
}

// w4bGateCapacity 是期望的进程级并发闸容量（要求 2–4）。
const w4bGateCapacity = 3

func TestW4bRendererConcurrencyGate(t *testing.T) {
	marker := t.TempDir()
	p := &PlaywrightRenderer{Npx: w4bFakeNpx(t, "0.6", false, marker)}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make([]error, w4bGateCapacity)
	for i := 0; i < w4bGateCapacity; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = p.RenderHTML(ctx, []byte("<html>ok</html>"))
		}(i)
	}
	if got := w4bWaitMarkers(t, marker, w4bGateCapacity); got < w4bGateCapacity {
		t.Fatalf("夹具未进入 %d 个并发真实截图阶段，实际 %d", w4bGateCapacity, got)
	}
	// 所有名额占满时的第 4 个请求：必须明确拒绝，且不得再 fork 渲染子进程。
	_, busyErr := p.RenderHTML(ctx, []byte("<html>overflow</html>"))
	if busyErr == nil {
		t.Fatal("进程级并发闸已满时应拒绝超限请求，实际放行（缺并发闸）")
	}
	if !errors.Is(busyErr, ErrRendererBusy) {
		t.Fatalf("超限错误应归类 ErrRendererBusy，实际: %v", busyErr)
	}
	if !errors.Is(busyErr, ErrRendererUnavailable) {
		t.Fatalf("ErrRendererBusy 应仍落在 ErrRendererUnavailable 503 分型: %v", busyErr)
	}
	if !strings.Contains(busyErr.Error(), "并发") {
		t.Fatalf("超限错误应给明确并发饱和文案，实际: %v", busyErr)
	}
	entries, _ := os.ReadDir(marker)
	if len(entries) != w4bGateCapacity {
		t.Fatalf("超限请求不应启动额外渲染子进程: markers=%d want=%d", len(entries), w4bGateCapacity)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("闸内合法渲染 %d 回归: %v", i, err)
		}
	}
	// 名额归还后合法渲染仍成功（无闸泄漏、错误语义不破坏）。
	png, err := p.RenderHTML(ctx, []byte("<html>after</html>"))
	if err != nil {
		t.Fatalf("释放后合法渲染应成功: %v", err)
	}
	if _, _, err := renderstore.PNGDimensions(png); err != nil {
		t.Fatalf("产物不是合法 PNG: %v", err)
	}
}

func TestW4bRenderPNGBytesCap(t *testing.T) {
	p := &PlaywrightRenderer{Npx: w4bFakeNpx(t, "0", true, "")}
	png, err := p.RenderHTML(context.Background(), []byte("<html>huge</html>"))
	if err == nil {
		t.Fatalf("17MiB 截图应被 PNG 字节上限拒绝，实际全量读入 %d 字节", len(png))
	}
	if !errors.Is(err, ErrRenderFailed) {
		t.Fatalf("超上限应归类 ErrRenderFailed（不破坏既有错误语义）: %v", err)
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超上限应给明确文案: %v", err)
	}
}

// TestW4bReadPNGCapped 钉住 Stat + LimitReader 双重护栏：超限先按 Stat 拒；
// LimitReader 保证即使文件在 Stat 后增长也不会无界读入。
func TestW4bReadPNGCapped(t *testing.T) {
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok.png")
	png := fakePNG(16, 16)
	if err := os.WriteFile(ok, png, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readPNGCapped(ok, maxRenderPNGBytes)
	if err != nil || len(got) != len(png) {
		t.Fatalf("合法截图应完整读回: n=%d err=%v", len(got), err)
	}
	big := filepath.Join(dir, "big.png")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxRenderPNGBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, err := readPNGCapped(big, maxRenderPNGBytes); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超 16MiB 应 Stat 先行拒绝: %v", err)
	}
}
