//go:build !windows

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// W4D-2b：显式哨兵把「身份校验跳过」与「已杀」分开；单进程回退分支包装 perr 而非 err。

// w4dStubKill 临时替换 bgSyscallKill，记录每次目标与信号；测试结束自动还原。
func w4dStubKill(t *testing.T, fn func(target int, sig syscall.Signal) error) *[]int {
	t.Helper()
	old := bgSyscallKill
	var calls []int
	bgSyscallKill = func(target int, sig syscall.Signal) error {
		calls = append(calls, target)
		return fn(target, sig)
	}
	t.Cleanup(func() { bgSyscallKill = old })
	return &calls
}

// TestW4DKillBgProcessIdentityChangeReturnsSentinel 钉住身份变更分支不再 return nil，
// 且不再对可能复用的 PID 发第二次 kill。
func TestW4DKillBgProcessIdentityChangeReturnsSentinel(t *testing.T) {
	pid := os.Getpid()
	ident, ok := bgProcessIdentityOf(pid)
	if !ok {
		t.Fatal("无法读取当前进程 /proc 身份")
	}
	calls := w4dStubKill(t, func(int, syscall.Signal) error {
		return syscall.EPERM // 模拟组杀失败，进入身份二次复核分支
	})
	wrong := ident
	wrong.starttime = "stale-starttime"
	err := killBgProcessGroup(pid, wrong)
	if !errors.Is(err, errBgProcessIdentitySkip) {
		t.Fatalf("身份变更必须返回 errBgProcessIdentitySkip，实际 %v", err)
	}
	if len(*calls) != 1 || (*calls)[0] != -pid {
		t.Fatalf("身份变更后不得再向单进程发信号: calls=%v", *calls)
	}
}

// TestW4DKillBgProcessFallbackWrapsSingleKillError 钉住 :44-45 的错误包装用 perr
// （单进程 kill 的 EPERM），而不是组杀的原始 err（ESRCH）。
func TestW4DKillBgProcessFallbackWrapsSingleKillError(t *testing.T) {
	pid, _ := startW4DBgProcess(t) // 独立进程组组长，满足 -pid 组杀前提；bgSyscallKill 已打桩
	ident, ok := bgProcessIdentityOf(pid)
	if !ok {
		t.Fatal("无法读取后台进程 /proc 身份")
	}
	recordBgProcessIdentity("sess-w4d", "task_w4d", ident)
	t.Cleanup(func() { forgetBgProcessIdentity("sess-w4d", "task_w4d") })

	calls := w4dStubKill(t, func(target int, _ syscall.Signal) error {
		if target < 0 {
			return syscall.EINVAL // 组杀失败（非 ESRCH）⇒ 进入单进程回退复核
		}
		return syscall.EPERM // 单进程 kill 的真实错误
	})
	err := killBgProcess(pid)
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("必须包装 perr(EPERM)，实际 %v", err)
	}
	if !strings.Contains(err.Error(), syscall.EPERM.Error()) || strings.Contains(err.Error(), syscall.EINVAL.Error()) {
		t.Fatalf("错误消息不应回落到组杀的 err(EINVAL): %v", err)
	}
	if len(*calls) != 2 || (*calls)[0] != -pid || (*calls)[1] != pid {
		t.Fatalf("调用序列应为 [-pid, pid]: %v", *calls)
	}
}

// TestW4DReapCountsIdentitySkipSentinel 钉住 Reap 按哨兵类型记 Skipped 而非 Killed++。
func TestW4DReapCountsIdentitySkipSentinel(t *testing.T) {
	store := newFakeBgStore()
	now := time.Now()
	_, _ = store.InsertBgTask(context.Background(), db.BgTask{
		OwnerTaskID: 7, SessionID: "sess-w4d", SdkTaskID: "task_w4d",
		PID: 4242, State: db.BgTaskStateRunning, StartedAt: now.Add(-2 * time.Hour),
	})
	reg := NewBgTaskRegistry(store,
		WithBgTaskClock(func() time.Time { return now }),
		WithBgTaskKiller(func(int) error {
			return fmt.Errorf("后台进程 4242 身份已变/进程已退出: %w", errBgProcessIdentitySkip)
		}),
	)
	res, err := reg.Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Reaped != 1 || res.Killed != 0 || res.Skipped != 1 {
		t.Fatalf("身份跳过应为 Reaped=1 Killed=0 Skipped=1，实际 %+v", res)
	}
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "跳过杀后台进程 4242") {
		t.Fatalf("身份跳过应留告警明细: %v", res.Errors)
	}
}
