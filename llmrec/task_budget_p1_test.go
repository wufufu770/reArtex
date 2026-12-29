package llmrec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// P1-17 钉断言：TaskBudgetProvider 从 CompletionRequest 派生稳定请求指纹，
// 同一逻辑请求的重试命中同一 request_id（重复且只占一次额度），不同请求独立预扣。

func taskBudgetP1Task(t *testing.T, budget int64) (string, *db.DB) {
	t.Helper()
	d := quotaTestDB(t)
	task, err := d.CreateTask("P1-17 幂等请求测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := fmt.Sprintf("%d", task.ID)
	if err := d.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskID, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTokenBudget(db.BudgetScopeTask, taskID, db.BudgetPeriodPerTask) })
	return taskID, d
}

func taskBudgetP1Request(text string) llm.CompletionRequest {
	return llm.CompletionRequest{
		System:    []string{"系统提示"},
		Messages:  []llm.Message{llm.UserText(text)},
		MaxTokens: 100,
	}
}

type taskBudgetP1CountingProvider struct {
	calls int
}

func (p *taskBudgetP1CountingProvider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls++
	if hook := DispatchHookFrom(ctx); hook != nil {
		hook() // 模拟底层 HTTP 已真正发出请求
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}},
		"stop", llm.Usage{InputTokens: 10, OutputTokens: 5}, nil
}

func (p *taskBudgetP1CountingProvider) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(func(llm.StreamEvent, error) bool) {
		p.calls++
		if hook := DispatchHookFrom(ctx); hook != nil {
			hook()
		}
	}
}

func TestTaskBudgetProviderP1SameRequestUnsettledRetryDeduplicates(t *testing.T) {
	taskID, d := taskBudgetP1Task(t, 10000)
	p := NewTaskBudgetProvider(completeProvider{}, d)
	ctx := WithTaskID(t.Context(), taskID)
	req := taskBudgetP1Request("同一个模型请求")

	id1, est1, err := p.reserve(ctx, req)
	if err != nil || id1 <= 0 {
		t.Fatalf("首次预扣: id=%d err=%v", id1, err)
	}
	// 上层重试但前一次尚未 settle：同一逻辑请求必须命中重复错误，而不是二次占额。
	id2, _, err := p.reserve(ctx, req)
	if id2 != 0 || !errors.Is(err, db.ErrQuotaDuplicateRequest) || !IsGroupQuotaMessage(err.Error()) {
		t.Fatalf("同请求重试应返回 GroupQuotaRefusal(db.ErrQuotaDuplicateRequest)，got id=%d err=%v", id2, err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != est1.TotalTokens {
		t.Fatalf("同请求重试只应占一次额度: reserved=%d want=%d", snap.ReservedTokens, est1.TotalTokens)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM task_budget_reservations WHERE task_id=$1`, taskID).Scan(&rows); err != nil {
		t.Fatalf("查预扣记录: %v", err)
	}
	if rows != 1 {
		t.Fatalf("同请求重试只应落一条预扣记录: %d", rows)
	}
	p.settle(id1, est1, true, llm.Usage{InputTokens: 10, OutputTokens: 5})
	snap, err = d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 15 || snap.ReservedTokens != 0 {
		t.Fatalf("结算应按真实用量结清: %+v", snap)
	}
	// B-2：结算后同一逻辑请求可重新发起（复用预留行），不再终身判重。
	if id3, est3, err := p.reserve(ctx, req); err != nil || id3 <= 0 {
		t.Fatalf("结算后同请求重提应可用: id=%d err=%v", id3, err)
	} else if est3.TotalTokens != est1.TotalTokens {
		t.Fatalf("重提估算应一致: %+v != %+v", est3, est1)
	}
}

func TestTaskBudgetProviderP1DifferentRequestsIndependent(t *testing.T) {
	taskID, d := taskBudgetP1Task(t, 10000)
	p := NewTaskBudgetProvider(completeProvider{}, d)
	ctx := WithTaskID(t.Context(), taskID)

	idA, estA, err := p.reserve(ctx, taskBudgetP1Request("请求 A"))
	if err != nil || idA <= 0 {
		t.Fatalf("请求 A: id=%d err=%v", idA, err)
	}
	idB, estB, err := p.reserve(ctx, taskBudgetP1Request("请求 B"))
	if err != nil || idB <= 0 || idB == idA {
		t.Fatalf("请求 B 应独立预扣: id=%d err=%v", idB, err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != estA.TotalTokens+estB.TotalTokens {
		t.Fatalf("不同请求应独立预扣: reserved=%d want=%d", snap.ReservedTokens, estA.TotalTokens+estB.TotalTokens)
	}
}

func TestTaskBudgetProviderP1FingerprintCanonicalSemantics(t *testing.T) {
	req := llm.CompletionRequest{
		System:    []string{"系统"},
		Messages:  []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "toolu-1", Name: "search", Input: json.RawMessage(`{"b":2,"a":1}`)}}}},
		Tools:     []llm.ToolSchema{{Name: "search", Description: "搜索", InputSchema: map[string]any{"type": "object"}}},
		MaxTokens: 100,
		Thinking:  "enabled",
	}
	// 工具输入的 JSON 键序与 provider 注入的 cache_control 属非语义差异 ⇒ 同一指纹。
	reqSame := req
	reqSame.Messages = []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockToolUse, ID: "toolu-1", Name: "search", Input: json.RawMessage(`{"a":1, "b":2}`), CacheControl: map[string]any{"type": "ephemeral"}},
	}}}
	base := taskBudgetRequestFingerprint("42", db.QuotaPurposeExecution, req)
	if got := taskBudgetRequestFingerprint("42", db.QuotaPurposeExecution, reqSame); got != base {
		t.Fatalf("规范化后语义等价的请求必须同指纹: %q != %q", got, base)
	}
	if len(base) != len("tb-req-")+64 {
		t.Fatalf("指纹应为 sha256 十六进制串: %q", base)
	}
	// tool_use_id / 消息文本 / 预算池 / 任务号属语义维度 ⇒ 不同指纹。
	toolChanged := req
	toolChanged.Messages = []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockToolUse, ID: "toolu-2", Name: "search", Input: json.RawMessage(`{"b":2,"a":1}`)},
	}}}
	if got := taskBudgetRequestFingerprint("42", db.QuotaPurposeExecution, toolChanged); got == base {
		t.Fatal("不同 tool_use_id 不得碰撞")
	}
	if got := taskBudgetRequestFingerprint("42", db.QuotaPurposeFinalization, req); got == base {
		t.Fatal("不同预算池用途不得碰撞")
	}
	if got := taskBudgetRequestFingerprint("43", db.QuotaPurposeExecution, req); got == base {
		t.Fatal("不同任务不得碰撞")
	}
	if got := taskBudgetRequestFingerprint("42", db.QuotaPurposeExecution, taskBudgetP1Request("另一问题")); got == base {
		t.Fatal("不同消息文本不得碰撞")
	}
}

func TestTaskBudgetProviderP1CompleteRetryNeverDoubleCharges(t *testing.T) {
	taskID, d := taskBudgetP1Task(t, 10000)
	inner := &taskBudgetP1CountingProvider{}
	p := NewTaskBudgetProvider(inner, d)
	ctx := WithTaskID(t.Context(), taskID)
	req := taskBudgetP1Request("可重试的调用")

	if _, _, _, err := p.Complete(ctx, req); err != nil {
		t.Fatalf("首次调用: %v", err)
	}
	// B-2：首次已结算，重试不再被终身判重误杀；按独立预扣正常重放并按真实用量计费。
	if _, _, _, err := p.Complete(ctx, req); err != nil {
		t.Fatalf("结算后同一调用重试应放行: %v", err)
	}
	if inner.calls != 2 {
		t.Fatalf("结算后重试应触达底层模型一次: calls=%d", inner.calls)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 30 || snap.ReservedTokens != 0 {
		t.Fatalf("两次真实调用应按各自用量计费: %+v", snap)
	}
}

func TestTaskBudgetProviderP1StreamRetryNeverDoubleCharges(t *testing.T) {
	taskID, d := taskBudgetP1Task(t, 10000)
	inner := &taskBudgetP1CountingProvider{}
	p := NewTaskBudgetProvider(inner, d)
	ctx := WithTaskID(t.Context(), taskID)
	req := taskBudgetP1Request("流式可重试调用")

	for _, err := range p.Stream(ctx, req) {
		if err != nil {
			t.Fatalf("首次流式调用: %v", err)
		}
	}
	// B-2：结算后同请求流式重放不再终身判重。
	for _, err := range p.Stream(ctx, req) {
		if err != nil {
			t.Fatalf("结算后流式同请求重试应放行: %v", err)
		}
	}
	if inner.calls != 2 {
		t.Fatalf("结算后重试应触达底层模型一次: calls=%d", inner.calls)
	}
}
