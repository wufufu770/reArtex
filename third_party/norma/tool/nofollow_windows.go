//go:build windows

package tool

import (
	"fmt"
	"os"
)

// Windows 无 O_NOFOLLOW；crypto/rand 不可预测文件名 + O_EXCL 防覆盖。
const openNoFollow = 0

const spillDirPerm = 0o700

func checkSpillDir(fi os.FileInfo) error {
	if fi == nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("spill 目录不是普通目录")
	}
	return nil
}

func spillDirPermOK(fi os.FileInfo) bool {
	// Windows 的 os.Chmod 只映射只读位，目录 Mode().Perm() 不反映 ACL。
	return fi != nil
}

func checkSpillFile(fi os.FileInfo) error {
	if fi == nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("spill 文件不是常规文件")
	}
	return nil
}
