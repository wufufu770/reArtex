package server

// SCHED-CTX-1：Scheduler 在途扫描使用 Run(ctx) 注入的生命周期 ctx，关闭可取消。

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestSchedulerLifecycleContextPropagation(t *testing.T) {
	sc := &Scheduler{}
	if sc.ctxOrBackground() == nil {
		t.Fatal("默认 ctx 不得为 nil")
	}
	ctx, cancel := context.WithCancel(context.Background())
	sc.lifecycle = ctx
	if sc.ctxOrBackground() != ctx {
		t.Fatal("应返回 Run 注入的 ctx")
	}
	cancel()
	if sc.ctxOrBackground().Err() != context.Canceled {
		t.Fatal("取消后应由在途扫描感知")
	}
	b, err := os.ReadFile("scheduler.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "SweepTimeouts(context.Background())") ||
		strings.Contains(string(b), "RunCVEMatchBatch(context.Background()") {
		t.Fatal("两处在途扫描不得再写死 context.Background()")
	}
}
