//go:build windows

package agent

import "os"

// Windows 无 O_NOFOLLOW / syscall.Stat_t。此处的标志为 0；
// scratchpad 仍由 O_CREATE|O_EXCL 与 fd/Lstat 的常规文件校验保护。
const openNoFollow = 0

// contextScratchpadOwnerIsRoot 在 Windows 无 POSIX UID 语义，fail-closed 返回 false。
// 调用方仅在 os.Geteuid() == 0 时才进入此处（Windows 恒为 -1）。
func contextScratchpadOwnerIsRoot(fi os.FileInfo) bool {
	return false
}
