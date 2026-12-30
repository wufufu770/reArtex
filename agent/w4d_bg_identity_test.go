//go:build !windows

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// W4D-2a：后台任务身份账不能只活在内存。下面几个用例先钉住「重启后仍能按精确
// 身份复核再 kill，身份不匹配仍 fail-closed」的断言，再落地实现。

// clearW4DBgIdentities 模拟宿主进程重启：内存身份账归零，账本行仍在 DB。
func clearW4DBgIdentities() {
	bgProcIdentityMu.Lock()
	bgProcIdentities = map[string]bgProcIdentity{}
	bgProcIdentityMu.Unlock()
}

// w4dProcStatFields 返回 /proc/<pid>/stat 中 ') ' 之后的字段（fields[0]=state）。
func w4dProcStatFields(t *testing.T, pid int) []string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatalf("读 /proc/%d/stat: %v", pid, err)
	}
	idx := strings.LastIndexByte(string(raw), ')')
	if idx < 0 || idx+2 >= len(raw) {
		t.Fatalf("/proc/%d/stat 格式异常", pid)
	}
	return strings.Fields(string(raw[idx+2:]))
}

// startW4DBgProcess 起一个独立进程组的真实子进程，用来验证 /proc 身份与 kill 行为。
// 返回的 wait 是幂等的 Wait 封装（避免断言与 cleanup 重复 Wait 竞争）。
func startW4DBgProcess(t *testing.T) (int, func() error) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 sleep 子进程: %v", err)
	}
	pid := cmd.Process.Pid
	var once sync.Once
	var waitErr error
	wait := func() error {
		once.Do(func() { waitErr = cmd.Wait() })
		return waitErr
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = wait()
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fields := w4dProcStatFields(t, pid)
		if len(fields) > 19 && fields[2] == strconv.Itoa(pid) {
			return pid, wait
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("后台进程 %d 未进入独立进程组", pid)
	return 0, wait
}

func w4dBgRow(store *fakeBgStore, sessionID, sdkTaskID string) *db.BgTask {
	for _, row := range store.rows {
		if row.SessionID == sessionID && row.SdkTaskID == sdkTaskID {
			return row
		}
	}
	return nil
}

func w4dExpireRow(store *fakeBgStore, row *db.BgTask) {
	row.StartedAt = time.Now().Add(-2 * time.Hour)
	row.DeadlineUnix = time.Now().Add(-time.Hour).Unix()
}

// TestW4DBgIdentityPersistedInLedgerAndSurvivesRestart 钉住 2a：
// (boot_id, starttime, pgid) 必须随 running 行落账本；重启（内存账归零）后
// Reap 仍能按精确身份复核并真正杀掉孤儿进程组。
func TestW4DBgIdentityPersistedInLedgerAndSurvivesRestart(t *testing.T) {
	pid, wait := startW4DBgProcess(t)
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatalf("读 boot_id: %v", err)
	}
	bootID := strings.TrimSpace(string(boot))
	starttime := w4dProcStatFields(t, pid)[19]

	store := newFakeBgStore()
	reg := NewBgTaskRegistry(store)
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: 7})
	if owner := reg.OnBackgrounded(ctx, actool.TaskInfo{
		ID: "task_w4d", SessionID: "sess-w4d", Command: "sleep 60", PID: pid,
	}); owner != "task:7" {
		t.Fatalf("owner = %q, want task:7", owner)
	}
	row := w4dBgRow(store, "sess-w4d", "task_w4d")
	if row == nil {
		t.Fatal("账本里没有该后台命令")
	}
	for _, want := range []string{bootID, starttime, `"pgid":` + strconv.Itoa(pid)} {
		if !strings.Contains(row.Notice, want) {
			t.Fatalf("running 行必须持久化身份字段 %q，实际 Notice=%q", want, row.Notice)
		}
	}

	// 模拟宿主重启：内存身份账丢失，只剩 DB 里的 running 行。
	clearW4DBgIdentities()
	if !bgProcessIdentityMatches(*row) {
		t.Fatal("重启后应凭持久化身份复核通过")
	}

	w4dExpireRow(store, row)
	res, err := NewBgTaskRegistry(store, WithBgTaskClock(time.Now)).Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Reaped != 1 || res.Killed != 1 {
		t.Fatalf("重启后应复核并杀掉孤儿进程: res=%+v", res)
	}
	// SIGKILL 异步生效，Wait 回收僵尸后确认 PID 已消失（上限 2s）。
	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("孤儿进程 %d 仍存活（kill 未真正发出）", pid)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("孤儿进程 %d 已回收后仍可寻址: %v", pid, err)
	}
}

// TestW4DBgIdentityMismatchFailClosedAfterRestart 钉住 2a 的 fail-closed 红线：
// 持久化身份与当前 /proc 不匹配时，重启后 Reap 绝不盲杀复用 PID 的进程。
func TestW4DBgIdentityMismatchFailClosedAfterRestart(t *testing.T) {
	pid, _ := startW4DBgProcess(t)
	store := newFakeBgStore()
	reg := NewBgTaskRegistry(store)
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: 7})
	reg.OnBackgrounded(ctx, actool.TaskInfo{
		ID: "task_w4d", SessionID: "sess-w4d", Command: "sleep 60", PID: pid,
	})
	row := w4dBgRow(store, "sess-w4d", "task_w4d")
	if row == nil || row.Notice == "" {
		t.Fatalf("running 行必须已持久化身份: %+v", row)
	}
	// 篡改持久化身份（模拟 boot_id 变化 / starttime 错位）。
	row.Notice = strings.ReplaceAll(row.Notice, `"boot_id":"`, `"boot_id":"stale-`)
	clearW4DBgIdentities()
	if bgProcessIdentityMatches(*row) {
		t.Fatal("身份不匹配时必须 fail-closed")
	}
	w4dExpireRow(store, row)
	res, err := NewBgTaskRegistry(store, WithBgTaskClock(time.Now)).Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Reaped != 1 || res.Killed != 0 {
		t.Fatalf("身份不匹配不得计为已杀: res=%+v", res)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("身份不匹配却杀掉了进程 %d: %v", pid, err)
	}
}

// TestW4DBgIdentityPGIDMismatchFailClosed 钉住：pgid != pid 时不得向 -pid 发信号。
func TestW4DBgIdentityPGIDMismatchFailClosed(t *testing.T) {
	pid, _ := startW4DBgProcess(t)
	store := newFakeBgStore()
	reg := NewBgTaskRegistry(store)
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: 7})
	reg.OnBackgrounded(ctx, actool.TaskInfo{
		ID: "task_w4d", SessionID: "sess-w4d", Command: "sleep 60", PID: pid,
	})
	row := w4dBgRow(store, "sess-w4d", "task_w4d")
	if row == nil || row.Notice == "" {
		t.Fatalf("running 行必须已持久化身份: %+v", row)
	}
	row.Notice = strings.ReplaceAll(row.Notice, `"pgid":`+strconv.Itoa(pid), `"pgid":1`)
	clearW4DBgIdentities()
	w4dExpireRow(store, row)
	res, err := NewBgTaskRegistry(store, WithBgTaskClock(time.Now)).Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Killed != 0 {
		t.Fatalf("pgid 不匹配不得计为已杀: res=%+v", res)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("pgid 不匹配却杀掉了进程 %d: %v", pid, err)
	}
}

// TestW4DReapDoesNotCountIdentitySkipAsKilled 钉住 2b：身份跳过不能算 Killed++。
func TestW4DReapDoesNotCountIdentitySkipAsKilled(t *testing.T) {
	store := newFakeBgStore()
	now := time.Now()
	_, _ = store.InsertBgTask(context.Background(), db.BgTask{
		OwnerTaskID: 7, SessionID: "sess-w4d", SdkTaskID: "task_w4d",
		PID: 4242, State: db.BgTaskStateRunning, StartedAt: now.Add(-2 * time.Hour),
	})
	reg := NewBgTaskRegistry(store,
		WithBgTaskClock(func() time.Time { return now }),
		WithBgTaskKiller(func(int) error {
			return errors.New("后台进程 4242 身份复核失败，跳过杀进程")
		}),
	)
	res, err := reg.Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Reaped != 1 || res.Killed != 0 {
		t.Fatalf("身份跳过不得计入 Killed: res=%+v", res)
	}
}
