//go:build !windows

package agent

import (
	"fmt"
	"syscall"
)

// bgSyscallKill 是底层 kill 的注入点，便于单测覆盖身份变更与单进程回退分支。
var bgSyscallKill = syscall.Kill

// killBgProcess 按**进程组**杀一个后台进程。
//
// 为什么杀进程组而不是单个进程：SDK 起的后台命令是 `bash -c "..."`，真正在干的活
// （编译、扫描、爬虫）在它的子进程里。只杀 bash 会把孙子进程留在原地继续跑 —— 那
// 正是「进程泄漏」的形态。SDK 自己也是按组杀的（tool/task_unix.go 的 treeKill：
// 子进程用 Setpgid 单独成组）。
//
// ESRCH（进程已经没了）不算失败：回收一个已经结束的进程是成功，不是错误。
//
// PID 复用防护：真正发信号前调用 bgPIDHasVerifiedIdentity 复核 /proc/<pid>/stat
// 的 (boot_id, starttime, pgid) 与登记时一致（重启后由账本持久化身份回灌内存账）；
// 读不到或任一字段已变 ⇒ 返回 errBgProcessIdentitySkip（fail-closed），账本行由
// Reap 标成 lost，绝不误杀复用该 PID 的无关进程组。
func killBgProcess(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("pid 不合法: %d", pid)
	}
	ident, ok := bgProcessIdentityOf(pid)
	if !ok || !bgPIDHasVerifiedIdentity(pid) {
		return fmt.Errorf("后台进程 %d 身份校验不通过（PID 可能复用或系统已重启），跳过杀进程: %w", pid, errBgProcessIdentitySkip)
	}
	return killBgProcessGroup(pid, ident)
}

// killBgProcessGroup 在已通过身份校验的前提下先杀进程组；组不存在时二次复核
// 完整身份再退回杀单个进程。
func killBgProcessGroup(pid int, ident bgProcIdentity) error {
	err := bgSyscallKill(-pid, syscall.SIGKILL)
	if err == nil || err == syscall.ESRCH {
		return nil
	}
	// 进程组不存在（进程不是组长，或组已经散了）⇒ 复核身份后退回杀单个进程。
	// 身份已变/进程已退出时绝不能向可能复用的 PID 发信号，且必须返回显式哨兵
	// 让 Reap 记 skip 而不是 Killed++。
	if now, ok := bgProcessIdentityOf(pid); !ok || now != ident || !bgPIDHasVerifiedIdentity(pid) {
		return fmt.Errorf("后台进程 %d 身份已变/进程已退出，跳过杀进程: %w", pid, errBgProcessIdentitySkip)
	}
	if perr := bgSyscallKill(pid, syscall.SIGKILL); perr != nil && perr != syscall.ESRCH {
		return fmt.Errorf("杀后台进程 %d 失败: %w", pid, perr)
	}
	return nil
}
