package renderpipeline

// 任务 2.1：renderpipeline 侧 /dev/shm 低于 1GB 告警（告警不误伤正常渲染）。
import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/playwrightguard"
	"github.com/Autumn-27/artex/renderstore"
)

func TestArch21RenderShmLowWarning(t *testing.T) {
	marker := t.TempDir()
	p := &PlaywrightRenderer{Npx: arch21FakeNpx(t, false, marker)}
	g := playwrightguard.NewWatchdog()
	if g.MinShmBytes != playwrightguard.DefaultMinShmBytes || g.MinShmBytes < 1<<30 {
		t.Fatalf("默认 /dev/shm 告警阈值应 ≥1GB，实际 %d", g.MinShmBytes)
	}
	var warns atomic.Int64
	g.ShmPath = t.TempDir()
	g.PollInterval = 10 * time.Millisecond
	g.Sampler = func(pid int) (playwrightguard.Stats, error) {
		return playwrightguard.Stats{
			PID: pid,
			Shm: playwrightguard.ShmInfo{Path: g.ShmPath, AvailableBytes: 64 << 20, TotalBytes: 64 << 20},
		}, nil
	}
	g.OnWarn = func(playwrightguard.Stats, string) { warns.Add(1) }
	p.Guard = g

	png, err := p.RenderHTML(context.Background(), []byte("<html>low-shm</html>"))
	if err != nil {
		t.Fatalf("低 shm 应告警但不误伤正常渲染: %v", err)
	}
	if _, _, err := renderstore.PNGDimensions(png); err != nil {
		t.Fatal(err)
	}
	if warns.Load() == 0 {
		t.Fatal("/dev/shm 64MiB 低于 1GB 阈值必须告警，实际零告警")
	}
}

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
