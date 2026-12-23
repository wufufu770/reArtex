package intercept

// INTERCEPT-EPOCH-1 纯单测：规则版本轮询闸。
//
// 这里不碰数据库：read 与 now 都是注入的假实现，节流窗口用假时钟推进，
// 不需要真的 sleep 1 秒。

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// epochFakeClock 是可推进的假时钟（并发安全，供探测 goroutine 与主测试共用）。
type epochFakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newEpochFakeClock() *epochFakeClock {
	return &epochFakeClock{t: time.Unix(1_700_000_000, 0)}
}

func (c *epochFakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *epochFakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// 节流：同一秒内只探测一次；推进 1 秒后才允许下一次。
func TestRuleEpochThrottlesToOnePerSecond(t *testing.T) {
	clk := newEpochFakeClock()
	var reads atomic.Int64
	g := newRuleEpochGate(func(context.Context) (int64, error) {
		reads.Add(1)
		return 1, nil
	})
	g.now = clk.now

	if !g.refresh() {
		t.Fatal("首次成功读应保守失效一次")
	}
	if g.refresh() {
		t.Fatal("1 秒内第二次不应探测，更不应失效")
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("1 秒内应只读一次库，实际 %d 次", got)
	}

	clk.advance(time.Second)
	_ = g.refresh() // 版本没变：探测了但不失效
	if got := reads.Load(); got != 2 {
		t.Fatalf("推进 1 秒后应再读一次库，实际 %d 次", got)
	}
}

// 版本变化才失效：首次成功读保守失效一次；同版本不再失效；变版本再失效。
func TestRuleEpochInvalidatesOnlyOnVersionChange(t *testing.T) {
	clk := newEpochFakeClock()
	v := int64(1)
	g := newRuleEpochGate(func(context.Context) (int64, error) { return v, nil })
	g.now = clk.now

	if !g.refresh() {
		t.Fatal("首次成功读应保守失效一次")
	}
	clk.advance(time.Second)
	if g.refresh() {
		t.Fatal("版本未变不应失效")
	}
	v = 2
	clk.advance(time.Second)
	if !g.refresh() {
		t.Fatal("版本变化应失效")
	}
	clk.advance(time.Second)
	if g.refresh() {
		t.Fatal("失效后同版本不应重复失效")
	}
}

// 读失败保留缓存：不失效，也不得把已知版本清掉（之后同版本成功读仍不失效）。
func TestRuleEpochReadFailureKeepsCache(t *testing.T) {
	clk := newEpochFakeClock()
	var fail atomic.Bool
	g := newRuleEpochGate(func(context.Context) (int64, error) {
		if fail.Load() {
			return 0, errors.New("boom")
		}
		return 7, nil
	})
	g.now = clk.now

	if !g.refresh() {
		t.Fatal("首次成功读应保守失效一次")
	}
	clk.advance(time.Second)
	fail.Store(true)
	if g.refresh() {
		t.Fatal("读失败不得失效缓存")
	}
	clk.advance(time.Second)
	fail.Store(false)
	if g.refresh() {
		t.Fatal("失败后同版本成功读仍不得失效（失败不能清掉已知版本）")
	}
}

// 单飞：已有探测在跑时，其它调用直接跳过（不排队、不重复读库）。
func TestRuleEpochSkipsWhileProbeInFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var reads atomic.Int64
	g := newRuleEpochGate(func(context.Context) (int64, error) {
		if reads.Add(1) == 1 {
			close(started)
		}
		<-release
		return 1, nil
	})

	done := make(chan bool, 1)
	go func() { done <- g.refresh() }()
	<-started

	if g.refresh() {
		t.Fatal("已有探测在跑时本次应跳过")
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("探测在跑时不应重复读库，实际 %d 次", got)
	}
	close(release)
	<-done
}

// 探测带 2 秒读超时：库抖时不拖住工具调用主链。
func TestRuleEpochReadHasTimeout(t *testing.T) {
	g := newRuleEpochGate(func(ctx context.Context) (int64, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("读 epoch 的 context 应带超时")
			return 0, nil
		}
		if d := time.Until(deadline); d > ruleEpochReadTimeout || d <= 0 {
			t.Errorf("超时应为 %s，实际剩余 %s", ruleEpochReadTimeout, d)
		}
		return 0, nil
	})
	g.refresh()
}

// 入口钩子接线：版本变化时清空 Interceptor 的规则缓存与工具名单缓存。
func TestRefreshRuleEpochInvalidatesInterceptorCache(t *testing.T) {
	clk := newEpochFakeClock()
	v := int64(5)
	ic := &Interceptor{pending: newPendingManager()}
	ic.epoch = newRuleEpochGate(func(context.Context) (int64, error) { return v, nil })
	ic.epoch.now = clk.now

	ic.cached = []compiledRule{{}}
	ic.enabledTools = map[string]bool{"Bash": true}
	ic.refreshRuleEpoch() // 首次成功读：保守失效
	if ic.cached != nil || ic.enabledTools != nil {
		t.Fatal("首次成功读应保守失效一次")
	}

	ic.cached = []compiledRule{{}}
	ic.enabledTools = map[string]bool{"Bash": true}
	clk.advance(time.Second)
	ic.refreshRuleEpoch()
	if ic.cached == nil || ic.enabledTools == nil {
		t.Fatal("同版本不应失效")
	}

	v = 6
	clk.advance(time.Second)
	ic.refreshRuleEpoch()
	if ic.cached != nil || ic.enabledTools != nil {
		t.Fatal("版本变化应失效")
	}
}

// 未装配 gate（无数据源/纯单测）时钩子是空操作，不 panic。
func TestRefreshRuleEpochNilGate(t *testing.T) {
	ic := &Interceptor{pending: newPendingManager()}
	ic.refreshRuleEpoch()
	if ic.cached != nil || ic.enabledTools != nil {
		t.Fatal("nil gate 不应改动缓存")
	}
}
