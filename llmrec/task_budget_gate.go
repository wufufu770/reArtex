package llmrec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"iter"
	"log"
	"strconv"
	"strings"
	"sync"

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

type dispatchHookKey struct{}

// WithDispatchHook 在 ctx 挂「请求真正发出」一次性回调（P2-45）：
// 由底层 HTTP RoundTripper 在收到响应时触发，避免发包前就按估算计费。
func WithDispatchHook(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, dispatchHookKey{}, fn)
}

// DispatchHookFrom 取出本次请求的一次性发出回调。
func DispatchHookFrom(ctx context.Context) func() {
	if fn, ok := ctx.Value(dispatchHookKey{}).(func()); ok {
		return fn
	}
	return nil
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

// P1-17：任务级请求指纹。只纳入语义字段（任务、预算池、system、messages、
// tools、采样参数），排除 provider 注入的 CacheControl 等非语义状态；JSON 键序
// 与工具输入 JSON 格式先规范化，再取 sha256，保证同一逻辑请求重试命中同一
// request_id（幂等判重），不同请求互不冲突。
type taskBudgetCanonicalRequest struct {
	TaskID          string                       `json:"task_id"`
	Purpose         string                       `json:"purpose"`
	System          []string                     `json:"system,omitempty"`
	DynamicBoundary int                          `json:"dynamic_boundary"`
	Messages        []taskBudgetCanonicalMessage `json:"messages,omitempty"`
	Tools           []llm.ToolSchema             `json:"tools,omitempty"`
	MaxTokens       int                          `json:"max_tokens"`
	Temperature     *float64                     `json:"temperature,omitempty"`
	Stop            []string                     `json:"stop,omitempty"`
	Thinking        string                       `json:"thinking,omitempty"`
	ReasoningEffort string                       `json:"reasoning_effort,omitempty"`
}

type taskBudgetCanonicalMessage struct {
	Role    llm.Role                   `json:"role"`
	Content []taskBudgetCanonicalBlock `json:"content,omitempty"`
}

type taskBudgetCanonicalBlock struct {
	Type      llm.BlockType              `json:"type"`
	Text      string                     `json:"text,omitempty"`
	Thinking  string                     `json:"thinking,omitempty"`
	Signature string                     `json:"signature,omitempty"`
	ID        string                     `json:"id,omitempty"`
	Name      string                     `json:"name,omitempty"`
	Input     any                        `json:"input,omitempty"`
	ToolUseID string                     `json:"tool_use_id,omitempty"`
	Content   []taskBudgetCanonicalBlock `json:"content,omitempty"`
	IsError   bool                       `json:"is_error,omitempty"`
}

func canonicalTaskBudgetToolInput(raw json.RawMessage) any {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return trimmed // 无法解析时原样保留，避免不同非法载荷碰撞
	}
	return v
}

func canonicalTaskBudgetBlocks(blocks []llm.ContentBlock) []taskBudgetCanonicalBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]taskBudgetCanonicalBlock, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, taskBudgetCanonicalBlock{
			Type:      b.Type,
			Text:      b.Text,
			Thinking:  b.Thinking,
			Signature: b.Signature,
			ID:        b.ID,
			Name:      b.Name,
			Input:     canonicalTaskBudgetToolInput(b.Input),
			ToolUseID: b.ToolUseID,
			Content:   canonicalTaskBudgetBlocks(b.Content),
			IsError:   b.IsError,
		})
	}
	return out
}

func taskBudgetRequestFingerprint(taskID, purpose string, req llm.CompletionRequest) string {
	payload := taskBudgetCanonicalRequest{
		TaskID:          strings.TrimSpace(taskID),
		Purpose:         purpose,
		System:          req.System,
		DynamicBoundary: req.DynamicBoundary,
		Tools:           req.Tools,
		MaxTokens:       req.MaxTokens,
		Temperature:     req.Temperature,
		Stop:            req.Stop,
		Thinking:        req.Thinking,
		ReasoningEffort: req.ReasoningEffort,
	}
	if len(req.Messages) > 0 {
		payload.Messages = make([]taskBudgetCanonicalMessage, 0, len(req.Messages))
		for _, m := range req.Messages {
			payload.Messages = append(payload.Messages, taskBudgetCanonicalMessage{
				Role:    m.Role,
				Content: canonicalTaskBudgetBlocks(m.Content),
			})
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "" // fail-closed：空 request_id 会让 ReserveTaskBudget 拒绝
	}
	sum := sha256.Sum256(raw)
	return "tb-req-" + hex.EncodeToString(sum[:])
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
	purpose := QuotaPurposeFromContext(ctx)
	requestID := taskBudgetRequestFingerprint(taskID, purpose, req)
	if requestID == "" {
		return 0, estimate, GroupQuotaRefusal(errors.New("模型请求指纹计算失败"))
	}
	id, err := p.pg.ReserveTaskBudget(taskID, estimate.TotalTokens, purpose, requestID)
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
	// P2-45：dispatched 只在底层 HTTP 真正收到上游响应时由 hook 置位；
	// 连接/TLS/认证失败未发出请求 ⇒ 释放预扣而不是按估算扣费。
	dispatched := false
	var once sync.Once
	if reservationID > 0 {
		ctx = WithDispatchHook(ctx, func() {
			once.Do(func() {
				if ok, derr := p.pg.MarkTaskBudgetDispatched(reservationID); derr == nil && ok {
					dispatched = true
				}
			})
		})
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
		var once sync.Once
		if reservationID > 0 {
			ctx = WithDispatchHook(ctx, func() {
				once.Do(func() {
					if ok, derr := p.pg.MarkTaskBudgetDispatched(reservationID); derr == nil && ok {
						dispatched = true
					}
				})
			})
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
