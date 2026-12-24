package main

// ARCH-SHUTDOWN-ORDER-1：ctx 取消必须早于 mgr.Close（否则后台循环写已关闭的 PG 池）。

import (
	"os"
	"strings"
	"testing"
)

func TestShutdownCancelsContextBeforeClosingDB(t *testing.T) {
	b, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	closeIdx := strings.Index(src, "_ = httpSrv.Shutdown(shutdownCtx)")
	cancelIdx := strings.Index(src[closeIdx:], "shutdown(agent.AbortShutdown)")
	if closeIdx < 0 || cancelIdx < 0 {
		t.Fatal("httpSrv.Shutdown 之后须显式 shutdown(ctx)")
	}
	// defer 在函数返回后按 LIFO 执行 ⇒ 函数体内的 shutdown 早于 defer mgr.Close。
	if !strings.Contains(src, "defer mgr.Close()") {
		t.Fatal("mgr.Close 应以 defer 注册，保证最后关闭")
	}
}
