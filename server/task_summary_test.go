package server

// J-05（0.15.223）任务进度/结果总结测试：
//   - 进度面全确定性：plan_nodes 计数、发现按严重度分布、委派阻塞标记、
//     G-06 预算用量（任务级预算 → TokenRatio）；
//   - 终态收口：finalizeTaskSummary 生成一次；LLM 数字不过校验 ⇒ 丢弃落模板
//     且 llm_rejected=true；数字正确 ⇒ 采纳；人工编辑后自动重算被 db 层守卫拒绝；
//   - HTTP 读/编辑面：GET 返回进度+终态结果+headline；PATCH 空文案 400、
//     正常编辑置 edited_by 并落审计。
//
// 全程零 goroutine 增量（finalize 在终态收口同步跑），生成器用 stub 注入——
// 不真调模型（生产接线 taskHeadlineFromLLM 在无 profile 时返回错误 → 模板兜底）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestTaskProgressDeterministic(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s

	task := personalFixtureTask(t, pg, "J-05 进度任务")
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })

	// Plan DAG：2 完成 + 1 pending（node_id 需真实 exploration_nodes 行，kind 走 intent）。
	var goalNode int64
	if err := pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id, kind, state, payload)
VALUES ($1,'intent','done','{}'::jsonb) RETURNING id`, task.ExplorationID).Scan(&goalNode); err != nil {
		t.Fatal(err)
	}
	var pendingNode int64
	if err := pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id, kind, state, payload)
VALUES ($1,'intent','open','{}'::jsonb) RETURNING id`, task.ExplorationID).Scan(&pendingNode); err != nil {
		t.Fatal(err)
	}
	var doneNode2 int64
	if err := pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id, kind, state, payload)
VALUES ($1,'intent','done','{}'::jsonb) RETURNING id`, task.ExplorationID).Scan(&doneNode2); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO plan_nodes(exploration_id, node_id, status) VALUES ($1,$2,'completed'),($1,$3,'completed'),($1,$4,'pending')`,
		task.ExplorationID, goalNode, doneNode2, pendingNode); err != nil {
		t.Fatal(err)
	}

	// 发现：critical confirmed + high pending。
	f1, err := pg.AddFinding(task.ID, 0, "rce", "严重发现", "critical", "拿下", "证据", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := pg.AddFinding(task.ID, 0, "sqli", "待复核发现", "high", "注入", "证据", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE findings SET status='confirmed' WHERE id=$1`, f1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM findings WHERE id IN ($1,$2)`, f1, f2)
	})

	// 预算：任务级 per_task 1000 上限 + 一条 600 token 用量。
	limit := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: strconv.FormatInt(task.ID, 10),
		Period: db.BudgetPeriodPerTask, TokenLimit: &limit, WarnRatio: 0.8,
		CreatedBy: "test",
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM token_budgets WHERE scope='task' AND task_id=$1`, strconv.FormatInt(task.ID, 10))
	})
	if err := pg.InsertLLMUsage(&db.LLMUsage{
		TaskID: strconv.FormatInt(task.ID, 10), Worker: "worker", Model: "m",
		InputTokens: 400, OutputTokens: 200, Status: "ok",
	}); err != nil {
		t.Fatal(err)
	}

	prog, err := buildTaskProgress(pg, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if prog.PlanTotal != 3 || prog.PlanCompleted != 2 {
		t.Fatalf("计划节点应 2/3: %+v", prog)
	}
	if prog.FindingsTotal != 2 || prog.FindingsConfirmed != 1 || prog.FindingsPending != 1 {
		t.Fatalf("发现计数应 total=2 confirmed=1 pending=1: %+v", prog)
	}
	if prog.FindingsBySev["critical"] != 1 || prog.FindingsBySev["high"] != 1 {
		t.Fatalf("严重度分布应 critical=1 high=1: %+v", prog.FindingsBySev)
	}
	if prog.Budget.Used != 600 || prog.Budget.Limit != 1000 {
		t.Fatalf("预算用量应 600/1000: %+v", prog.Budget)
	}
	if prog.Budget.UsedPct <= 59 || prog.Budget.UsedPct >= 61 {
		t.Fatalf("预算百分比应 60%%: %f", prog.Budget.UsedPct)
	}
	if prog.DelegationBlocked {
		t.Fatalf("无阻塞委派时不应标阻塞: %+v", prog)
	}
}

func TestTaskResultFinalizeAndRejection(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s

	task := personalFixtureTask(t, pg, "J-05 结果任务")
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM task_summaries WHERE task_id=$1`, task.ID)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
	})

	// 结果事实：1/2 目标 + 1 条 confirmed 发现 + 1 条 reproduced 复测。
	goalID, err := pg.Exploration(task.ExplorationID).AddGoal(map[string]any{"text": "拿到域控"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO exploration_nodes(exploration_id, kind, state, payload)
VALUES ($1,'goal','open','{"text":"第二目标"}'::jsonb)`, task.ExplorationID); err != nil {
		t.Fatal(err)
	}
	if err := pg.Exploration(task.ExplorationID).MarkGoalMet(goalID, goalID, "复现已录证据"); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(task.ID, 0, "rce", "结果发现", "critical", "拿下", "证据", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM finding_retests WHERE finding_id=$1`, fid)
		_, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, fid)
	})
	if _, err := pg.Exec(`UPDATE findings SET status='confirmed' WHERE id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO finding_retests(finding_id, status, verdict, snapshot)
VALUES ($1,'completed','reproduced','{}'::jsonb)`, fid); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE tasks SET status='done' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}

	// ① LLM 生成错误数字 ⇒ 丢弃 + 模板 + llm_rejected=true。
	badGen := func(_ context.Context, _ TaskResult, _ string) (string, error) {
		return "目标 0/0，发现 0，一切顺利。", nil
	}
	finalizeTaskSummary(pg, task.ID, badGen)
	sum, err := pg.GetTaskSummary(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum == nil {
		t.Fatal("终态收口应落 task_summaries 行")
	}
	if !sum.LLMRejected {
		t.Fatalf("错误数字应标 llm_rejected: %+v", sum)
	}
	if sum.EditedBy != "" {
		t.Fatalf("自动行不应有 edited_by: %+v", sum)
	}
	var res TaskResult
	if err := json.Unmarshal([]byte(sum.ResultJSON), &res); err != nil {
		t.Fatal(err)
	}
	if res.GoalsMet != 1 || res.GoalsTotal != 2 || res.FindingsVerified != 1 || res.RetestReproduced != 1 {
		t.Fatalf("结构化数字应确定性: %+v", res)
	}
	if want := "目标 1/2"; !strings.Contains(sum.Headline, want) {
		t.Fatalf("模板 headline 应含 %q: %q", want, sum.Headline)
	}

	// ② LLM 生成含全部关键数字 ⇒ 采纳，llm_rejected=false。
	goodText := "任务完成：目标 1/2，发现 1，人工确认 1，复测复现 1，评级 A。"
	goodGen := func(_ context.Context, _ TaskResult, _ string) (string, error) {
		return goodText, nil
	}
	finalizeTaskSummary(pg, task.ID, goodGen)
	sum, err = pg.GetTaskSummary(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.LLMRejected || sum.Headline != goodText {
		t.Fatalf("正确数字应被采纳: %+v", sum)
	}

	// ③ 人工编辑 ⇒ edited_by=owner；再次终态收口（含正确数字的 gen）不覆盖。
	if err := pg.SetTaskSummaryHeadline(task.ID, "人工复核过的结论：目标 1/2。", "owner"); err != nil {
		t.Fatal(err)
	}
	finalizeTaskSummary(pg, task.ID, goodGen)
	sum, err = pg.GetTaskSummary(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.EditedBy != "owner" || sum.Headline != "人工复核过的结论：目标 1/2。" {
		t.Fatalf("人工编辑必须不被自动重算覆盖: %+v", sum)
	}

	// ④ 生成器报错（如无模型形态）⇒ 模板 + llm_rejected=true（LLM 用了但没用上）。
	task2 := personalFixtureTask(t, pg, "J-05 生成失败任务")
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM task_summaries WHERE task_id=$1`, task2.ID)
		_ = pg.DeleteTask(task2.ID)
	})
	if _, err := pg.Exec(`UPDATE tasks SET status='timeout' WHERE id=$1`, task2.ID); err != nil {
		t.Fatal(err)
	}
	errGen := func(_ context.Context, _ TaskResult, _ string) (string, error) {
		return "", errors.New("无模型形态")
	}
	finalizeTaskSummary(pg, task2.ID, errGen)
	sum2, err := pg.GetTaskSummary(task2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum2 == nil || !sum2.LLMRejected || sum2.Headline == "" {
		t.Fatalf("生成失败应模板兜底且标 rejected: %+v", sum2)
	}

	// ⑤ nil 生成器（未装配模型）⇒ 模板 + llm_rejected=false。
	finalizeTaskSummary(pg, task2.ID, nil)
	sum2, err = pg.GetTaskSummary(task2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.LLMRejected {
		t.Fatalf("nil 生成器是「没用 LLM」不是「被拒」: %+v", sum2)
	}
	if want := "目标 0/0"; !strings.Contains(sum2.Headline, want) {
		t.Fatalf("零目标模板应含 %q: %q", want, sum2.Headline)
	}

	// ⑥ SetTaskStatusGuarded 收口挂钩：抢到终态的写入生成一次（gen 走生产路径的
	// stub 注入点——Manager 字段）。
	task3 := personalFixtureTask(t, pg, "J-05 收口挂钩任务")
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM task_summaries WHERE task_id=$1`, task3.ID)
		_ = pg.DeleteTask(task3.ID)
	})
	s.m.TaskHeadlineGen = func(_ context.Context, _ TaskResult, _ string) (string, error) {
		return "", errors.New("测试桩：走模板")
	}
	if won, err := s.m.SetTaskStatusGuarded(strconv.FormatInt(task3.ID, 10), "failed"); err != nil || !won {
		t.Fatalf("guarded 终态写入应成功: won=%v err=%v", won, err)
	}
	sum3, err := pg.GetTaskSummary(task3.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum3 == nil || sum3.Headline == "" {
		t.Fatalf("终态收口应自动生成总结: %+v", sum3)
	}
}

func TestTaskSummaryHTTPGetPatch(t *testing.T) {
	s, pg := taskHallTestServer(t)

	task := personalFixtureTask(t, pg, "J-05 HTTP 任务")
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM task_summaries WHERE task_id=$1`, task.ID)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
		_ = pg.DeleteTask(task.ID)
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tasks/{id}/summary", s.taskSummaryGet)
	mux.HandleFunc("PATCH /api/tasks/{id}/summary", s.taskSummaryPatch)

	// ① GET：跑动面（无 result、headline 空）。
	req := httptest.NewRequest("GET", "/api/tasks/"+strconv.FormatInt(task.ID, 10)+"/summary", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 应 200: %d %s", rec.Code, rec.Body.String())
	}
	var view taskSummaryView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Terminal || view.Result != nil || view.Progress == nil {
		t.Fatalf("跑动任务应只有进度面: %+v", view)
	}

	// ② 终态 + 自动总结后 GET 带结果面与 headline。
	if _, err := pg.Exec(`UPDATE tasks SET status='done' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	finalizeTaskSummary(pg, task.ID, nil)
	req = httptest.NewRequest("GET", "/api/tasks/"+strconv.FormatInt(task.ID, 10)+"/summary", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Terminal || view.Result == nil || view.Headline == "" {
		t.Fatalf("终态 GET 应带结果面与 headline: %+v", view)
	}

	// ③ PATCH 空文案 400。
	req = httptest.NewRequest("PATCH", "/api/tasks/"+strconv.FormatInt(task.ID, 10)+"/summary", strings.NewReader(`{"headline":"  "}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空文案应 400: %d", rec.Code)
	}

	// ④ PATCH 正常编辑：置 edited_by + 落审计。
	req = httptest.NewRequest("PATCH", "/api/tasks/"+strconv.FormatInt(task.ID, 10)+"/summary", strings.NewReader(`{"headline":"人工定稿"}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("编辑应 200: %d %s", rec.Code, rec.Body.String())
	}
	sum, err := pg.GetTaskSummary(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.EditedBy != "owner" || sum.Headline != "人工定稿" {
		t.Fatalf("编辑应置 owner 与新文案: %+v", sum)
	}
	var audits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='task_summary' AND action='task_summary_edited'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("编辑应落 1 条审计: %d %v", audits, err)
	}

	// ⑤ 404：不存在的任务。
	req = httptest.NewRequest("GET", "/api/tasks/99999999/summary", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在任务应 404: %d", rec.Code)
	}
}
