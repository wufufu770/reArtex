// K-10 设备桥接层测试。无真机环境（本仓库当前无 adb/idevice*、无 USB
// 设备），所以这里测的正是 fail-closed 面与纯函数闸门：工具缺失显式
// ErrToolMissing（不猜测、不降级）、scope 匹配的边界语义、shell 白名单
// 与 su 递归展开。真机命令串标定登记为 K-10 差异。
package device

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBridgeForPlatformGate(t *testing.T) {
	if b, err := BridgeFor(PlatformAndroid); err != nil || b == nil {
		t.Fatalf("android 桥构建失败: %v", err)
	}
	if b, err := BridgeFor(PlatformIOS); err != nil || b == nil {
		t.Fatalf("ios 桥构建失败: %v", err)
	}
	if _, err := BridgeFor("windows"); !errors.Is(err, ErrUnknownPlatform) {
		t.Fatalf("未知平台应拒绝，got %v", err)
	}
}

// 卡面验收①③的桥接面：工具缺失 = 显式拒绝（fail-closed），不做能力降级。
func TestDroidBridgeFailsClosedWithoutADB(t *testing.T) {
	b := NewDroidBridge()
	ctx := context.Background()
	if _, err := b.Shell(ctx, "SERIAL1", "id"); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("adb 缺失时 Shell 应 ErrToolMissing，got %v", err)
	}
	if _, err := b.ListFiles(ctx, "SERIAL1", "/sdcard"); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("adb 缺失时 ListFiles 应 ErrToolMissing，got %v", err)
	}
	if _, err := b.StartCapture(ctx, "SERIAL1"); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("adb 缺失时 StartCapture 应 ErrToolMissing，got %v", err)
	}
	if _, err := b.StopCapture(ctx, "SERIAL1", strings.Repeat("a", 32)); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("adb 缺失时 StopCapture 应 ErrToolMissing，got %v", err)
	}
	if err := b.DebugApp(ctx, "SERIAL1", "com.example.app"); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("adb 缺失时 DebugApp 应 ErrToolMissing，got %v", err)
	}
}

func TestSentinelBridgeFailsClosed(t *testing.T) {
	b := NewSentinelBridge()
	ctx := context.Background()
	if _, err := b.Shell(ctx, "UDID1", "id"); err == nil {
		t.Fatalf("iOS shell 无工具链必须拒绝")
	}
	if _, err := b.StartCapture(ctx, "UDID1"); err == nil {
		t.Fatalf("iOS 抓包无工具链必须拒绝")
	}
}

// 卡面验收③：scope 外的路径/包名调用被拒绝。这里测纯函数闸的边界语义。
func TestScopeMatching(t *testing.T) {
	scope := "/data/data/com.example.app, /sdcard/Android/data/com.example.app, com.example.app, com.example.other"
	if !PathInScope(scope, "/data/data/com.example.app/files/cache") {
		t.Fatalf("scope 内前缀路径应放行")
	}
	if !PathInScope(scope, "/data/data/com.example.app") {
		t.Fatalf("恰好等于前缀的路径应放行")
	}
	if PathInScope(scope, "/data/data/com.example.appx") {
		t.Fatalf("前缀粘滞（com.example.appx≠com.example.app）必须拒绝")
	}
	if PathInScope(scope, "/data/local/tmp") {
		t.Fatalf("scope 外路径必须拒绝")
	}
	if PathInScope(scope, "") || PathInScope("", "/data/data/com.example.app") {
		t.Fatalf("空路径/空 scope 全拒")
	}
	if !BundleInScope(scope, "com.example.app") {
		t.Fatalf("scope 内包名应放行")
	}
	if BundleInScope(scope, "com.other.app") {
		t.Fatalf("scope 外包名必须拒绝")
	}
	if BundleInScope(scope, "") {
		t.Fatalf("空包名必须拒绝")
	}
}

// 卡面验收③：shell 命令串引用 scope 外路径 → 拒绝（pathguard 式白名单）。
func TestCommandPathsInScope(t *testing.T) {
	scope := "/data/data/com.example.app"
	if err := CommandPathsInScope(scope, "cat /data/data/com.example.app/files/x.txt"); err != nil {
		t.Fatalf("scope 内路径命令应放行: %v", err)
	}
	if err := CommandPathsInScope(scope, "cat /etc/shadow"); !errors.Is(err, ErrDeviceOutOfScope) {
		t.Fatalf("scope 外路径命令必须拒绝，got %v", err)
	}
	if err := CommandPathsInScope(scope, "id"); err != nil {
		t.Fatalf("无路径 token 的命令应放行: %v", err)
	}
}

// 实现层命令白名单（非 shell 直通的卡面要求）：白名单外命令拒绝，
// su -c 递归展开后再过白名单。
func TestDroidShellWhitelist(t *testing.T) {
	b := NewDroidBridge()
	if _, err := b.flatten("id"); err != nil {
		t.Fatalf("白名单内命令应放行: %v", err)
	}
	if _, err := b.flatten("reboot now"); err == nil {
		t.Fatalf("白名单外命令必须拒绝")
	}
	if _, err := b.flatten(""); err == nil {
		t.Fatalf("空命令必须拒绝")
	}
	// su 递归：内层白名单内放行。
	if toks, err := b.flatten("su -c 'dumpsys package com.example.app'"); err != nil || len(toks) == 0 {
		t.Fatalf("su -c 白名单内应放行: %v", err)
	}
	// su 递归：内层白名单外拒绝——su 不是绕过白名单的门。
	if _, err := b.flatten("su -c 'reboot'"); err == nil {
		t.Fatalf("su -c 白名单外必须拒绝")
	}
	// su 非法形态拒绝（不给任意参数留口子）。
	if _, err := b.flatten("su nobody -c id"); err == nil {
		t.Fatalf("su 非白名单形态必须拒绝")
	}
	// 白名单可注入面：自定义白名单收紧后默认命令也拒绝。
	b2 := &DroidBridge{ShellAllow: []string{"id"}}
	if _, err := b2.flatten("cat /etc/passwd"); err == nil {
		t.Fatalf("收紧后的白名单必须生效")
	}
}

// captureID 是 128bit 随机 hex（设备端文件名派生源，可预测 id 会被
// 并发抓包互相覆盖/碰撞）。
func TestNewCaptureID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 16; i++ {
		id, err := newCaptureID()
		if err != nil {
			t.Fatalf("newCaptureID: %v", err)
		}
		if len(id) != 32 || strings.ContainsAny(id, "ghijklmnopqrstuvwxyz") {
			t.Fatalf("captureID 应为 32 位 hex，got %q", id)
		}
		if seen[id] {
			t.Fatalf("captureID 碰撞: %s", id)
		}
		seen[id] = true
	}
}

// 0.18.3：adb shell 会把 argv 重新拼成一条命令交给设备端 sh 解释，所以元字符
// 必须整串拒绝——只闸首 token（且先剥元字符）等于放行 `ls; reboot`。
func TestDroidShellRejectsMetachars(t *testing.T) {
	b := NewDroidBridge()
	bad := []string{
		"ls; reboot",
		"ls && reboot",
		"ls | reboot",
		"id > /sdcard/x",
		"cat $(id)",
		"cat `id`",
		"id &",
		"ls\nreboot",
		"cat /sdcard/*",
		"cat '/etc/passwd'",
		"su -c 'id; reboot'",
	}
	for _, cmd := range bad {
		if _, err := b.flatten(cmd); err == nil {
			t.Fatalf("含元字符的命令必须拒绝: %q", cmd)
		}
	}
	// 白名单内、纯安全字符的命令仍放行（不误伤既有合法形态）。
	for _, cmd := range []string{
		"id",
		"dumpsys package com.example.app",
		"getprop ro.build.version.sdk",
		"su -c 'dumpsys package com.example.app'",
	} {
		if _, err := b.flatten(cmd); err != nil {
			t.Fatalf("白名单内安全命令应放行 %q: %v", cmd, err)
		}
	}
}

// 0.18.3：同样进设备端 shell 的 ListFiles 路径与 StopCapture 的 captureID
// （后者还派生宿主机 pull 落盘路径）必须在触碰 adb 之前被拒。
func TestDroidRejectsInjectionBeforeTouchingADB(t *testing.T) {
	b := NewDroidBridge()
	ctx := context.Background()
	if _, err := b.ListFiles(ctx, "SERIAL1", "/sdcard; reboot"); err == nil || errors.Is(err, ErrToolMissing) {
		t.Fatalf("ListFiles 注入路径应在触碰 adb 前拒绝: %v", err)
	}
	for _, bad := range []string{"cid; reboot", "../../etc/evil", "cid", strings.Repeat("A", 32)} {
		if _, err := b.StopCapture(ctx, "SERIAL1", bad); err == nil || errors.Is(err, ErrToolMissing) {
			t.Fatalf("StopCapture 非法 captureID %q 应在触碰 adb 前拒绝: %v", bad, err)
		}
	}
	if !validCaptureID(strings.Repeat("a", 32)) {
		t.Fatal("32 位小写 hex 应合法")
	}
}
