//go:build !windows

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
