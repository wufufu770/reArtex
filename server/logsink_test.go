package server

// 日志订阅（logSinkT）并发回归：投递与关闭必须互斥。
//
// 缺陷：add() 原先在锁内快照 subs、锁外向每个订阅 channel 发送，而退订在锁内
// delete、锁外 close。快照后若退订完成 delete+close，随后的 sub <- l 会
// panic: send on closed channel。add() 由任意后台 goroutine（engine/scheduler/LLM）
// 触发，panic 不在 http handler 内，net/http 的 per-conn recover 接不住，
// 整个 artex 进程退出、在跑任务全丢。
//
// logSink 是纯内存组件（不接数据库），本文件的用例不依赖 DB。

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestLogSink 返回一个独立的内存日志 sink：不接 DB，stderr 直写丢弃。
func newTestLogSink() *logSinkT {
	return &logSinkT{cap: 3000, subs: map[chan LogLine]struct{}{}, out: io.Discard}
}

// TestLogSinkUnsubscribeThenWrite：订阅 → 退订 → 再写日志，不得 panic。
func TestLogSinkUnsubscribeThenWrite(t *testing.T) {
	s := newTestLogSink()
	ch, unsub := s.subscribe()
	unsub()

	// 退订后再写日志：修复前这条路径可能与并发 close 交错触发
	// "send on closed channel"；此处必须静默通过。
	s.add(LogLine{Level: "info", Tag: "test", Text: "after unsubscribe"})
	// 真实写入口（log.SetOutput 的 io.Writer 路径）同样覆盖一次。
	if _, err := s.Write([]byte("[test] after unsubscribe via Write\n")); err != nil {
		t.Fatalf("Write 返回错误: %v", err)
	}

	// 退订后订阅 channel 已关闭：读取立刻返回 ok=false。
	if _, ok := <-ch; ok {
		t.Fatal("退订后订阅 channel 应已关闭")
	}
	// 重复退订必须幂等（sync.Once），不得二次 close。
	unsub()

	// 退订不影响日志入环：语义不变。
	lines, cursor := s.recent(0, 100)
	if cursor != 2 || len(lines) != 2 {
		t.Fatalf("退订后写日志仍应进 ring: cursor=%d lines=%d", cursor, len(lines))
	}
}

// TestLogSinkConcurrentSubscribeUnsubscribe：多个 goroutine 反复订阅/退订，
// 同时多个 goroutine 持续写日志，固定时长内不得 panic。
func TestLogSinkConcurrentSubscribeUnsubscribe(t *testing.T) {
	s := newTestLogSink()
	deadline := time.Now().Add(300 * time.Millisecond)

	var wg sync.WaitGroup
	var panics atomic.Int64

	guard := func(what string) {
		if r := recover(); r != nil {
			panics.Add(1)
			t.Errorf("%s 并发 panic: %v", what, r)
		}
	}

	// 订阅/退订线程：制造 delete+close 与 add() 投递的交错。
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer guard("订阅/退订")
			for time.Now().Before(deadline) {
				ch, unsub := s.subscribe()
				// 偶尔读一条，模拟 SSE 消费方；其余情况不读，覆盖"缓冲满即丢弃"路径。
				select {
				case <-ch:
				default:
				}
				unsub()
			}
		}()
	}

	// 写日志线程：对应 engine/scheduler/LLM 等后台 goroutine 触发的 add()。
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer guard("写日志")
			for time.Now().Before(deadline) {
				s.add(LogLine{Level: "info", Tag: "test", Text: "stress"})
			}
		}()
	}
	wg.Wait()

	if n := panics.Load(); n != 0 {
		t.Fatalf("并发订阅/退订/写日志触发 %d 次 panic", n)
	}
}

// TestLogSinkSlowSubscriberDoesNotBlockAdd：订阅方不读日志时，写日志不得被卡住。
// 修复把投递移进锁内，若投递是阻塞式，慢订阅方会把持锁者拖死；这里锁住这条
// 不变量（投递保持非阻塞 select）。
func TestLogSinkSlowSubscriberDoesNotBlockAdd(t *testing.T) {
	s := newTestLogSink()
	_, unsub := s.subscribe() // 订阅后从不读取，缓冲最终填满
	defer unsub()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ { // 远超 256 的缓冲容量
			s.add(LogLine{Level: "info", Text: "flood"})
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("慢订阅方不应阻塞写日志（投递必须非阻塞）")
	}
}
