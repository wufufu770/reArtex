//go:build windows

package traffic

// Windows 无 O_NOFOLLOW。此处的标志为 0；逐段 Lstat 排除软链、O_EXCL
// 以及 fd 级常规文件校验仍然生效。
const openNoFollow = 0
