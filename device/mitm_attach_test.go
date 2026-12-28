package device

// ARCH-2.3：设备并入同一 MITM 中心——设备侧代理配置下发（红→绿断言）。
// 硬要求：Android 走 adb reverse + 设备全局代理指向平台受控的本地转发端，
// 端口严格校验，不进设备 shell 元字符解释面；iOS 保持 fail-closed。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeAdbLog(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "adb.args")
	adb := filepath.Join(dir, "adb")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARTEX_TEST_ADB_LOG\"\nexit 0\n"
	if err := os.WriteFile(adb, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ARTEX_TEST_ADB_LOG", logPath)
	return adb, logPath
}

func TestDroidAttachHTTPProxyIssuesSameMITMConfig(t *testing.T) {
	_, logPath := fakeAdbLog(t)
	b := NewDroidBridge()
	ctx := context.Background()

	if err := b.AttachHTTPProxy(ctx, "SERIAL-23", "41234"); err != nil {
		t.Fatalf("AttachHTTPProxy 应成功: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if !strings.Contains(log, "-s SERIAL-23 reverse tcp:41234 tcp:41234") {
		t.Fatalf("缺少 adb reverse 端口映射: %q", log)
	}
	if !strings.Contains(log, "-s SERIAL-23 shell settings put global http_proxy 127.0.0.1:41234") {
		t.Fatalf("缺少设备端全局代理下发: %q", log)
	}
	// 不得在设备端安装常驻服务或写持久化脚本（无持久化边界）。
	if strings.Contains(log, "install") || strings.Contains(log, ">") || strings.Contains(log, "&") {
		t.Fatalf("代理配置不得安装常驻服务或写文件: %q", log)
	}

	if err := b.DetachHTTPProxy(ctx, "SERIAL-23", "41234"); err != nil {
		t.Fatalf("DetachHTTPProxy 应成功: %v", err)
	}
	raw, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log = string(raw)
	if !strings.Contains(log, "settings delete global http_proxy") ||
		!strings.Contains(log, "reverse --remove tcp:41234") {
		t.Fatalf("detach 须清理设备端代理与 reverse 映射: %q", log)
	}
}

func TestDroidAttachHTTPProxyRejectsBadPortBeforeADB(t *testing.T) {
	_, logPath := fakeAdbLog(t)
	b := NewDroidBridge()
	for _, bad := range []string{"", "0", "65536", "41234; reboot", "41234/tcp", "-1", "abc", " 41234 "} {
		if err := b.AttachHTTPProxy(context.Background(), "SERIAL-23", bad); err == nil {
			t.Fatalf("非法端口 %q 必须拒绝", bad)
		}
		if _, err := os.Stat(logPath); err == nil {
			t.Fatalf("非法端口 %q 不得触碰 adb", bad)
		}
		if err := b.DetachHTTPProxy(context.Background(), "SERIAL-23", bad); err == nil {
			t.Fatalf("Detach 非法端口 %q 必须拒绝", bad)
		}
	}
}

func TestSentinelAttachHTTPProxyFailsClosed(t *testing.T) {
	b := NewSentinelBridge()
	if err := b.AttachHTTPProxy(context.Background(), "UDID-23", "41234"); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("iOS 代理配置应 fail-closed，got %v", err)
	}
	if err := b.DetachHTTPProxy(context.Background(), "UDID-23", "41234"); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("iOS 代理清理应 fail-closed，got %v", err)
	}
}
