package server

import (
	"sync"
	"time"
)

// 通用三态熔断器（D-09-W1，0.15.139）：closed → open → half-open，纯内存无 DB。
//
// 语义边界（卡面核对结论，评估详见交付报告）：
//   - internal/edge/circuit.go 的 DegenerateTracker（3 连败）/StallTracker（4 轮
//     停滞）是 Edge 侧假设退化/判据停滞的专属计数，键是假设/判据——本熔断管
//     【跨轮意图派发失败】，键是意图；不收编、不替换（卡面明确）。
//   - loopguard（H-03）管【轮内重复】；三者正交。
//   - 与租约回收的时序正交（停止条件核对）：回收（sweepExpiredLeases）只改
//     state 回 open，不产生结算 Record——计数只发生在 runIntent 终态分流处，
//     两者无共享路径，无冲突。
//
// 安全要求：熔断打开绝不静默（打开由调用方落审计）；熔断不得永久阻断——
// half-open 试探 + 试探丢失的时限重放保证最终可恢复。

type breakerState string

const (
	breakerClosed   breakerState = "closed"
	breakerOpen     breakerState = "open"
	breakerHalfOpen breakerState = "half_open"
)

// BreakerConfig 是熔断参数（可配，卡面①）。
type BreakerConfig struct {
	FailThreshold int           // 连败阈值：达到即打开
	OpenDuration  time.Duration // 打开时长：过后进半开试探
	HalfOpenMax   int           // 半开试探次数（卡面：试 1 次）
}

// DefaultBreakerConfig 是通用默认（卡面：5 连败 / 开 5 分钟 / 半开试 1 次）。
func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{FailThreshold: 5, OpenDuration: 5 * time.Minute, HalfOpenMax: 1}
}

// IntentBreakerConfig 是意图派发熔断实例的参数（卡面：同一意图连续失败
// 3 次 → 熔断 10 分钟，claimNext 跳过；半开 1 次）。
func IntentBreakerConfig() BreakerConfig {
	return BreakerConfig{FailThreshold: 3, OpenDuration: 10 * time.Minute, HalfOpenMax: 1}
}

// Breaker 是单个键的三态熔断器。Allow 是派发闸（claimNext 调）；Record 是
// 结算回写（runIntent 终态分流调）。全部方法并发安全。
type Breaker struct {
	mu           sync.Mutex
	cfg          BreakerConfig
	state        breakerState
	consec       int       // 连续可重试失败数（closed 态累计；成功清零）
	openedAt     time.Time // 进入 open/half_open 的时刻（open 时长与试探时限的基准）
	halfOpenUsed int       // 本试探窗口已消耗的试探次数
}

// NewBreaker 构造熔断器（初始 closed）。
func NewBreaker(cfg BreakerConfig) *Breaker {
	if cfg.FailThreshold <= 0 {
		cfg.FailThreshold = 5
	}
	if cfg.OpenDuration <= 0 {
		cfg.OpenDuration = 5 * time.Minute
	}
	if cfg.HalfOpenMax <= 0 {
		cfg.HalfOpenMax = 1
	}
	return &Breaker{cfg: cfg, state: breakerClosed}
}

// Allow 报告本次派发是否放行。open 态经过 OpenDuration 后转 half_open；半开
// 试探按 HalfOpenMax 消耗；试探发出后一直没等到 Record（执行中断/丢失）超过
// 一个 OpenDuration 时重放试探——防永久阻断（安全要求）。
func (b *Breaker) Allow() bool {
	if b == nil {
		return true // 未装配熔断 = 不设闸
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	switch b.state {
	case breakerClosed:
		return true
	case breakerOpen:
		if now.Sub(b.openedAt) < b.cfg.OpenDuration {
			return false
		}
		b.state = breakerHalfOpen
		b.halfOpenUsed = 0
		b.openedAt = now // 试探窗口起点（重放时限的基准）
		// fallthrough 到 half_open 消耗试探
		if b.halfOpenUsed < b.cfg.HalfOpenMax {
			b.halfOpenUsed++
			return true
		}
		return false
	default: // half_open
		if b.halfOpenUsed >= b.cfg.HalfOpenMax {
			// 试探已消耗但 Record 一直没来：超过一个试探窗口后重放。
			if now.Sub(b.openedAt) < b.cfg.OpenDuration {
				return false
			}
			b.halfOpenUsed = 0
			b.openedAt = now
		}
		b.halfOpenUsed++
		return true
	}
}

// Record 回写一次结果。success=true：半开试探成功 → closed 清零（卡面④）；
// closed 态成功 → 清零连败。success=false：累计连败，达阈值 → open（返回
// tripped=true，调用方落审计）；半开试探失败 → 回 open 重新计时（不重复
// 报 tripped——首次打开才告警）。
func (b *Breaker) Record(success bool) (state breakerState, tripped bool) {
	if b == nil {
		return breakerClosed, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if success {
		b.state = breakerClosed
		b.consec = 0
		b.halfOpenUsed = 0
		return b.state, false
	}
	b.consec++
	switch b.state {
	case breakerClosed:
		if b.consec >= b.cfg.FailThreshold {
			b.state = breakerOpen
			b.openedAt = time.Now()
			b.halfOpenUsed = 0
			return b.state, true
		}
	case breakerHalfOpen:
		// 试探失败：回 open 重新计时（等待下一个试探窗口）。
		b.state = breakerOpen
		b.openedAt = time.Now()
		b.halfOpenUsed = 0
	case breakerOpen:
		// 不该发生（Allow 已拦）；保守：不动计时。
	}
	return b.state, false
}

// State 返回当前态（观测用）。
func (b *Breaker) State() breakerState {
	if b == nil {
		return breakerClosed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// IntentBreakers 是意图派发熔断表（键=意图 id，exploration_nodes 全局唯一）。
// 纯内存；条目在意图成功结算（done）时清除，失败类条目体量小（只有可重试类
// 失败才计数）、随进程生命周期存在——量级受失败意图数约束，不做后台清扫。
type IntentBreakers struct {
	mu  sync.Mutex
	m   map[int64]*Breaker
	cfg BreakerConfig // 测试可注入短时长驱动半开路径
}

// recordFail 记一次可重试失败，返回是否本次触发打开。
func (ib *IntentBreakers) recordFail(intentID int64) (tripped bool) {
	b := ib.breaker(intentID)
	if b == nil {
		return false
	}
	_, tripped = b.Record(false)
	return tripped
}

// allows 查询该意图当前是否放行派发（claimNext 闸）。
func (ib *IntentBreakers) allows(intentID int64) bool {
	return ib.breaker(intentID).Allow()
}

// clear 清除该意图的熔断条目（成功结算 closed 清零 + 收表）。
func (ib *IntentBreakers) clear(intentID int64) {
	if ib == nil {
		return
	}
	ib.mu.Lock()
	defer ib.mu.Unlock()
	delete(ib.m, intentID)
}

func (ib *IntentBreakers) breaker(intentID int64) *Breaker {
	if ib == nil {
		return nil // nil 表 = 不设闸
	}
	ib.mu.Lock()
	defer ib.mu.Unlock()
	if ib.m == nil {
		ib.m = make(map[int64]*Breaker)
	}
	if ib.cfg.FailThreshold <= 0 {
		ib.cfg = IntentBreakerConfig()
	}
	b, ok := ib.m[intentID]
	if !ok {
		b = NewBreaker(ib.cfg)
		ib.m[intentID] = b
	}
	return b
}
