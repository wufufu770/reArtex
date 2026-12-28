//go:build !windows

package blobstore

import "syscall"

// openNoFollow 使 O_NOFOLLOW 可用：os 包未导出该标志，Go 标准做法是取
// syscall 的值。不带此标志时 os.OpenFile 会跟随符号链接，逐段 Lstat 与
// Open 之间的叶软链替换窗口将无法兜住。
const openNoFollow = syscall.O_NOFOLLOW
