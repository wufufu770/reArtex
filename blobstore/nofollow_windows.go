//go:build windows

package blobstore

// Windows 无 O_NOFOLLOW。此处的标志为 0；物理 blob 的逐段 Lstat 排除软链
// 与 fd 级常规文件校验仍然生效。
const openNoFollow = 0
