package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
)

// 任务 1.6：终态总结（J-05）在主预算耗尽时动用 10% 收尾缓冲，而不是降级为模板兜底。
func TestFinalizationSummaryUsesReservedBufferAtExhaustion(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := personalFixtureTask(t, pg, "收尾缓冲终态总结")
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	taskID := strconv.FormatInt(task.ID, 10)
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskID, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}
	// 主池用尽。
	id, err := pg.ReserveTaskBudget(taskID, 900, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := pg.SettleTaskBudget(id, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}
	if _, err := pg.ReserveTaskBudget(taskID, 50, db.QuotaPurposeExecution); err == nil {
		t.Fatal("主池耗尽后常规预扣必须失败")
	}

	gen := func(ctx context.Context, res TaskResult, lang string) (string, error) {
		// 生产 taskHeadlineFromLLM 走同一个 finalization 上下文构造函数。
		ctx = s.finalizationHeadlineContext(ctx, res.TaskID)
		if !llmrec.IsFinalizationPurpose(ctx) || llmrec.TaskIDFrom(ctx) != taskID {
			return "", fmt.Errorf("终态总结上下文未标记收尾缓冲用途: task=%q fin=%v",
				llmrec.TaskIDFrom(ctx), llmrec.IsFinalizationPurpose(ctx))
		}
		rid, err := pg.ReserveTaskBudget(taskID, 60, db.QuotaPurposeFinalization)
		if err != nil {
			return "", fmt.Errorf("收尾缓冲不可用（将降级为模板兜底）: %w", err)
		}
		if err := pg.SettleTaskBudget(rid, 45); err != nil {
			return "", err
		}
		return fmt.Sprintf("【收尾缓冲】任务完成：目标 %d/%d，发现 %d（人工确认 %d），复测复现 %d，评级 %s。",
			res.GoalsMet, res.GoalsTotal, res.FindingsTotal, res.FindingsVerified, res.RetestReproduced, res.Grade), nil
	}
	if _, err := s.m.SetTaskStatusGuarded(taskID, "done"); err != nil {
		t.Fatalf("落终态: %v", err)
	}
	finalizeTaskSummary(pg, task.ID, gen)
	view, err := pg.GetTaskSummary(task.ID)
	if err != nil {
		t.Fatalf("读总结: %v", err)
	}
	if view.LLMRejected || !strings.Contains(view.Headline, "【收尾缓冲】") {
		t.Fatalf("终态总结不应因预算耗尽被拒/降级模板: %+v", view)
	}
	snap, err := pg.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读预算快照: %v", err)
	}
	if snap.BufferConsumedTokens != 45 {
		t.Fatalf("终态总结应记入收尾缓冲: %+v", snap)
	}
	_ = s
}

func TestFinalizationHeadlineContextCarriesTaskAndPurpose(t *testing.T) {
	ctx := (&Server{}).finalizationHeadlineContext(t.Context(), 4242)
	if got := llmrec.TaskIDFrom(ctx); got != "4242" {
		t.Fatalf("终态总结上下文任务 id = %q, want 4242", got)
	}
	if !llmrec.IsFinalizationPurpose(ctx) {
		t.Fatal("终态总结上下文必须标记收尾缓冲用途")
	}
}
