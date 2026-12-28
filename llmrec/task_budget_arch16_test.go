package llmrec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// 任务 1.6 钉断言：任务级预扣接进 llmrec provider 链，收尾缓冲保障终态总结。
func TestTaskBudgetProviderFinalizationUsesBufferWhenExhausted(t *testing.T) {
	d := quotaTestDB(t)
	task, err := d.CreateTask("收尾缓冲测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	defer func() { _ = d.DeleteTask(task.ID) }()
	taskID := fmt.Sprintf("%d", task.ID)
	budget := int64(1000)
	if err := d.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskID, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}

	// 主池 900 用尽（模拟该任务此前全部常规模型消耗）。
	mainID, err := d.ReserveTaskBudget(taskID, 900, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := d.SettleTaskBudget(mainID, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}

	p := NewTaskBudgetProvider(completeProvider{}, d)
	ctx := WithTaskID(t.Context(), taskID)
	req := llm.CompletionRequest{MaxTokens: 100}

	_, _, _, err = p.Complete(ctx, req)
	if err == nil || !IsGroupQuotaMessage(err.Error()) {
		t.Fatalf("主池耗尽后常规调用必须被拒绝且带 GroupQuotaMarker: %v", err)
	}
	// 收尾缓冲（10%）必须仍能完成终态总结（J-05），不退化为模板兜底。
	finCtx := WithFinalizationPurpose(ctx)
	_, _, _, err = p.Complete(finCtx, req)
	if err != nil {
		t.Fatalf("预算耗尽时终态总结应动用收尾缓冲完成，got: %v", err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.BufferReservedTokens+snap.BufferConsumedTokens <= 0 {
		t.Fatalf("终态总结应记入缓冲池: %+v", snap)
	}
}

func TestFinalizationPurposeContext(t *testing.T) {
	if IsFinalizationPurpose(t.Context()) {
		t.Fatal("默认上下文不应是收尾用途")
	}
	if !IsFinalizationPurpose(WithFinalizationPurpose(t.Context())) {
		t.Fatal("WithFinalizationPurpose 必须生效")
	}
}

func TestBudgetThresholdLevelsFollowUnifiedBase(t *testing.T) {
	// 50%/80% 与冻结线统一基于「扣 10% 缓冲后的可用池」。
	lv := db.BudgetThresholdLevels(1000, 1000-900)
	joined := strings.Join(lv, ",")
	for _, want := range []string{"50", "80", "freeze"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("期望预警档 %s 出现在 %q", want, joined)
		}
	}
}
