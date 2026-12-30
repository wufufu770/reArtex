//go:build !windows

// 任务 2.1（Playwright 隔离 + /dev/shm 监控 + 僵死自愈）红→绿断言。
// 全夹具不依赖 PG/真实 Chromium：用假命令、可控 /proc 根与可控采样器驱动。
package playwrightguard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestEnsureMCPIsolation 钉住 MCP 隔离参数装配：
//   - 必带 --isolated（每会话全新无状态 profile，不落盘 cookie/localStorage）
//   - 必剔除与 --isolated 互斥的 --user-data-dir（官方文档明确二者不可并用）
//   - 按任务注入 --storage-state=<path>
//   - 与既有 --headless / --proxy-server / --proxy-bypass 完全兼容
//   - 不往 @playwright/mcp 塞它不支持的 --disable-dev-shm-usage（官方 CLI 选项表无此项）
func TestEnsureMCPIsolation(t *testing.T) {
	base := []string{
		"--headless",
		"--user-data-dir=/tmp/persistent-profile",
		"--proxy-server", "http://127.0.0.1:8788",
		"--proxy-bypass=localhost",
	}
	got := EnsureMCPIsolation(base, "/state/task-7.json")
	for _, want := range []string{"--headless", "--proxy-server", "http://127.0.0.1:8788", "--proxy-bypass=localhost", "--isolated", "--storage-state=/state/task-7.json"} {
		if !containsStr(got, want) {
			t.Fatalf("隔离装配缺少 %q，实际 argv=%v", want, got)
		}
	}
	if containsPrefix(got, "--user-data-dir") || containsPrefix(got, "--disable-dev-shm-usage") {
		t.Fatalf("不得保留持久化 profile 或注入 MCP 不支持的 shm CLI 参数: %v", got)
	}
	// 幂等 + 不修改入参
	again := EnsureMCPIsolation(got, "/state/task-7.json")
	if !reflect.DeepEqual(got, again) || countFlag(got, "--isolated") != 1 || countFlag(got, "--storage-state=") != 1 {
		t.Fatalf("隔离装配应幂等: %v vs %v", got, again)
	}
	if containsStr(base, "--isolated") {
		t.Fatal("EnsureMCPIsolation 不应修改入参切片")
	}
	// 空格形态的 --user-data-dir / --storage-state 同样剥掉
	spaced := EnsureMCPIsolation([]string{"--headless", "--user-data-dir", "/tmp/p", "--storage-state", "/old.json"}, "")
	if containsStr(spaced, "/tmp/p") || containsStr(spaced, "/old.json") || !containsStr(spaced, "--isolated") {
		t.Fatalf("空格形态旧状态参数未清除: %v", spaced)
	}
}

// TestTaskStorageStatePath 钉住按任务/会话派生隔离状态路径与 fail-closed：
// 身份未知（taskID=0 且 sessionID=""）绝不派生共享路径。
func TestTaskStorageStatePath(t *testing.T) {
	dir := t.TempDir()
	p1, ok1 := TaskStorageStatePath(dir, 7, "")
	p2, ok2 := TaskStorageStatePath(dir, 8, "")
	if !ok1 || !ok2 || p1 == p2 {
		t.Fatalf("不同任务必须派生不同的 storage-state 路径: %q / %q", p1, p2)
	}
	if p1, err := filepath.Rel(dir, p1); err != nil || strings.HasPrefix(p1, "..") {
		t.Fatalf("状态路径应落在 stateDir 内: %q", p1)
	}
	s1, sok1 := TaskStorageStatePath(dir, 0, "conv/../secret")
	s2, sok2 := TaskStorageStatePath(dir, 0, "conv-other")
	if !sok1 || !sok2 || s1 == s2 || strings.Contains(s1, "..") {
		t.Fatalf("会话状态路径须哈希化且互不共享: %q / %q", s1, s2)
	}
	if p, ok := TaskStorageStatePath(dir, 0, ""); ok || p != "" {
		t.Fatalf("身份未知不得派生共享状态路径: %q %v", p, ok)
	}
}

// TestCheckShmWarnBelowThreshold 钉住 /dev/shm 低于 ≥1GB 阈值时告警（不误伤正常容量）。
func TestCheckShmWarnBelowThreshold(t *testing.T) {
	w := NewWatchdog()
	w.ShmPath = t.TempDir() // statfs 对空临时目录生效；阈值用注入的可用字节判定
	var warns int64
	// 注入一个 64MiB 可用（Docker 默认 /dev/shm 容量）的采样结果。
	w.Sampler = func(pid int) (Stats, error) {
		return Stats{PID: pid, Shm: ShmInfo{Path: w.ShmPath, AvailableBytes: 64 << 20, TotalBytes: 64 << 20}}, nil
	}
	w.OnWarn = func(s Stats, reason string) {
		if reason != "shm-low" {
			t.Errorf("告警原因应为 shm-low，实际 %q", reason)
		}
		atomic.AddInt64(&warns, 1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	w.PollInterval = 10 * time.Millisecond
	w.Watch(ctx, os.Getpid())
	if atomic.LoadInt64(&warns) == 0 {
		t.Fatal("/dev/shm 低于 1GB 阈值必须告警，实际零告警")
	}

	// 容量充足时不得告警，也不得误杀。
	warns = 0
	w.Sampler = func(pid int) (Stats, error) {
		return Stats{PID: pid, Shm: ShmInfo{Path: w.ShmPath, AvailableBytes: DefaultMinShmBytes + 1, TotalBytes: 2 * DefaultMinShmBytes}, TreeRSSBytes: 1 << 20}, nil
	}
	w.OnKill = func(Stats, string) { t.Error("容量充足不应触发强杀") }
	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	w.Watch(ctx2, os.Getpid())
	if atomic.LoadInt64(&warns) != 0 {
		t.Fatal("/dev/shm 充足时不应告警")
	}
}

// TestWatchdogKillsTreeOnMemoryOverflow 钉住进程树内存超限时强杀整进程组（含子进程）。
func TestWatchdogKillsTreeOnMemoryOverflow(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30")
	SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = KillProcessGroup(cmd.Process); _ = cmd.Wait() }()

	w := NewWatchdog()
	w.PollInterval = 10 * time.Millisecond
	w.ShmPath = t.TempDir()
	var killed atomic.Int64
	w.Sampler = func(pid int) (Stats, error) {
		return Stats{PID: pid, Shm: ShmInfo{Path: w.ShmPath, AvailableBytes: 2 * DefaultMinShmBytes}, TreeRSSBytes: w.MaxTreeRSSBytes + 1}, nil
	}
	w.OnKill = func(Stats, string) { killed.Add(1) }
	reason := w.Watch(context.Background(), cmd.Process.Pid)
	if reason != "tree-rss" || killed.Load() != 1 {
		t.Fatalf("进程树内存超限应强杀整组并回传原因: reason=%q killed=%d", reason, killed.Load())
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("被强杀的进程不应正常退出")
	}
}

// TestSupervisorKillsAndRebuildsOnTimeout 钉住有界超时强杀整进程组并自动重建：
// 第一次尝试卡死（留下 pid marker），第二次尝试成功；卡死进程必须真的被杀掉。
func TestSupervisorKillsAndRebuildsOnTimeout(t *testing.T) {
	dir := t.TempDir()
	var attempts atomic.Int32
	spec := Spec{
		Name:        "fake-browser",
		Timeout:     250 * time.Millisecond,
		MaxRestarts: 1,
		ShmPath:     dir,
		Build: func(attempt int) (*exec.Cmd, error) {
			n := attempts.Add(1)
			pidFile := filepath.Join(dir, "pid")
			if n == 1 {
				return exec.Command("sh", "-c", "echo $$ > "+pidFile+"; sleep 30"), nil
			}
			return exec.Command("sh", "-c", "echo ok > "+filepath.Join(dir, "rebuilt")), nil
		},
	}
	spec.Sampler = func(pid int) (Stats, error) {
		return Stats{PID: pid, Shm: ShmInfo{Path: dir, AvailableBytes: 2 * DefaultMinShmBytes}}, nil
	}
	res, err := spec.Run(context.Background())
	if err != nil {
		t.Fatalf("超时后重建应成功: %v", err)
	}
	if res.Attempts != 2 || res.Kills != 1 || attempts.Load() != 2 {
		t.Fatalf("应有 1 次强杀 + 1 次重建: %+v attempts=%d", res, attempts.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "rebuilt")); err != nil {
		t.Fatalf("重建后的进程未成功执行: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	hungPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(hungPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("卡死进程 %d 应已被强杀，实际 %v", hungPID, err)
	}
}

// TestSupervisorNoUnboundedRebuild 钉住重建次数有界：全部尝试超时即返回 ErrSupervisorTimeout。
func TestSupervisorNoUnboundedRebuild(t *testing.T) {
	dir := t.TempDir()
	var attempts atomic.Int32
	spec := Spec{
		Name:        "always-hang",
		Timeout:     120 * time.Millisecond,
		MaxRestarts: 99, // 即使注入无界值也必须收敛到上限
		ShmPath:     dir,
		Build: func(int) (*exec.Cmd, error) {
			attempts.Add(1)
			return exec.Command("sh", "-c", "sleep 30"), nil
		},
	}
	spec.Sampler = func(pid int) (Stats, error) {
		return Stats{PID: pid, Shm: ShmInfo{Path: dir, AvailableBytes: 2 * DefaultMinShmBytes}}, nil
	}
	_, err := spec.Run(context.Background())
	if !errors.Is(err, ErrSupervisorTimeout) {
		t.Fatalf("持续卡死应返回 ErrSupervisorTimeout，实际 %v", err)
	}
	if attempts.Load() != maxSupervisorAttempts {
		t.Fatalf("重建次数应收敛到 %d，实际 %d", maxSupervisorAttempts, attempts.Load())
	}
}

// TestProcTreeRSSAndGroupKill 钉住 /proc 进程树 RSS 采样与 -pid 整组回收：
// 父 sh 与 sleep 子进程都在同一进程组，强杀后子进程不得残留。
func TestProcTreeRSSAndGroupKill(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30")
	SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = KillProcessGroup(cmd.Process); _ = cmd.Wait() }()
	deadline := time.Now().Add(2 * time.Second)
	var rss uint64
	for time.Now().Before(deadline) {
		var err error
		rss, err = ProcTreeRSS("/proc", cmd.Process.Pid)
		if err == nil && rss > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rss == 0 {
		t.Fatal("真实 /proc 进程树 RSS 采样应 > 0")
	}
	child := findChildPID(t, "/proc", cmd.Process.Pid)
	if child <= 0 {
		t.Fatal("未观察到 sh 的 sleep 子进程")
	}
	if err := KillProcessGroup(cmd.Process); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(child, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(child, 0); err == nil {
		t.Fatalf(" grandchildren %d 仍在，说明未按 -pid 杀整进程组", child)
	}
}

func findChildPID(t *testing.T, procRoot string, parent int) int {
	t.Helper()
	entries, _ := os.ReadDir(procRoot)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "status"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "PPid:") {
				fields := strings.Fields(line[len("PPid:"):])
				if len(fields) > 0 {
					if pp, err := strconv.Atoi(fields[0]); err == nil && pp == parent {
						if pid, err := strconv.Atoi(e.Name()); err == nil {
							return pid
						}
					}
				}
				break
			}
		}
	}
	return 0
}

func containsStr(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func containsPrefix(xs []string, prefix string) bool {
	for _, x := range xs {
		if strings.HasPrefix(x, prefix) {
			return true
		}
	}
	return false
}

func countFlag(xs []string, prefix string) int {
	n := 0
	for _, x := range xs {
		if strings.HasPrefix(x, prefix) {
			n++
		}
	}
	return n
}
