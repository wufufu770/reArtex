package agent

import (
	"context"
	"errors"
	"iter"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// arch/2.4 红断言：chat lane（edge / edge_exec / auto / mainagent）必须把任务号
// 挂到 llmrec ctx——否则共享 provider 链上的 TaskBudgetProvider（ReserveTaskBudget）
// 对偏锋调用完全零命中，主 Loop 与 pianfeng 就不在同一张账本上。
type arch24CaptureProvider struct {
	ctx context.Context
}

func (p *arch24CaptureProvider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.ctx = ctx
	if hook := llmrec.DispatchHookFrom(ctx); hook != nil {
		hook() // 模拟底层 HTTP 已真正发出请求
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
}

func (p *arch24CaptureProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		_, stop, _, err := p.Complete(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: stop}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func TestEdgeChatRunCarriesTaskBudgetIdentity(t *testing.T) {
	p := &arch24CaptureProvider{}
	c := NewChatAgent(p, "fixture", t.TempDir(), nil, 1000)
	c.SetNonStreaming(func() bool { return true })
	ctx := WithRunInfo(t.Context(), RunInfo{TaskID: 4242, ExplorationID: 77})
	if _, err := c.Chat(ctx, "edge_exec", "conv-arch24-edge", "总控一轮", 1, time.Minute, false, nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got := llmrec.TaskIDFrom(p.ctx); got != "4242" {
		t.Fatalf("edge_exec 的 chat 调用未携带任务号 ⇒ ReserveTaskBudget 不拦截: got %q, want 4242", got)
	}
}

// arch/2.4 钉断言：edge/edge_exec 角色恒挂主 Loop 同款两层 LoopGuard，
// 且守卫经 WithLoopGuard 进入工具结果装饰器上下文。
func TestEdgeRolesUseTwoLayerLoopGuard(t *testing.T) {
	for _, key := range []string{"edge", "edge_exec", "mainagent", "auto"} {
		if !RoleUsesLoopGuard(key) {
			t.Fatalf("角色 %q 必须恒挂两层 LoopGuard", key)
		}
	}
	if RoleUsesLoopGuard("unknown-custom-agent") {
		t.Fatal("未登记角色不得被强制收敛")
	}
	g := NewLoopGuard()
	r := NewLoopGuardRunner(nil, g)
	ctx := WithLoopGuard(t.Context(), g)
	if LoopGuardFromContext(ctx) != g {
		t.Fatal("WithLoopGuard 未把守卫挂进上下文")
	}
	inputs := []string{
		`{"url":"https://api.example.com/api/users/1?ts=1","method":"GET"}`,
		`{"method":"GET","url":"https://api.example.com/api/users/2?ts=2"}`,
		`{"url":"HTTPS://API.EXAMPLE.COM:443/api/users/3?ts=3","method":"GET"}`,
	}
	for i, raw := range inputs {
		block, _, _ := r.PreToolUse(ctx, "WebFetch", []byte(raw))
		if i < 2 && block {
			t.Fatalf("第 %d 次归一目标调用应放行", i+1)
		}
		if i == 2 && (!block || g.ShouldSwitchIntent() == false) {
			t.Fatalf("第 3 次微调绕过必须被第二层硬拦且触发切方向: block=%v", block)
		}
	}
}

// arch/2.4 钉断言：edge_exec 的 chat 模型调用经共享 provider 链落进同一
// ReserveTaskBudget 账本——预算耗尽即拒绝，有额度则原子预扣并结算。
func TestEdgeChatBudgetProviderSharesTaskLedger(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("DSN: %v", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer pg.Close()
	task, err := pg.CreateTask("arch24 edge chat 预算", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	tidStr := strconv.FormatInt(task.ID, 10)
	budget := int64(20000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: tidStr, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTokenBudget(db.BudgetScopeTask, tidStr, db.BudgetPeriodPerTask) })
	// 主池用尽（扣 10% 缓冲后 18000）。
	rid, err := pg.ReserveTaskBudget(tidStr, 18000, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SettleTaskBudget(rid, 18000); err != nil {
		t.Fatal(err)
	}
	capture := &arch24CaptureProvider{}
	provider := llmrec.NewTaskBudgetProvider(capture, pg)
	c := NewChatAgent(provider, "fixture", t.TempDir(), nil, 1000)
	c.SetNonStreaming(func() bool { return true })
	ctx := WithRunInfo(t.Context(), RunInfo{TaskID: task.ID, ExplorationID: task.ExplorationID})
	if _, err := c.Chat(ctx, "edge_exec", "conv-arch24-budget", "总控一轮", 1, time.Minute, false, nil); !errors.Is(err, db.ErrQuotaBudgetExceeded) {
		t.Fatalf("预算耗尽时 edge_exec chat 模型调用必须被同一账本拒绝，got %v", err)
	}
	if capture.ctx != nil {
		t.Fatal("预算拒绝时不应发出底层模型请求")
	}
	// 清掉主池占位后再跑一次，确认预扣→结算闭环。
	_, _ = pg.Exec(`UPDATE task_budget_periods SET consumed_tokens=0, reserved_tokens=0 WHERE task_id=$1`, tidStr)
	if _, err := c.Chat(ctx, "edge_exec", "conv-arch24-budget", "总控一轮", 1, time.Minute, false, nil); err != nil {
		t.Fatalf("预算充足时 edge_exec chat 应放行: %v", err)
	}
	snap, err := pg.TaskBudgetSnapshot(tidStr)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ConsumedTokens <= 0 {
		t.Fatalf("edge_exec 模型调用应记入任务预算账本: %+v", snap)
	}
}
