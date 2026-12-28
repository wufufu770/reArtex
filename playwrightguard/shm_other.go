//go:build !linux && !darwin

package playwrightguard

import (
	"errors"
	"fmt"
)

// ErrUnsupported marks platforms without /proc or /dev/shm statfs.
var ErrUnsupported = errors.New("playwrightguard: 平台不支持 /proc 或 /dev/shm 统计")

// CheckShm 在非 Linux/Darwin 平台不做静默降级：明确报错并由 Watchdog 告警
// （不误杀进程，但也不伪装成已监控）。
func CheckShm(string) (ShmInfo, error) {
	return ShmInfo{}, fmt.Errorf("/dev/shm statfs 在该平台不可用")
}

// ProcTreeRSS 在非 Linux/Darwin 平台无法读取 /proc，返回 0 与明确错误。
func ProcTreeRSS(string, int) (uint64, error) {
	return 0, fmt.Errorf("%w: /proc 进程树 RSS 不可用", ErrUnsupported)
}
