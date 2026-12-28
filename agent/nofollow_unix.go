//go:build !windows

package agent

import (
	"os"
	"syscall"
)

// openNoFollow 使 O_NOFOLLOW 可用：os 包未导出该标志，Go 标准做法是取
// syscall 的值。不带此标志时 os.OpenFile 会跟随符号链接，agent 可写目录
// 内的软链可把写操作导向其它 root 可写文件。
const openNoFollow = syscall.O_NOFOLLOW

// contextScratchpadOwnerIsRoot 在 Unix 上取 fd/Lstat 的 POSIX 属主 UID 判定。
func contextScratchpadOwnerIsRoot(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}
