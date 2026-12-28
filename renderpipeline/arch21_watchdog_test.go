package renderpipeline

// 任务 2.1 红→绿回归（renderpipeline 侧）：
// 渲染卡死时有界超时强杀整进程组并重建一次，重建成功返回 PNG，
// 卡死进程不得残留；既有并发闸与超时语义不放宽。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/artex/renderstore"
)

func arch21FakeNpx(t *testing.T, hangFirst bool, markerDir string) string {
	t.Helper()
	dir := t.TempDir()
	small := filepath.Join(dir, "small.png")
	if err := os.WriteFile(small, fakePNG(8, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = 'playwright' ] && [ \"$2\" = '--version' ]; then echo 'Version 1.0.0-fake'; exit 0; fi\n" +
		"last=''\n" +
		"full=0\n" +
		"for a in \"$@\"; do last=\"$a\"; if [ \"$a\" = '--full-page' ]; then full=1; fi; done\n" +
		"if [ \"$full\" = '1' ] && [ \"$ARTEX_RP_HANG_FIRST\" = '1' ]; then\n" +
		"  n=$(cat \"$ARTEX_RP_COUNTER\" 2>/dev/null || echo 0)\n" +
		"  n=$((n+1))\n" +
		"  echo \"$n\" > \"$ARTEX_RP_COUNTER\"\n" +
		"  if [ \"$n\" = '1' ]; then\n" +
		"    echo $$ > \"$ARTEX_RP_MARKER/first.pid\"\n" +
		"    sleep 30\n" +
		"    exit 0\n" +
		"  fi\n" +
		"fi\n" +
		"cp \"$ARTEX_RP_PNG\" \"$last\"\n"
	npx := filepath.Join(dir, "fake-npx")
	if err := os.WriteFile(npx, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_RP_PNG", small)
	t.Setenv("ARTEX_RP_COUNTER", filepath.Join(dir, "counter"))
	t.Setenv("ARTEX_RP_MARKER", markerDir)
	if hangFirst {
		t.Setenv("ARTEX_RP_HANG_FIRST", "1")
	} else {
		t.Setenv("ARTEX_RP_HANG_FIRST", "0")
	}
	return npx
}

func TestArch21RenderTimeoutKillsAndRebuilds(t *testing.T) {
	marker := t.TempDir()
	p := &PlaywrightRenderer{Npx: arch21FakeNpx(t, true, marker), Timeout: 350 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	png, err := p.RenderHTML(ctx, []byte("<html>arch21</html>"))
	if err != nil {
		t.Fatalf("卡死一次后应强杀重建并成功出图: %v", err)
	}
	if _, _, err := renderstore.PNGDimensions(png); err != nil {
		t.Fatalf("重建后产物不是合法 PNG: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(marker, "first.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("卡死渲染进程 %d 应已被强杀，实际 %v", pid, err)
	}
	count, _ := os.ReadFile(os.Getenv("ARTEX_RP_COUNTER"))
	if strings.TrimSpace(string(count)) != "2" {
		t.Fatalf("应恰好 1 次卡死 + 1 次重建（共 2 次真实截图），counter=%q", count)
	}
}
