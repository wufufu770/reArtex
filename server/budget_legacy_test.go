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

// P1-12 / P1-13 旧语义开关在服务层的钉断言：显式开启后终态总结正常、
// 预警文案回归旧口径；非法值保持架构 1.6 的新语义（含 10% 收尾缓冲）。

const legacyBudgetWarnOnlyEnvKey = "ARTEX_LEGACY_BUDGET_WARN_ONLY"

func latestBudgetNotice(t *testing.T, pg *db.DB, kind string) string {
	t.Helper()
	var body string
	err := pg.QueryRow(`SELECT snapshot->>'summary' FROM notification_events
 WHERE kind=$1 ORDER BY id DESC LIMIT 1`, kind).Scan(&body)
	if err != nil {
		t.Fatalf("读预算通知事件: %v", err)
	}
	return body
}

func TestLegacyBudgetFinalizationSummaryNormalAndOldWording(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := personalFixtureTask(t, pg, "旧语义终态总结")
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	taskID := strconv.FormatInt(task.ID, 10)
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskID, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}
	id, err := pg.ReserveTaskBudget(taskID, 900, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := pg.SettleTaskBudget(id, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}

	t.Setenv(legacyBudgetWarnOnlyEnvKey, "1")
	// 与启动装配同点刷新旧语义开关快照；provider 为 nil 时也应刷新。
	installQuotaGate(nil, s.sharedQuotaGate())

	// 旧语义预警文案：全量预算口径，不提 10% 收尾缓冲与冻结。
	s.onQuotaThreshold(db.QuotaSettleInfo{TaskID: taskID, GroupID: 0, Budget: 1000, Remaining: 150}, "80")
	notice := latestBudgetNotice(t, pg, "task_budget_threshold")
	if !strings.Contains(notice, "预算预警") || strings.Contains(notice, "收尾缓冲") {
		t.Fatalf("旧语义预警文案应回到全量预算口径，got=%q", notice)
	}

	gen := func(ctx context.Context, res TaskResult, lang string) (string, error) {
		ctx = s.finalizationHeadlineContext(ctx, res.TaskID)
		if !llmrec.IsFinalizationPurpose(ctx) || llmrec.TaskIDFrom(ctx) != taskID {
			return "", fmt.Errorf("终态总结上下文未标记任务/收尾用途")
		}
		// 旧语义：token_budgets 耗尽仍放行，只记预警；不另留缓冲、不预扣。
		rid, err := pg.ReserveTaskBudget(taskID, 60, db.QuotaPurposeFinalization)
		if err != nil || rid != 0 {
			return "", fmt.Errorf("旧语义终态总结不得被预算拦截，rid=%d err=%v", rid, err)
		}
		return fmt.Sprintf("【旧语义总结】任务完成：目标 %d/%d，发现 %d（人工确认 %d），复测复现 %d，评级 %s。",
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
	if view.LLMRejected || !strings.Contains(view.Headline, "【旧语义总结】") {
		t.Fatalf("旧语义下终态总结应正常产出，不得降级模板: %+v", view)
	}
	snap, err := pg.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.BufferTokens != 0 || snap.BufferConsumedTokens != 0 {
		t.Fatalf("旧语义不应另留 10%% 终态缓冲: %+v", snap)
	}
}

func TestLegacyBudgetInvalidSwitchKeepsNewSemanticsAtServer(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := personalFixtureTask(t, pg, "非法开关回新语义")
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	taskID := strconv.FormatInt(task.ID, 10)
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskID, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}
	id, err := pg.ReserveTaskBudget(taskID, 900, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatalf("主池预扣: %v", err)
	}
	if err := pg.SettleTaskBudget(id, 900); err != nil {
		t.Fatalf("主池结算: %v", err)
	}

	t.Setenv(legacyBudgetWarnOnlyEnvKey, "yes")
	installQuotaGate(nil, s.sharedQuotaGate())

	// 新语义预警文案仍提 10% 收尾缓冲与二级扩展冻结。
	s.onQuotaThreshold(db.QuotaSettleInfo{TaskID: taskID, GroupID: 0, Budget: 1000, Remaining: 150}, "freeze")
	notice := latestBudgetNotice(t, pg, "task_budget_threshold")
	if !strings.Contains(notice, "收尾缓冲") || !strings.Contains(notice, "冻结") {
		t.Fatalf("非法开关值必须保持新语义预警文案，got=%q", notice)
	}
	if _, err := pg.ReserveTaskBudget(taskID, 50, db.QuotaPurposeExecution); err == nil {
		t.Fatal("非法开关值下主池耗尽必须硬拦截")
	}
	finID, err := pg.ReserveTaskBudget(taskID, 60, db.QuotaPurposeFinalization)
	if err != nil {
		t.Fatalf("新语义收尾缓冲应可用: %v", err)
	}
	if err := pg.SettleTaskBudget(finID, 45); err != nil {
		t.Fatalf("收尾结算: %v", err)
	}
	snap, err := pg.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.BufferConsumedTokens != 45 {
		t.Fatalf("新语义终态总结应记入收尾缓冲: %+v", snap)
	}
}
