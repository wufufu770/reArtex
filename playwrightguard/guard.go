// Package playwrightguard 是 Playwright 浏览器进程的隔离与资源护栏（架构交付 2.1）。
//
// 三件事，全部有界、fail-closed（资源面）或 fail-visible（告警面）：
//  1. 会话隔离参数装配：给 @playwright/mcp 补 --isolated、按任务注入 --storage-state，
//     并剔除与之互斥的持久化 --user-data-dir（官方文档明确二者不可并用）；
//  2. /dev/shm 与进程树内存监控：/dev/shm 可用低于 1GB 告警，进程树 RSS 超限
//     强杀整进程组（Setpgid + -pid，不留 chromium 孤儿）；
//  3. 有界超时自愈：卡死进程被强杀后按有界次数重建，超时/冷却语义零放宽。
//
// 本包刻意不依赖 db/traffic/agent，保持独立可测；也不触碰 Tier-0 前缀。
package playwrightguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"reflect"
	"syscall"
	"time"
)

const (
	// DefaultMinShmBytes 是 /dev/shm 告警阈值（1 GiB；官方 Docker 文档建议 1gb，
	// 默认 64MB 对 Chromium 太小）。低于该值告警但不中断渲染/会话（fail-visible）。
	DefaultMinShmBytes uint64 = 1 << 30
	// DefaultMaxTreeRSSBytes 是单棵浏览器进程树 RSS 强杀上限（1.5 GiB）。
	DefaultMaxTreeRSSBytes uint64 = 1536 << 20
	// DefaultPollInterval 是 watchdog 采样周期。
	DefaultPollInterval = 2 * time.Second
	// maxSupervisorAttempts 是有界重建硬上限（1 次初始 + 最多 2 次重建）。
	maxSupervisorAttempts = 3
)

var (
	ErrSupervisorTimeout  = errors.New("playwrightguard: 渲染/浏览器进程有界超时")
	ErrSupervisorResource = errors.New("playwrightguard: 浏览器进程树内存超限")
	ErrProcessGone        = errors.New("playwrightguard: 进程已退出")
)

// ShmInfo 是一次 /dev/shm 容量采样。
type ShmInfo struct {
	Path           string
	AvailableBytes uint64
	TotalBytes     uint64
}

// Stats 是一次完整的资源采样。
type Stats struct {
	PID          int
	Shm          ShmInfo
	TreeRSSBytes uint64
}

// Sampler 可注入采样器（单测用它复现 64MiB /dev/shm 与 RSS 超限，不依赖宿主机容量）。
type Sampler func(pid int) (Stats, error)

// Watchdog 监控单个浏览器进程组的 /dev/shm 与进程树内存。
type Watchdog struct {
	MinShmBytes     uint64
	MaxTreeRSSBytes uint64
	PollInterval    time.Duration
	ShmPath         string // 默认 /dev/shm
	ProcRoot        string // 默认 /proc
	Sampler         Sampler
	OnWarn          func(Stats, string) // reason: "shm-low" / "shm-unreadable"
	OnKill          func(Stats, string) // reason: "tree-rss"
	Logf            func(string, ...any)
}

func NewWatchdog() *Watchdog {
	return &Watchdog{
		MinShmBytes:     DefaultMinShmBytes,
		MaxTreeRSSBytes: DefaultMaxTreeRSSBytes,
		PollInterval:    DefaultPollInterval,
		ShmPath:         "/dev/shm",
		ProcRoot:        "/proc",
	}
}

func (w *Watchdog) logf(format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
		return
	}
	log.Printf("[playwrightguard] "+format, args...)
}

func (w *Watchdog) sample(pid int) (Stats, error) {
	if w.Sampler != nil {
		return w.Sampler(pid)
	}
	shmPath := w.ShmPath
	if shmPath == "" {
		shmPath = "/dev/shm"
	}
	procRoot := w.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	shm, err := CheckShm(shmPath)
	if err != nil {
		if w.OnWarn != nil {
			w.OnWarn(Stats{PID: pid, Shm: ShmInfo{Path: shmPath}}, "shm-unreadable")
		}
		w.logf("/dev/shm 读取失败（无法判定容量）: %v", err)
	}
	rss, err := ProcTreeRSS(procRoot, pid)
	if err != nil {
		return Stats{}, err
	}
	return Stats{PID: pid, Shm: shm, TreeRSSBytes: rss}, nil
}

// Watch  polls until ctx is done, the process is reaped by the caller, or the
// process tree exceeds its RSS ceiling (in which case the whole process group is
// killed and "tree-rss" is returned). /dev/shm pressure only warns.
func (w *Watchdog) Watch(ctx context.Context, pid int) string {
	minShm := w.MinShmBytes
	if minShm == 0 {
		minShm = DefaultMinShmBytes
	}
	maxRSS := w.MaxTreeRSSBytes
	if maxRSS == 0 {
		maxRSS = DefaultMaxTreeRSSBytes
	}
	interval := w.PollInterval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	warnLow := false
	ticks := 0
	for {
		s, err := w.sample(pid)
		if errors.Is(err, ErrProcessGone) {
			return "" // 进程自然退出，watchdog 随进程收尾
		}
		if err == nil {
			low := s.Shm.AvailableBytes < minShm && s.Shm.TotalBytes > 0
			if low && (!warnLow || ticks%10 == 0) && w.OnWarn != nil {
				w.OnWarn(s, "shm-low")
			}
			warnLow = low
			if maxRSS > 0 && s.TreeRSSBytes > maxRSS {
				if p, ferr := os.FindProcess(pid); ferr == nil {
					_ = KillProcessGroup(p)
				}
				w.logf("进程 %d 树内存 %d 字节超过上限 %d 字节，已强杀整进程组", pid, s.TreeRSSBytes, maxRSS)
				if w.OnKill != nil {
					w.OnKill(s, "tree-rss")
				}
				return "tree-rss"
			}
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(interval):
			ticks++
		}
	}
}

// Spec 是一次有界受管运行的规格。Build 每次重建都重新调用，返回全新 *exec.Cmd；
// 进程组与超时回收由 Run 统一装配（调用方无需也不应自行 Setpgid/Cancel）。
type Spec struct {
	Name            string
	Build           func(attempt int) (*exec.Cmd, error)
	Timeout         time.Duration // 单次尝试的有界超时（默认 30s）
	MaxRestarts     int           // 超时后重建次数上限（默认 1；硬顶 maxSupervisorAttempts）
	Watchdog        *Watchdog     // 可选；非 nil 时其余监控字段忽略
	MinShmBytes     uint64
	MaxTreeRSSBytes uint64
	ShmPath         string
	ProcRoot        string
	Sampler         Sampler
	OnWarn          func(Stats, string)
	OnKill          func(attempt int, pid int, reason string)
	OnAttempt       func(attempt int, pid int)
	Stdout, Stderr  io.Writer
}

// Result 是运行与自愈的观测账本。
type Result struct {
	Attempts  int
	Restarts  int
	Kills     int
	Warnings  int
	LastStats Stats
}

// Run 执行 Spec：每次尝试都在独立进程组中，由 watchdog 监控 /dev/shm 与进程树内存；
// 有界超时强杀整组并重建（最多 MaxRestarts 次），资源超限立即 fail-closed 强杀不重建。
func (s Spec) Run(ctx context.Context) (Result, error) {
	if s.Build == nil {
		return Result{}, errors.New("playwrightguard: Build 不能为空")
	}
	var wd *Watchdog
	if s.Watchdog != nil {
		copied := *s.Watchdog // 不污染调用方共享的 watchdog（并发渲染安全）
		wd = &copied
	} else {
		wd = NewWatchdog()
		if s.MinShmBytes > 0 {
			wd.MinShmBytes = s.MinShmBytes
		}
		if s.MaxTreeRSSBytes > 0 {
			wd.MaxTreeRSSBytes = s.MaxTreeRSSBytes
		}
		if s.ShmPath != "" {
			wd.ShmPath = s.ShmPath
		}
		if s.ProcRoot != "" {
			wd.ProcRoot = s.ProcRoot
		}
		if s.Sampler != nil {
			wd.Sampler = s.Sampler
		}
		if s.OnWarn != nil {
			wd.OnWarn = s.OnWarn
		}
	}
	res := Result{}
	baseWarn := wd.OnWarn
	wd.OnWarn = func(st Stats, reason string) {
		res.Warnings++
		if baseWarn != nil {
			baseWarn(st, reason)
		}
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	maxAttempts := s.MaxRestarts + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxAttempts > maxSupervisorAttempts {
		maxAttempts = maxSupervisorAttempts
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		cmd, err := s.Build(attempt)
		if err != nil {
			return res, fmt.Errorf("playwrightguard: 构建命令失败: %w", err)
		}
		SetProcessGroup(cmd)
		if s.Stdout != nil {
			cmd.Stdout = s.Stdout
		}
		if s.Stderr != nil {
			cmd.Stderr = s.Stderr
		}
		if err := cmd.Start(); err != nil {
			return res, fmt.Errorf("playwrightguard: 启动 %s 失败: %w", s.Name, err)
		}
		res.Attempts = attempt
		pid := cmd.Process.Pid
		if s.OnAttempt != nil {
			s.OnAttempt(attempt, pid)
		}
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		killCh := make(chan string, 1)
		go func() {
			// Watch 仅在真的触发强杀时回传原因；自然退出（""）不发信号，
			// 避免与 waitCh 竞态把正常完成误判成资源超限。
			if reason := wd.Watch(attemptCtx, pid); reason != "" {
				killCh <- reason
			}
		}()
		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()
		timer := time.NewTimer(timeout)
		var runErr error
		select {
		case waitErr := <-waitCh:
			cancelAttempt()
			select {
			case reason := <-killCh:
				if reason == "tree-rss" {
					res.Kills++
					if s.OnKill != nil {
						s.OnKill(attempt, pid, reason)
					}
					runErr = ErrSupervisorResource
				} else {
					runErr = waitErr
				}
			default:
				runErr = waitErr
			}
		case <-timer.C:
			_ = KillProcessGroup(cmd.Process)
			<-waitCh
			cancelAttempt()
			select {
			case <-killCh:
			default:
			}
			res.Kills++
			if s.OnKill != nil {
				s.OnKill(attempt, pid, "timeout")
			}
			if attempt < maxAttempts {
				res.Restarts++
				timer.Stop()
				continue
			}
			runErr = fmt.Errorf("%w（%s，%s，%d 次尝试均已回收）", ErrSupervisorTimeout, s.Name, timeout, attempt)
		case reason := <-killCh:
			_ = KillProcessGroup(cmd.Process)
			<-waitCh
			cancelAttempt()
			timer.Stop()
			res.Kills++
			if s.OnKill != nil {
				s.OnKill(attempt, pid, reason)
			}
			runErr = ErrSupervisorResource
		case <-ctx.Done():
			_ = KillProcessGroup(cmd.Process)
			<-waitCh
			cancelAttempt()
			timer.Stop()
			runErr = ctx.Err()
		}
		timer.Stop()
		return res, runErr
	}
	return res, ErrSupervisorTimeout
}

// SetProcessGroup 将子进程放进独立进程组（Unix Setpgid；反射兼容跨平台 SysProcAttr）。
// 与 renderpipeline 既有原语同源：超时按 -pid 杀整组，避免 chromium 成为孤儿。
func SetProcessGroup(cmd *exec.Cmd) {
	attr := &syscall.SysProcAttr{}
	if f := reflect.ValueOf(attr).Elem().FieldByName("Setpgid"); f.IsValid() && f.Kind() == reflect.Bool {
		f.SetBool(true)
	}
	cmd.SysProcAttr = attr
}

// KillProcessGroup 杀整个进程组；失败退回单进程（Windows 上负 pid 无效）。
func KillProcessGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	if g, err := os.FindProcess(-p.Pid); err == nil && g.Kill() == nil {
		return nil
	}
	return p.Kill()
}

// ConfigureCommand 一次性装配进程组 + exec.CommandContext 取消时杀整组。
// 只对 CommandContext 创建的命令改 Cancel（Go 禁止在普通 exec.Command 上设置 Cancel）。
func ConfigureCommand(cmd *exec.Cmd) {
	SetProcessGroup(cmd)
	if cmd.Cancel != nil {
		cmd.Cancel = func() error { return KillProcessGroup(cmd.Process) }
	}
}
