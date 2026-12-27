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
	"context"
	"fmt"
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

// F2A-9：历史恢复不得重编号/低号覆盖既有启动期实时行。
// 历史占 s.seq+1..s.seq+M，旧 live 行按原序延续其后；全量严格单调递增，
// s.seq 只增不减，recent().cursor 保持"返回最新 seq"语义。
func TestLogSinkRestoreSeqMonotonicNoRegression(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	pg := m.pg

	sink := newTestLogSink()
	const liveBefore = 3
	for i := 0; i < liveBefore; i++ {
		sink.add(LogLine{Level: "info", Tag: "boot", Text: fmt.Sprintf("live-%d", i)})
	}
	base := sink.seq
	if base != liveBefore {
		t.Fatalf("启动期序号不符: base=%d", base)
	}

	for i := 0; i < 4; i++ {
		if _, err := pg.InsertLog("info", "hist", fmt.Sprintf("history-%d", i)); err != nil {
			t.Fatalf("写历史日志: %v", err)
		}
	}
	hist, err := pg.RecentLogs(100)
	if err != nil || len(hist) < 4 {
		t.Fatalf("查历史日志: %v n=%d", err, len(hist))
	}
	histCount := len(hist)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink.SetDB(ctx, pg)

	if len(sink.ring) != histCount+liveBefore {
		t.Fatalf("恢复后 ring 行数 = %d, want %d", len(sink.ring), histCount+liveBefore)
	}
	for i, h := range hist {
		got := sink.ring[i]
		if got.Seq != base+int64(i)+1 || got.DBID != h.ID || got.Text != h.Text {
			t.Fatalf("历史行 %d 序号/内容不符: %+v (want seq=%d dbid=%d text=%q)",
				i, got, base+int64(i)+1, h.ID, h.Text)
		}
	}
	for i := 0; i < liveBefore; i++ {
		got := sink.ring[histCount+i]
		if got.Seq != base+int64(histCount)+int64(i)+1 || got.Text != fmt.Sprintf("live-%d", i) {
			t.Fatalf("启动期实时行 %d 序号/内容不符: %+v", i, got)
		}
	}
	wantSeq := base + int64(histCount+liveBefore)
	if sink.seq != wantSeq {
		t.Fatalf("恢复后 s.seq = %d, want %d（不得回退/跳号）", sink.seq, wantSeq)
	}
	// 全量严格单调递增。
	for i := 1; i < len(sink.ring); i++ {
		if sink.ring[i].Seq <= sink.ring[i-1].Seq {
			t.Fatalf("ring 序号非严格递增: [%d]=%d [%d]=%d",
				i-1, sink.ring[i-1].Seq, i, sink.ring[i].Seq)
		}
	}
	// 后续实时行延续其后。
	sink.add(LogLine{Level: "info", Tag: "after", Text: "after-restore"})
	lines, cursor := sink.recent(wantSeq, 100)
	if cursor != wantSeq+1 || len(lines) != 1 || lines[0].Seq != wantSeq+1 || lines[0].Text != "after-restore" {
		t.Fatalf("恢复后新行未延续序号: lines=%+v cursor=%d", lines, cursor)
	}
	// cursor 语义：取最新 cursor 不再重放历史/旧实时行。
	if lines, cur := sink.recent(cursor, 100); len(lines) != 0 || cur != cursor {
		t.Fatalf("以最新 cursor 拉取不应重放: lines=%+v cur=%d", lines, cur)
	}
	// 以历史末号为 cursor 只应收到旧实时行与更新行，不再收到历史。
	lines, _ = sink.recent(base+int64(histCount), 100)
	for _, l := range lines {
		if l.DBID != 0 || l.Tag == "hist" {
			t.Fatalf("历史行被重放: %+v", l)
		}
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
