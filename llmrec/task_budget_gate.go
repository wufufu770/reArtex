package llmrec

import (
	"context"
	"errors"
	"iter"
	"log"
	"strconv"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// 任务 1.6：任务级 reserve_budget 接进计量层 provider 链。
//
// 与 QuotaGate（群组维度）并列的同一套三段式：发请求前按估算 fail-closed 预扣，
// 返回后按真实 usage 结算（多退少补），已发出但无 usage 按输入估算结算。
// 通过 ctx 的 finalization 用途标记，终态总结/证据整理/报告导出动用独立 10%
// 缓冲池（主池耗尽时仍能完成 J-05 终态总结，不降级为模板兜底）。
//
// 未配置 token_budgets 限额时 db.ReserveTaskBudget 返回 (0, nil)，本层不拦截，
// 保持「无预算部署」既有行为；一旦配置即严格执行。
//
// P1-12 / P1-13：仅显式开启 ARTEX_LEGACY_BUDGET_WARN_ONLY / settings.legacy_budget_warn_only
// 时，token_budgets 退回「只告警不拦截」旧语义（见 db/budget_legacy_gate.go）；
// 缺省与非法值一律保持上述 fail-closed 新语义。

type finalizationPurposeKey struct{}

// WithFinalizationPurpose 标记本次模型调用属于收尾用途（动用 10% 缓冲池）。
func WithFinalizationPurpose(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, finalizationPurposeKey{}, true)
}

// IsFinalizationPurpose 报告 ctx 是否标记为收尾用途。
func IsFinalizationPurpose(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(finalizationPurposeKey{}).(bool)
	return v
}

// QuotaPurposeFromContext 把收尾标记映射成 db 的额度池用途。
func QuotaPurposeFromContext(ctx context.Context) string {
	if IsFinalizationPurpose(ctx) {
		return db.QuotaPurposeFinalization
	}
	return db.QuotaPurposeExecution
}

// TaskBudgetProvider 在模型调用前后挂任务级预算闸门。
type TaskBudgetProvider struct {
	inner llm.Provider
	pg    *db.DB
}

// NewTaskBudgetProvider 组装任务级预算闸门（pg 为 nil 时纯透传）。
func NewTaskBudgetProvider(inner llm.Provider, pg *db.DB) *TaskBudgetProvider {
	return &TaskBudgetProvider{inner: inner, pg: pg}
}

// taskQuotaRefusalCause 只透传哨兵错误（不带额度数字/内部 SQL）。
func taskQuotaRefusalCause(err error) error {
	switch {
	case errors.Is(err, db.ErrTaskBudgetExceeded), errors.Is(err, db.ErrQuotaBudgetExceeded):
		return db.ErrQuotaBudgetExceeded
	case errors.Is(err, db.ErrTaskBudgetNoBudget), errors.Is(err, db.ErrQuotaNoBudget):
		return db.ErrQuotaNoBudget
	case errors.Is(err, db.ErrTaskBudgetDuplicateRequest), errors.Is(err, db.ErrQuotaDuplicateRequest):
		return db.ErrQuotaDuplicateRequest
	default:
		return errors.New("任务预算检查未通过")
	}
}

func (p *TaskBudgetProvider) reserve(ctx context.Context, req llm.CompletionRequest) (int64, QuotaEstimate, error) {
	if p == nil || p.pg == nil {
		return 0, QuotaEstimate{}, nil
	}
	estimate, err := EstimateTokens(req, DefaultRetryBudget)
	if err != nil {
		return 0, QuotaEstimate{}, GroupQuotaRefusal(errors.New("模型请求估算失败"))
	}
	taskID := TaskIDFrom(ctx)
	if taskID == "" {
		return 0, estimate, nil
	}
	id, err := p.pg.ReserveTaskBudget(taskID, estimate.TotalTokens, QuotaPurposeFromContext(ctx))
	if err != nil {
		// P1-12 旧语义：仅显式开启时，即使切换瞬间的残留预扣拒绝也降级为预警放行；
		// 默认新语义/非法开关值绝不进入此分支，仍严格 fail-closed。
		if p.pg.LegacyBudgetWarnOnly() {
			log.Printf("[taskbudget] 旧语义预警：任务 %s 预算预扣失败但按旧口径仅告警不拦截: %v", taskID, err)
			return 0, estimate, nil
		}
		return 0, estimate, GroupQuotaRefusal(taskQuotaRefusalCause(err))
	}
	return id, estimate, nil
}

func (p *TaskBudgetProvider) settle(reservationID int64, estimate QuotaEstimate, dispatched bool, usage llm.Usage) {
	if reservationID == 0 || p == nil || p.pg == nil {
		return
	}
	actual := int64(usage.InputTokens) + int64(usage.OutputTokens)
	var target int64
	var err error
	switch {
	case dispatched && actual > 0:
		target = actual
		err = settleTaskBudgetWithRetry(p.pg, reservationID, actual)
	case dispatched:
		target = estimate.InputTokens
		err = settleTaskBudgetWithRetry(p.pg, reservationID, estimate.InputTokens)
	default:
		_, err = withQuotaRetry(func() (struct{}, error) {
			return struct{}{}, p.pg.ReleaseTaskBudget(reservationID)
		})
	}
	if err != nil {
		log.Printf("[taskbudget] 结算/释放失败（tokens=%d，已重试 %d 次）: reservation=%d err=%v",
			target, quotaOpMaxAttempts, reservationID, err)
	}
}

func settleTaskBudgetWithRetry(d *db.DB, reservationID, actual int64) error {
	_, err := withQuotaRetry(func() (struct{}, error) {
		return struct{}{}, d.SettleTaskBudget(reservationID, actual)
	})
	return err
}

// Complete 实现 llm.Provider：调用前预扣，返回后结算。
func (p *TaskBudgetProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if p == nil || p.pg == nil {
		return p.inner.Complete(ctx, req)
	}
	reservationID, estimate, err := p.reserve(ctx, req)
	if err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	dispatched := false
	if reservationID > 0 {
		dispatched, _ = p.pg.MarkTaskBudgetDispatched(reservationID)
	}
	msg, stopReason, usage, err := p.inner.Complete(ctx, req)
	p.settle(reservationID, estimate, dispatched, usage)
	return msg, stopReason, usage, err
}

// Stream 实现 llm.Provider：迭代前预扣，迭代结束后结算。
func (p *TaskBudgetProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	if p == nil || p.pg == nil {
		return p.inner.Stream(ctx, req)
	}
	return func(yield func(llm.StreamEvent, error) bool) {
		reservationID, estimate, err := p.reserve(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		dispatched := false
		if reservationID > 0 {
			dispatched, _ = p.pg.MarkTaskBudgetDispatched(reservationID)
		}
		var usage llm.Usage
		defer func() { p.settle(reservationID, estimate, dispatched, usage) }()
		for ev, err := range p.inner.Stream(ctx, req) {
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

// finalizationTaskContext 把任务号与收尾用途一并挂上（供 server 终态总结调用）。
func finalizationTaskContext(ctx context.Context, taskID int64) context.Context {
	return WithFinalizationPurpose(WithTaskID(ctx, strconv.FormatInt(taskID, 10)))
}
