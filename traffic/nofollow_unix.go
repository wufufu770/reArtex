//go:build !windows

package traffic

import "syscall"

// openNoFollow 使 O_NOFOLLOW 可用：os 包未导出该标志，Go 标准做法是取
// syscall 的值。不带此标志时 os.OpenFile 会跟随符号链接，可把 blob 写入或
// 读取导向 <root>/_blobs 之外的文件。
const openNoFollow = syscall.O_NOFOLLOW
