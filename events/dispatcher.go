package events

// dispatcher.go —— §0.6 事件派发控制面（0.15.64 批次 TI-06；0.18.511 重建）。
//
// 职责：周期轮询 outbox（db.ClaimDueEvents，FOR UPDATE SKIP LOCKED + 同事务
// 60s 租约与 attempts 记账）→ 按事件类型分发给已注册的消费者 → 消费幂等
// （domain_event_consumers 台账先查后记）→ 失败指数退避重试、超限入 dead。
// 单条事件的失败不影响同批其他条；消费者 panic 被隔离按失败收尾，不拖死轮询。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ErrSkip 标记「不可重试的毒丸事件/非法载荷」：消费者返回包装此错误时，
// Dispatcher 记消费台账跳过该消费者并继续同事件后续消费者，不退避重投、不入 dead
//（N-7 / P1-15 补齐 skip 与 retry 的语义区分）。
var ErrSkip = errors.New("事件不可重试，按跳过处理")

// 重试策略（可观测面与 domain_events 列一一对应）：
//
//	ClaimDueEvents 在认领事务内已 attempts=attempts+1；attempts 达
//	MaxEventAttempts → status='dead'，不再重试；否则 next_attempt_at =
//	now() + base*2^(attempts-1)，封顶 RetryBackoffCap。
const (
	MaxEventAttempts    = 5
	RetryBackoffBase    = 30 * time.Second
	RetryBackoffCap     = 10 * time.Minute
	DefaultPollInterval = 2 * time.Second
	DefaultBatchSize    = 32
)

// OutboxStore 是派发器对 outbox 的窄依赖（*db.DB 结构性满足；测试用 fake）。
type OutboxStore interface {
	ClaimDueEvents(ctx context.Context, limit int) ([]*db.DomainEventRecord, error)
	RenewEventClaim(eventID string, attempts int) error
	MarkEventDispatched(eventID string, attempts ...int) error
	MarkEventFailed(eventID, lastErr string, nextAttemptAt time.Time, dead bool, attempts ...int) error
	MarkConsumerProcessed(eventID, consumer string) error
	HasConsumerProcessed(eventID, consumer string) (bool, error)
}

// EventHandler 是消费者回调。返回错误 = 本消费者本轮失败（事件整体重试）；
// panic 被派发器拦下按失败处理。
type EventHandler func(ctx context.Context, ev DomainEvent) error

// consumer 一条订阅：name（幂等台账键）+ 订阅的事件类型（空 = 全类型）。
type consumer struct {
	name  string
	types map[string]bool
	fn    EventHandler
}

// Dispatcher 是单体内的 outbox 派发器。
type Dispatcher struct {
	store    OutboxStore
	interval time.Duration
	batch    int

	mu        sync.RWMutex
	consumers []*consumer

	stopMu sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// DispatcherOptions 派发器参数（零值取缺省）。
type DispatcherOptions struct {
	PollInterval time.Duration
	BatchSize    int
}

// NewDispatcher 产出一个派发器。
func NewDispatcher(store OutboxStore, opts DispatcherOptions) *Dispatcher {
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	return &Dispatcher{store: store, interval: opts.PollInterval, batch: opts.BatchSize}
}

// RegisterConsumer 注册消费者。name 必须全局唯一（它是幂等台账的键，重复
// 注册同名的第二个 handler 不会生效）；types 为空订阅全部事件类型。
func (d *Dispatcher) RegisterConsumer(name string, types []string, fn EventHandler) error {
	if name == "" || fn == nil {
		return fmt.Errorf("消费者缺 name 或 handler")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.consumers {
		if c.name == name {
			return fmt.Errorf("消费者 %q 已注册——同名同幂等键，不允许第二个 handler", name)
		}
	}
	tm := map[string]bool{}
	for _, t := range types {
		tm[t] = true
	}
	d.consumers = append(d.consumers, &consumer{name: name, types: tm, fn: fn})
	// 稳定顺序：同事件多消费者的执行顺序确定（可复现，便于测试与排查）。
	sort.Slice(d.consumers, func(i, j int) bool { return d.consumers[i].name < d.consumers[j].name })
	return nil
}

// Start 阻塞式轮询循环（ctx 取消或 Stop 调用即退出；server 装配方放 goroutine）。
func (d *Dispatcher) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.stopMu.Lock()
	d.cancel = cancel
	d.done = done
	d.stopMu.Unlock()
	defer func() {
		cancel()
		d.stopMu.Lock()
		if d.done == done {
			d.cancel = nil
			d.done = nil
		}
		d.stopMu.Unlock()
		close(done)
	}()

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	// 启动即先轮询一次，避免首轮白等一个 poll interval。
	if _, err := d.PollOnce(runCtx); err != nil {
		log.Printf("[events] 轮询失败（下一轮重试）: %v", err)
	}
	for {
		select {
		case <-runCtx.Done():
			return
		case <-ticker.C:
			// 轮询失败不终止循环：outbox 短暂不可用只推迟本轮，可观测靠日志。
			if _, err := d.PollOnce(runCtx); err != nil {
				log.Printf("[events] 轮询失败（下一轮重试）: %v", err)
			}
		}
	}
}

// Stop 取消 Start 的上下文并等待轮询循环退出（server 关闭期用）。
func (d *Dispatcher) Stop() {
	d.stopMu.Lock()
	cancel, done := d.cancel, d.done
	d.stopMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// PollOnce 派发一批到期事件，返回本批处理条数。
func (d *Dispatcher) PollOnce(ctx context.Context) (int, error) {
	recs, err := d.store.ClaimDueEvents(ctx, d.batch)
	if err != nil {
		return 0, err
	}
	for _, rec := range recs {
		d.dispatch(ctx, rec)
	}
	return len(recs), nil
}

// dispatch 处理单条事件：消费者逐个跑（幂等台账跳过已处理）→ 全部成功标
// dispatched；任一失败标 failed/dead 并给退避。
func (d *Dispatcher) dispatch(ctx context.Context, rec *db.DomainEventRecord) {
	if rec == nil {
		return
	}
	ev := FromRecord(rec)
	d.mu.RLock()
	consumers := append([]*consumer(nil), d.consumers...)
	d.mu.RUnlock()

	// P2-22：消费者可能耗时 >60s 租约；每 20s 心跳续租，
	// 代次易主则停止续租并让旧 dispatcher 收尾走 CAS 跳过写回。
	renewCtx, stopRenew := context.WithCancel(ctx)
	defer stopRenew()
	if rec.Attempts > 0 {
		go func() {
			ticker := time.NewTicker(20 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-renewCtx.Done():
					return
				case <-ticker.C:
					if err := d.store.RenewEventClaim(rec.EventID, rec.Attempts); err != nil {
						log.Printf("[events] 事件 %s 续租失败（代次可能已易主）: %v", rec.EventID, err)
						return
					}
				}
			}
		}()
	}

	var firstErr error
	for _, c := range consumers {
		if len(c.types) > 0 && !c.types[rec.Type] {
			continue
		}
		done, err := d.store.HasConsumerProcessed(rec.EventID, c.name)
		if err != nil {
			firstErr = fmt.Errorf("查消费台账失败（%s）: %w", c.name, err)
			break
		}
		if done {
			continue
		}
		if err := runHandler(ctx, c.fn, ev); err != nil {
			if errors.Is(err, ErrSkip) {
				log.Printf("[events] 事件 %s 消费者 %s 判定不可重试，按跳过处理: %v", rec.EventID, c.name, err)
				if merr := d.store.MarkConsumerProcessed(rec.EventID, c.name); merr != nil {
					firstErr = fmt.Errorf("记消费台账失败（%s）: %w", c.name, merr)
					break
				}
				continue
			}
			firstErr = fmt.Errorf("消费者 %s 处理失败: %w", c.name, err)
			break
		}
		if err := d.store.MarkConsumerProcessed(rec.EventID, c.name); err != nil {
			firstErr = fmt.Errorf("记消费台账失败（%s）: %w", c.name, err)
			break
		}
	}

	if firstErr == nil {
		if err := d.store.MarkEventDispatched(rec.EventID, rec.Attempts); err != nil {
			if errors.Is(err, db.ErrEventClaimStale) {
				log.Printf("[events] 事件 %s 认领代次已易主，跳过过期 dispatched 写回", rec.EventID)
				return
			}
			// 事件已全部消费成功、只是状态列没写成功：按失败重投处理，
			// 重投后消费者被台账跳过，幂等性保证不产生二次副作用。
			log.Printf("[events] 事件 %s 标记 dispatched 失败（将重投，消费幂等兜底）: %v", rec.EventID, err)
			_ = d.fail(rec, "mark dispatched 失败")
		}
		return
	}
	log.Printf("[events] 事件 %s 第 %d 次处理失败: %v", rec.EventID, rec.Attempts, firstErr)
	_ = d.fail(rec, firstErr.Error())
}

// fail 计算退避并落失败态；超 MaxEventAttempts 入 dead。
// rec.Attempts 是 ClaimDueEvents 认领同事务推进后的代次，终态写回带 CAS，
// 过期重领后迟到的写回命中 0 行并返回 ErrEventClaimStale（不覆写新状态）。
func (d *Dispatcher) fail(rec *db.DomainEventRecord, msg string) error {
	attempts := rec.Attempts
	if attempts <= 0 {
		attempts = 1
	}
	if attempts >= MaxEventAttempts {
		return d.store.MarkEventFailed(rec.EventID, msg, time.Time{}, true, attempts)
	}
	backoff := RetryBackoffBase << (attempts - 1) // 30s, 60s, 120s, 240s
	if backoff > RetryBackoffCap {
		backoff = RetryBackoffCap
	}
	return d.store.MarkEventFailed(rec.EventID, msg, time.Now().Add(backoff), false, attempts)
}

// runHandler 带 panic 隔离地执行一个消费者回调。
func runHandler(ctx context.Context, fn EventHandler, ev DomainEvent) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("消费者 panic（已隔离）: %v", r)
		}
	}()
	return fn(ctx, ev)
}
