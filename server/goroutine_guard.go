package server

import (
	"log"
	"runtime/debug"
)

// serverRecover 是所有 detached goroutine 的就地 panic 隔离器（P2-21）：
// Go 的未捕获 goroutine panic 不跨 goroutine 传播到外层 recover，会直接杀掉
// 整个服务进程；入口统一 defer 后记录堆栈并让该 goroutine 安全退出。
func serverRecover(label string) func() {
	return func() {
		if r := recover(); r != nil {
			log.Printf("[panic-guard] detached goroutine %s panic（已隔离）: %v\n%s", label, r, debug.Stack())
		}
	}
}
