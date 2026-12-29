// 群组预算在计量层的接入：**发请求前预扣（fail-closed），拿到真实 usage 后结算**。
//
// 三段式（LiteLLM 的 reserve → settle → release）：
//
//	预扣 —— 发请求前按**估算**扣住预算。扣不上就**不发请求**（fail closed）。
//	结算 —— 请求返回后按**真实用量**结算：多退少补（多出来的照记，不裁剪）。
//	释放 —— 确定没发出去（或已结清）时把预扣整块还回去。
//
// 关键口径（与 db/llm_usage.go 一致，不另立一套）：
//
//	token 数 = input + output，缓存**已经**含在 input 里，不再另加。
//
// 拒绝路径：预扣失败 ⇒ 构造 llmrec.GroupQuotaRefusal —— 它带 GroupQuotaMarker，
// 已提交的 agent/provider.go 认这个标记并中止请求，用户看到 GroupQuotaRefusalCopy。
// 拒绝消息里**不带任何额度数字**：额度只留在账上（group_quotas /
// group_quota_periods / group_quota_refusals）。
package llmrec

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

const (
	// C-P2-5：结算/释放是请求收尾的唯一一次落账机会，瞬时 DB 抖动不能静默吞掉
	//（否则 output tokens 永久漏记，直到 10 分钟后清扫器只按输入估算补记）。
	quotaOpMaxAttempts   = 3
	quotaOpRetryBaseWait = 10 * time.Millisecond
)

// withQuotaRetry 对结算/释放做有界重试，并把最终错误返回给调用方记日志。
// 确定性错误（预扣已不存在/已终态）不重试；正常一次成功时零额外开销。
func withQuotaRetry[T any](op func() (T, error)) (T, error) {
	var zero T
	var err error
	for attempt := 1; attempt <= quotaOpMaxAttempts; attempt++ {
		var v T
		v, err = op()
		if err == nil {
			return v, nil
		}
		if errors.Is(err, db.ErrQuotaReservationNotHeld) {
			return zero, err
		}
		if attempt < quotaOpMaxAttempts {
			time.Sleep(time.Duration(attempt) * quotaOpRetryBaseWait)
		}
	}
	return zero, err
}

// QuotaResolver 把一次模型调用解析到它所属的群组。
//
// ok = false：这次调用**不属于任何群组**（平台里绝大多数调用不在大厅里）——
// 不是错误，不拦截。err != nil：解析失败 —— 调用方必须按拒绝处理（fail closed）。
type QuotaResolver func(ctx context.Context, taskID string) (groupID int64, ok bool, err error)

// QuotaGate 是群组预算的预扣闸门。
type QuotaGate struct {
	pg      *db.DB
	resolve QuotaResolver
	seq     atomic.Uint64

	// 预算阈值预警（方案 v3 缺陷 C2）：结算后按群组剩余额度跨线发一次通知。
	// warned 的键是 (period, group, level)——周期换届后键自然失效（换新键）。
	notifMu sync.Mutex
	notif   QuotaBudgetNotifier
	warned  map[string]struct{}
}

// QuotaBudgetNotifier 是预算阈值预警回调。level ∈ {"50","80"}（已消耗百分比档）。
type QuotaBudgetNotifier func(info db.QuotaSettleInfo, level string)

// PG 返回闸门持有的数据库句柄（供同链的任务级预算闸门共用）。
func (g *QuotaGate) PG() *db.DB {
	if g == nil {
		return nil
	}
	return g.pg
}

// SetBudgetNotifier 注册预警回调（server 装配时注入，把预警转成任务播报/通知
// 事件）。nil = 不预警。必须在第一次 Reserve 之前注册才有完整效果（实际只在
// 装配点调用一次）。
func (g *QuotaGate) SetBudgetNotifier(fn QuotaBudgetNotifier) {
	if g == nil {
		return
	}
	g.notifMu.Lock()
	defer g.notifMu.Unlock()
	g.notif = fn
}

// noteThreshold 在一次结算后检查剩余额度：50%/80% 预警与 25% 二级扩展冻结线
// 统一按「扣 10% 收尾缓冲后的可用池」计算（db.BudgetThresholdLevels）。
// 每 (群组, 周期, 档) 至多发一次——跨线只报进入时刻，不逐调用刷屏。
func (g *QuotaGate) noteThreshold(info db.QuotaSettleInfo) {
	if g == nil || info.Budget <= 0 || info.GroupID == 0 {
		return
	}
	g.notifMu.Lock()
	defer g.notifMu.Unlock()
	if g.notif == nil {
		return
	}
	remaining := info.Remaining
	if remaining < 0 {
		remaining = 0
	}
	// 与 server/quota_gate.go、db/task_budget.go 统一口径：50%/80% 预警与
	// 25% 二级扩展冻结线全部基于「扣 10% 收尾缓冲后的可用池」。
	// 一次结算可能跨越多档，按跨越的档位逐档补齐通知，不漏报「50」档。
	levels := db.BudgetThresholdLevels(info.Budget, remaining)
	if g.warned == nil {
		g.warned = map[string]struct{}{}
	}
	if len(levels) == 0 {
		return
	}
	for _, level := range levels {
		key := info.PeriodKey + "|" + strconv.FormatInt(info.GroupID, 10) + "|" + level
		if _, done := g.warned[key]; done {
			continue
		}
		// 上限护栏：warned 只增不减（一天最多几十个键，正常部署远到不了），
		// 但防呆——键数异常膨胀时整表重置，宁可多报一次也不无界吃内存。
		if len(g.warned) > 4096 {
			g.warned = map[string]struct{}{}
		}
		g.warned[key] = struct{}{}
		g.notif(info, level)
	}
}

// NewQuotaGate 建一个预算闸门。resolve 为 nil 时用 TaskGroupResolver（按 task
// 解析群组）。pg 为 nil 时闸门不生效（未接入预算的部署不受影响）。
func NewQuotaGate(pg *db.DB, resolve QuotaResolver) *QuotaGate {
	if resolve == nil {
		resolve = TaskGroupResolver(pg)
	}
	return &QuotaGate{pg: pg, resolve: resolve}
}

// TaskGroupResolver 按 task registry id 解析群组（默认解析器）。
//
// task id 为空 ⇒ 不属于任何群组（平台对话路径没有 task id）⇒ 不受限。
// task id 解析不出数字 ⇒ **当作解析失败**（fail closed）：宁可不放行，也不
// 因为"看不懂"就跳过预算闸门。
func TaskGroupResolver(pg *db.DB) QuotaResolver {
	return func(ctx context.Context, taskID string) (int64, bool, error) {
		taskID = strings.TrimSpace(taskID)
		if taskID == "" {
			return 0, false, nil
		}
		if pg == nil {
			return 0, false, errors.New("预算闸门没有数据库句柄")
		}
		id, err := strconv.ParseInt(taskID, 10, 64)
		if err != nil || id <= 0 {
			return 0, false, fmt.Errorf("任务 id 不是合法的数字 id")
		}
		gid, err := pg.GroupIDForScope(id, 0)
		if err != nil {
			return 0, false, err
		}
		if gid == 0 {
			return 0, false, nil
		}
		return gid, true, nil
	}
}

// Reserve 为一次模型调用预扣预算，返回预扣 id。
//
// 返回 (0, nil) 表示这次调用不受预算约束（没有闸门，或不属于任何群组）。
// 任何失败都返回错误 —— 调用方据此**拒绝发请求**。
func (g *QuotaGate) Reserve(ctx context.Context, taskID string, est QuotaEstimate) (int64, error) {
	if g == nil || g.pg == nil {
		return 0, nil
	}
	groupID, ok, err := g.resolve(ctx, taskID)
	if err != nil {
		g.pg.RecordQuotaRefusal(0, "", db.QuotaRefusalCheckFailed, taskID)
		return 0, fmt.Errorf("群组预算检查失败: %w", err)
	}
	if !ok {
		return 0, nil
	}
	requestID := g.newRequestID(taskID)
	reservationID, err := g.pg.ReserveGroupQuota(groupID, db.QuotaReservation{
		RequestID:    requestID,
		Tokens:       est.TotalTokens,
		InputTokens:  est.InputTokens,
		OutputTokens: est.OutputTokens,
		TaskID:       taskID,
		Purpose:      QuotaPurposeFromContext(ctx),
	})
	if err != nil {
		g.pg.RecordQuotaRefusal(groupID, requestID, quotaRefusalReason(err), taskID)
		return 0, err
	}
	return reservationID, nil
}

// newRequestID 生成一次模型调用的唯一 id（同一个 id 只能预扣一次）。
func (g *QuotaGate) newRequestID(taskID string) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		taskID = "none"
	}
	return fmt.Sprintf("q-%s-%d-%d", taskID, time.Now().UnixNano(), g.seq.Add(1))
}

// Settle 按真实 usage 结算一次预扣。
//
// 口径：total = input + output（缓存已含在 input 里，不重复计）。
// 结算成功后检查群组剩余额度，跨过 80%/50% 消耗线时各发一次预警（见
// SetBudgetNotifier——每群组每周期每档至多一次）。
// 有界重试后仍失败则落明确错误日志并返回错误（C-P2-5：绝不静默吞掉 output tokens）。
func (g *QuotaGate) Settle(reservationID int64, usage llm.Usage) error {
	if g == nil || g.pg == nil || reservationID == 0 {
		return nil
	}
	in, out := int64(usage.InputTokens), int64(usage.OutputTokens)
	info, err := withQuotaRetry(func() (db.QuotaSettleInfo, error) {
		return g.pg.SettleGroupQuota(reservationID, db.QuotaUsage{
			InputTokens:  in,
			OutputTokens: out,
			CacheRead:    int64(usage.CacheReadTokens),
			CacheWrite:   int64(usage.CacheWriteTokens),
			TotalTokens:  in + out,
		})
	})
	if err != nil {
		log.Printf("[quota] 群组预算结算失败（input=%d output=%d，已重试 %d 次，未记账）: reservation=%d err=%v",
			in, out, quotaOpMaxAttempts, reservationID, err)
		return fmt.Errorf("群组预算结算失败(reservation=%d): %w", reservationID, err)
	}
	g.noteThreshold(info)
	return nil
}

// SettleDispatchedFailure 结算"请求已发出但没有 usage"的调用。
//
// 按**输入估算**结算而不是记 0：请求确实发出去了，供应商已经计了输入侧，记 0
// 等于白嫖计费窗口。估算优先从预扣行反查（以库里的为准），读不到才用调用点
// 带来的估算。失败时记日志并返回错误（C-P2-5）。
func (g *QuotaGate) SettleDispatchedFailure(reservationID int64, estimate QuotaEstimate) error {
	if g == nil || g.pg == nil || reservationID == 0 {
		return nil
	}
	input, _, err := g.pg.QuotaReservationEstimate(reservationID)
	if err != nil || input <= 0 {
		input = estimate.InputTokens
	}
	info, err := withQuotaRetry(func() (db.QuotaSettleInfo, error) {
		return g.pg.SettleGroupQuota(reservationID, db.QuotaUsage{
			InputTokens: input,
			TotalTokens: input,
		})
	})
	if err != nil {
		log.Printf("[quota] 已发出调用的输入估算结算失败（input=%d，已重试 %d 次）: reservation=%d err=%v",
			input, quotaOpMaxAttempts, reservationID, err)
		return fmt.Errorf("群组预算估算结算失败(reservation=%d): %w", reservationID, err)
	}
	g.noteThreshold(info)
	return nil
}

// Release 释放一次预扣（确定没有花出去）。有界重试并落日志/返回错误（C-P2-5）。
func (g *QuotaGate) Release(reservationID int64) error {
	if g == nil || g.pg == nil || reservationID == 0 {
		return nil
	}
	_, err := withQuotaRetry(func() (struct{}, error) {
		return struct{}{}, g.pg.ReleaseGroupQuota(reservationID)
	})
	if err != nil {
		log.Printf("[quota] 群组预算释放失败（已重试 %d 次，预扣继续占用额度）: reservation=%d err=%v",
			quotaOpMaxAttempts, reservationID, err)
		return fmt.Errorf("群组预算释放失败(reservation=%d): %w", reservationID, err)
	}
	return nil
}

// quotaRefusalReason 把预扣失败映射成机器可读的原因码（不含额度数字）。
func quotaRefusalReason(err error) string {
	switch {
	case errors.Is(err, db.ErrQuotaBudgetExceeded):
		return db.QuotaRefusalBudgetExceeded
	case errors.Is(err, db.ErrQuotaStateNotActive):
		return db.QuotaRefusalStateNotActive
	case errors.Is(err, db.ErrQuotaNoBudget):
		return db.QuotaRefusalNoBudget
	case errors.Is(err, db.ErrQuotaDuplicateRequest):
		return db.QuotaRefusalDuplicate
	default:
		return db.QuotaRefusalCheckFailed
	}
}

// quotaRefusalCause 把预扣失败映射成**可以出现在用户可见文案里**的原因。
//
// 只透传哨兵错误；数据库原始错误（可能含 SQL 文本与数字）不透传 —— 拒绝消息
// 里既不该出现额度数字，也不该出现内部细节。原始错误由账与日志承载。
func quotaRefusalCause(err error) error {
	switch {
	case errors.Is(err, db.ErrQuotaBudgetExceeded):
		return db.ErrQuotaBudgetExceeded
	case errors.Is(err, db.ErrQuotaStateNotActive):
		return db.ErrQuotaStateNotActive
	case errors.Is(err, db.ErrQuotaNoBudget):
		return db.ErrQuotaNoBudget
	case errors.Is(err, db.ErrQuotaDuplicateRequest):
		return db.ErrQuotaDuplicateRequest
	default:
		return errors.New("群组预算检查未通过")
	}
}

// QuotaProvider 在模型调用的前后挂上预算闸门。
//
// 它包在 provider 链里、**recorder 之内**：拒绝发生时 recorder 仍会把它记成
// 一次失败调用（llm_usage 里留痕），而拒绝本身另有 group_quota_refusals 留痕。
type QuotaProvider struct {
	inner llm.Provider
	gate  *QuotaGate
}

// NewQuotaProvider 把预算闸门装到 inner 前面。
func NewQuotaProvider(inner llm.Provider, gate *QuotaGate) *QuotaProvider {
	return &QuotaProvider{inner: inner, gate: gate}
}

// MarkDispatched 落「请求已发出」标记（W10，方案 v10 §6），返回标记是否生效。
//
// 必须在请求发出**前**调用：崩在 dispatch 与 settle 之间时，预扣仍留在「已计费」
// 状态，清扫器按输入估算结算而不是整块释放（否则等于白嫖供应商的计费窗口）。
// 返回 true 表示库中 held 行已置 dispatched=true：调用点须按 dispatched 分支
// 结算（输入估算），与清扫器口径一致；返回 false 表示标记失败或预扣已非 held，
// best-effort 不拦请求，但不得冒充「已发出」。
func (g *QuotaGate) MarkDispatched(reservationID int64) bool {
	if g == nil || g.pg == nil || reservationID == 0 {
		return false
	}
	ok, err := g.pg.MarkQuotaReservationDispatched(reservationID)
	return err == nil && ok
}

// Stream 实现 llm.Provider：迭代前预扣，迭代结束后结算。
func (p *QuotaProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		reservationID, estimate, err := p.reserve(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		var usage llm.Usage
		// W10（方案 v10 §6）：派发权威点——请求真正出网前落 dispatched 标记。
		// 之前的缺口：预留从未标记 ⇒ 崩溃残留的 held 预扣会被清扫器当成「没发出」
		// 整块释放，多算了预算余量。本地 dispatched 取自标记结果，零事件/
		// 首事件前退出时同样走输入估算结算，与清扫器口径一致。
		dispatched := false
		var once sync.Once
		prev := DispatchHookFrom(ctx)
		ctx = WithDispatchHook(ctx, func() {
			if prev != nil {
				prev()
			}
			once.Do(func() {
				if p.gate.MarkDispatched(reservationID) {
					dispatched = true
				}
			})
		})
		defer func() { p.settle(reservationID, estimate, dispatched, usage) }()

		for ev, err := range p.inner.Stream(ctx, req) {
			// 请求已经发出（哪怕紧接着就报错）：失败时按输入估算结算，不记 0。
			// 用量折叠遵循上游契约（norma/llm/accumulate.go）：message_start 走
			// llm.Usage.Add，message_delta 走 llm.Usage.MergeEcho —— 后者对**回显**
			// 字段取大而不是求和（现役 MiniMax 端点的全部用量只在 message_delta，
			// 见 research-notes §27）。
			switch ev.Type {
			case llm.SEMessageStart:
				usage.Add(ev.Usage)
			case llm.SEMessageDelta:
				usage.MergeEcho(ev.Usage)
			}
			if err != nil {
				yield(ev, err)
				return
			}
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// Complete 实现 llm.Provider：调用前预扣，返回后结算。
func (p *QuotaProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	reservationID, estimate, err := p.reserve(ctx, req)
	if err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	// P2-45：群组 dispatched 同样在底层 HTTP 真实收到上游响应时置位，
	// 连接阶段失败释放预扣而非按估算扣群组预算。
	dispatched := false
	var once sync.Once
	prev := DispatchHookFrom(ctx)
	ctx = WithDispatchHook(ctx, func() {
		if prev != nil {
			prev()
		}
		once.Do(func() {
			if p.gate.MarkDispatched(reservationID) {
				dispatched = true
			}
		})
	})
	msg, stopReason, usage, err := p.inner.Complete(ctx, req)
	p.settle(reservationID, estimate, dispatched, usage)
	return msg, stopReason, usage, err
}

// reserve 预扣；失败时返回**带 GroupQuotaMarker 的拒绝错误**。
func (p *QuotaProvider) reserve(ctx context.Context, req llm.CompletionRequest) (int64, QuotaEstimate, error) {
	if p.gate == nil {
		return 0, QuotaEstimate{}, nil
	}
	estimate, err := EstimateTokens(req, DefaultRetryBudget)
	if err != nil {
		// 估算不出来 ⇒ fail closed（拒绝调用）。**禁止**退回"发出去再查额度"：
		// 那正是估算失败时预算闸门被整条跳过、预算形同虚设的漏洞。
		return 0, QuotaEstimate{}, GroupQuotaRefusal(errors.New("模型请求估算失败"))
	}
	taskID := TaskIDFrom(ctx)
	reservationID, err := p.gate.Reserve(ctx, taskID, estimate)
	if err != nil {
		return 0, QuotaEstimate{}, GroupQuotaRefusal(quotaRefusalCause(err))
	}
	return reservationID, estimate, nil
}

// settle 按三种结局收尾：真实 usage / 输入估算（已发出但没 usage）/ 释放。
// 调用已返回/即将返回，不能改写响应；三路结算的失败均由 QuotaGate 有界重试
// 并落 [quota] 明确日志（C-P2-5），这里不再重复记日志。
func (p *QuotaProvider) settle(reservationID int64, estimate QuotaEstimate, dispatched bool, usage llm.Usage) {
	if reservationID == 0 || p.gate == nil {
		return
	}
	var err error
	switch {
	case dispatched && (usage.InputTokens > 0 || usage.OutputTokens > 0):
		err = p.gate.Settle(reservationID, usage)
	case dispatched:
		err = p.gate.SettleDispatchedFailure(reservationID, estimate)
	default:
		err = p.gate.Release(reservationID)
	}
	_ = err // 已由 QuotaGate 记录日志；收尾失败不影响已经产生的模型响应
}
