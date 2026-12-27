package server

import (
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

// S3-22A / §3.4 P2-3：验证队列 worker 常驻 goroutine 必须有 recover，
// 单轮 panic 被吞且循环/进程不崩。

type w3aLogCapture struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (c *w3aLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *w3aLogCapture) count(sub string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Count(c.buf.String(), sub)
}

func (c *w3aLogCapture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func TestW3AValidationWorkerPanicRecoveredAndLoopContinues(t *testing.T) {
	oldInterval := validationPollInterval
	validationPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { validationPollInterval = oldInterval })

	cap := &w3aLogCapture{}
	origOut := log.Writer()
	log.SetOutput(cap)
	t.Cleanup(func() { log.SetOutput(origOut) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// m=nil ⇒ 每轮 tick 的 pg := s.m.pg 必然 nil deref panic。
	s := &Server{ctx: ctx}

	started := make(chan struct{})
	go func() {
		s.runValidationWorker()
		close(started)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("runValidationWorker 启动应由 runGuardedGoroutine 托管并立即返回")
	}

	const guardMarker = "[validation-queue] 后台 goroutine panic（已恢复，不崩进程）"
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		// 至少两轮 panic 被吞：证明 panic 后循环仍在继续，进程未崩。
		if cap.count(guardMarker) >= 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("panic 未被吞或循环已中止（进程/循环崩溃），日志=%q", cap.text())
}
