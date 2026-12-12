package server

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// B1（0.18.8）：租约心跳只对「租约不在手上」停手。
//
// 这三条用例直接驱动 leaseHeartbeat——心跳的判定咽喉点。renew 用假函数注入，
// 不需要库：契约是 db/intent_lease.go 的那句「一次续租失败不影响运行，TTL 内
// 无心跳才过期」。

// waitAtLeast 等一个原子计数涨到 n（带上限，防止测试挂死）。
func waitAtLeast(t *testing.T, counter *int32, n int32, what string) int32 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := atomic.LoadInt32(counter); got >= n {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	return atomic.LoadInt32(counter)
}

// TestLeaseHeartbeatTransientErrorKeepsRunning：瞬时 DB 错误不得停手——
// 心跳必须继续（逐次记账），并且绝不触发 onLost。
func TestLeaseHeartbeatTransientErrorKeepsRunning(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan struct{})
	var lost, transient int32
	go func() {
		defer close(done)
		leaseHeartbeat(context.Background(), stop, 2*time.Millisecond,
			func() error { return errors.New("dial tcp 172.20.0.2:5432: connect: connection refused") },
			func(error) { atomic.AddInt32(&lost, 1) },
			func(error) { atomic.AddInt32(&transient, 1) })
	}()

	if got := waitAtLeast(t, &transient, 2, "瞬时错误记账"); got < 2 {
		close(stop)
		<-done
		t.Fatalf("瞬时错误应逐次记账并继续重试，实际只记 %d 次（心跳可能已退出）", got)
	}
	if got := atomic.LoadInt32(&lost); got != 0 {
		close(stop)
		<-done
		t.Fatalf("瞬时 DB 错误不得当成失去租约：onLost 被调 %d 次", got)
	}
	// 心跳仍在跑：只有 stop 才让它退出。
	select {
	case <-done:
		close(stop)
		t.Fatal("瞬时错误后心跳不得自行退出")
	default:
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stop 后心跳应退出")
	}
}

// TestLeaseHeartbeatStopsOnLeaseNotHeld：ErrLeaseNotHeld（含被包装的形态）必须
// 立即停手，且只走 onLost、不走 onTransient。
func TestLeaseHeartbeatStopsOnLeaseNotHeld(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	done := make(chan struct{})
	lostErr := make(chan error, 1)
	var lost, transient int32
	go func() {
		defer close(done)
		leaseHeartbeat(context.Background(), stop, 2*time.Millisecond,
			func() error { return fmt.Errorf("续租意图 #7: %w", db.ErrLeaseNotHeld) },
			func(err error) { atomic.AddInt32(&lost, 1); lostErr <- err },
			func(error) { atomic.AddInt32(&transient, 1) })
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ErrLeaseNotHeld 必须让心跳立即退出")
	}
	if got := atomic.LoadInt32(&lost); got != 1 {
		t.Fatalf("onLost 应恰被调 1 次，实际 %d", got)
	}
	if got := atomic.LoadInt32(&transient); got != 0 {
		t.Fatalf("失去租约不得走瞬时分支：onTransient 被调 %d 次", got)
	}
	select {
	case err := <-lostErr:
		if !errors.Is(err, db.ErrLeaseNotHeld) {
			t.Fatalf("onLost 收到的错误应保留 ErrLeaseNotHeld 语义: %v", err)
		}
	default:
		t.Fatal("onLost 未收到错误")
	}
}

// TestLeaseHeartbeatHealthyRunsUntilContextDone：续租成功时零回调，ctx 取消即退出。
func TestLeaseHeartbeatHealthyRunsUntilContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stop := make(chan struct{})
	defer close(stop)
	done := make(chan struct{})
	var renews, lost, transient int32
	go func() {
		defer close(done)
		leaseHeartbeat(ctx, stop, 2*time.Millisecond,
			func() error { atomic.AddInt32(&renews, 1); return nil },
			func(error) { atomic.AddInt32(&lost, 1) },
			func(error) { atomic.AddInt32(&transient, 1) })
	}()

	if got := waitAtLeast(t, &renews, 2, "续租"); got < 2 {
		cancel()
		<-done
		t.Fatalf("健康心跳应持续续租，实际只续 %d 次", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后心跳应退出")
	}
	if atomic.LoadInt32(&lost) != 0 || atomic.LoadInt32(&transient) != 0 {
		t.Fatalf("续租成功不得触发任何回调: lost=%d transient=%d",
			atomic.LoadInt32(&lost), atomic.LoadInt32(&transient))
	}
}
