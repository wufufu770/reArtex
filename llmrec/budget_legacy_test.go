package llmrec

import (
	"bytes"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// P1-12 / P1-13 旧语义开关在计量层的钉断言：显式开启时 token_budgets 耗尽仍放行
// 且只记预警；非法值 fail-closed 回架构 1.6 硬拦截；预警口径不报 freeze。

const legacyBudgetWarnOnlyEnvKey = "ARTEX_LEGACY_BUDGET_WARN_ONLY"

func legacyTaskBudgetFixture(t *testing.T) (string, *db.DB) {
	t.Helper()
	d := quotaTestDB(t)
	task, err := d.CreateTask("旧语义任务预算测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := fmt.Sprintf("%d", task.ID)
	budget := int64(1000)
	if err := d.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskID, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}
	// 主池 900 用尽。
	mainID, err := d.ReserveTaskBudget(taskID, 900, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := d.SettleTaskBudget(mainID, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}
	return taskID, d
}

func TestTaskBudgetProviderLegacyWarnOnlyNeverBlocks(t *testing.T) {
	taskID, d := legacyTaskBudgetFixture(t)
	p := NewTaskBudgetProvider(completeProvider{}, d)
	ctx := WithTaskID(t.Context(), taskID)
	req := llm.CompletionRequest{MaxTokens: 100}

	// 默认档位：耗尽主池后常规调用必须被硬拦截。
	if _, _, _, err := p.Complete(ctx, req); err == nil || !IsGroupQuotaMessage(err.Error()) {
		t.Fatalf("默认档位主池耗尽必须拦截，got=%v", err)
	}

	t.Setenv(legacyBudgetWarnOnlyEnvKey, "1")
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	if _, _, _, err := p.Complete(ctx, req); err != nil {
		t.Fatalf("旧语义下 token_budgets 耗尽仍应放行: %v", err)
	}
	if got := buf.String(); !strings.Contains(got, "旧语义") || !strings.Contains(got, "预警") {
		t.Fatalf("旧语义放行必须只记预警日志，got=%q", got)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 900 || snap.ReservedTokens != 0 || snap.BufferTokens != 0 {
		t.Fatalf("旧语义不应新建预扣或另留缓冲: %+v", snap)
	}
}

func TestTaskBudgetProviderLegacyInvalidEnvFailsClosed(t *testing.T) {
	taskID, d := legacyTaskBudgetFixture(t)
	t.Setenv(legacyBudgetWarnOnlyEnvKey, "yes") // 非法值：1/true 之外的宽容写法不得开启旧语义
	p := NewTaskBudgetProvider(completeProvider{}, d)
	ctx := WithTaskID(t.Context(), taskID)
	req := llm.CompletionRequest{MaxTokens: 100}

	if _, _, _, err := p.Complete(ctx, req); err == nil || !IsGroupQuotaMessage(err.Error()) {
		t.Fatalf("非法开关值必须 fail-closed 到新语义硬拦截，got=%v", err)
	}
	if _, _, _, err := p.Complete(WithFinalizationPurpose(ctx), req); err != nil {
		t.Fatalf("新语义下终态总结仍应使用收尾缓冲完成: %v", err)
	}
}

func TestQuotaGateLegacyThresholdNoFreeze(t *testing.T) {
	d := quotaTestDB(t)
	_, gid := quotaTestGroup(t, d, "旧语义阈值")
	if err := d.SetGroupQuotaBudget(gid, 1000); err != nil {
		t.Fatalf("设群组预算: %v", err)
	}
	var levels []string
	gate := NewQuotaGate(d, nil)
	gate.SetBudgetNotifier(func(_ db.QuotaSettleInfo, level string) { levels = append(levels, level) })
	gate.noteThreshold(db.QuotaSettleInfo{GroupID: gid, Budget: 1000, Remaining: 150, PeriodKey: "day"})
	// 默认新语义：可用池 900 剩 50 ⇒ 50/80/freeze。
	joined := strings.Join(levels, ",")
	for _, want := range []string{"50", "80", "freeze"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("默认档位应报 %s，got=%q", want, joined)
		}
	}

	levels = nil
	t.Setenv(legacyBudgetWarnOnlyEnvKey, "1")
	gate2 := NewQuotaGate(d, nil)
	gate2.SetBudgetNotifier(func(_ db.QuotaSettleInfo, level string) { levels = append(levels, level) })
	gate2.noteThreshold(db.QuotaSettleInfo{GroupID: gid, Budget: 1000, Remaining: 150, PeriodKey: "legacy-day"})
	joined = strings.Join(levels, ",")
	if strings.Contains(joined, "freeze") || !strings.Contains(joined, "50") || !strings.Contains(joined, "80") {
		t.Fatalf("旧语义阈值应按全量预算报 50/80 且不报 freeze，got=%q", joined)
	}
}
