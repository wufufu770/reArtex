//go:build !windows

package tool

import (
	"fmt"
	"os"
	"syscall"

	"github.com/Autumn-27/norma/tool/privdrop"
)

// openNoFollow 让 os.OpenFile 拒绝打开符号链接（os 包未导出 O_NOFOLLOW）。
const openNoFollow = syscall.O_NOFOLLOW

const spillDirPerm = 0o700

// checkSpillDir 校验已存在的溢出目录：必须是真实目录（非软链），且属主
// 只能是本进程 UID 或平台专有 agent UID（cmd-output 由 ChownToAgent 归
// 65534，root 运行时的溢出写仍需可用；拒绝任意第三方属主）。
func checkSpillDir(fi os.FileInfo) error {
	if fi == nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("spill 目录不是普通目录")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("spill 目录属主不可判定")
	}
	euid := uint32(os.Geteuid())
	if st.Uid == euid || (euid == 0 && st.Uid == uint32(privdrop.AgentUID)) {
		return nil
	}
	return fmt.Errorf("spill 目录属主 uid=%d 不被允许", st.Uid)
}

func spillDirPermOK(fi os.FileInfo) bool {
	return fi != nil && fi.Mode().Perm() == spillDirPerm
}

// checkSpillFile 校验新创建 fd 的常规文件类型、0600 权限与属主。
func checkSpillFile(fi os.FileInfo) error {
	if fi == nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		return fmt.Errorf("spill 文件不是 0600 常规文件")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("spill 文件属主校验失败")
	}
	return nil
}
