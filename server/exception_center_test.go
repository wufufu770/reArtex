package server

// Exception Center 测试（D-12-W2，0.15.151）。卡面用例：触发接线各一例（goal
// 变更 / 探针 / 预算 / escalate）、超时默认处置（暂停类 + 收尾类）、budget 超时
// 终态=timeout、Tier3 动作仍需人工。夹具走包契约：TestMain 已备好共享派生库
// （ARTEX_PG_DSN），本文件不再重建库——schemaApplied memo 按库身份只应用一次，
// 每用例重建同名空库会让第二个用例起拿到「跳过主 schema + 表全无」的库。用例
// 隔离靠每用例自建任务（异常/用量/审计全部按 task/ExpID 分域，天然隔离）。

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// exceptionCenterFixture 是一次处置面验收的现场：真 server + 真任务（共享派生库）。
type exceptionCenterFixture struct {
	server *Server
	pg     *db.DB
	task   *Task
}

func newExceptionCenterFixture(t *testing.T, name, goal string) *exceptionCenterFixture {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	s := New(testServerCtx(t), m, t.TempDir(), t.TempDir(), t.TempDir())
	task, err := m.CreateTask(name, goal, nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	if taskID, perr := strconv.ParseInt(task.ID, 10, 64); perr == nil {
		t.Cleanup(func() { _ = m.pg.DeleteTask(taskID) })
	}
	return &exceptionCenterFixture{server: s, pg: m.pg, task: task}
}

// newTestCenter 构造直接注入依赖的 Center（不走进程单例——单例是生产装配形态，
// 测试各自持有以保证用例隔离）。
func (f *exceptionCenterFixture) newTestCenter() *ExceptionCenter {
	return NewExceptionCenter(f.server)
}

// backdate 把异常的 created_at 回拨（超时处置的确定性构造——不靠 sleep）。
func (f *exceptionCenterFixture) backdate(t *testing.T, id int64) {
	t.Helper()
	if _, err := f.pg.Exec(`UPDATE exceptions SET created_at = now() - interval '40 minutes' WHERE id=$1`, id); err != nil {
		t.Fatalf("回拨 created_at: %v", err)
	}
}

// raise 立 system 来源的异常并返回 id。
func (f *exceptionCenterFixture) raise(t *testing.T, kind string) int64 {
	t.Helper()
	id, err := f.pg.RaiseException(f.task.ExpID, kind, []byte(`{}`), "system")
	if err != nil {
		t.Fatalf("立案 %s: %v", kind, err)
	}
	return id
}

// resolveKind 把任务指定 kind 的 open 异常全部人工处置掉（制造干净现场）。
func (f *exceptionCenterFixture) resolveKind(t *testing.T, kind string) {
	t.Helper()
	open, err := f.pg.OpenByTask(f.task.ExpID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range open {
		if e.Kind != kind {
			continue
		}
		if err := f.pg.ResolveException(e.ID, "test-cleanup", "tester"); err != nil {
			t.Fatalf("清理异常 #%d: %v", e.ID, err)
		}
	}
}

// openKindsOf 返回任务当前 open 异常的 kind 集合。
func (f *exceptionCenterFixture) openKindsOf(t *testing.T) map[string]bool {
	t.Helper()
	open, err := f.pg.OpenByTask(f.task.ExpID)
	if err != nil {
		t.Fatalf("OpenByTask: %v", err)
	}
	kinds := map[string]bool{}
	for _, e := range open {
		kinds[e.Kind] = true
	}
	return kinds
}

// ── 触发接线①：goal_changed（人工改目标）────────────────────────────────────

func TestExceptionCenterGoalChangedTrigger(t *testing.T) {
	f := newExceptionCenterFixture(t, "目标变更触发", "原目标")
	c := f.newTestCenter()

	// 与 goals_api.go 接线行同款表达式（NotifyGoalEdited 之后的一行）。
	c.RaiseGoalChanged(f.task, "原目标", "新目标 A")

	if kinds := f.openKindsOf(t); !kinds[db.ExceptionGoalChanged] {
		t.Fatal("人工改目标应立案 goal_changed")
	}
	// payload 带 old→new（卡片上人要看的内容）。
	open, err := f.pg.OpenByTask(f.task.ExpID)
	if err != nil || len(open) != 1 {
		t.Fatalf("应有恰好一张 open 卡: %d err=%v", len(open), err)
	}
	var payload map[string]any
	if err := json.Unmarshal(open[0].Payload, &payload); err != nil {
		t.Fatalf("payload 应是合法 JSON: %v", err)
	}
	if payload["old_goal"] != "原目标" || payload["new_goal"] != "新目标 A" {
		t.Fatalf("payload 应带 old→new: %v", payload)
	}
	// open 去重：卡未处理时再改一次不堆卡（一张够人处理）。
	c.RaiseGoalChanged(f.task, "新目标 A", "新目标 B")
	if open, _ = f.pg.OpenByTask(f.task.ExpID); len(open) != 1 {
		t.Fatalf("open 去重失效：实际 %d 张", len(open))
	}
}

// ── 触发接线②：env_failure（探针连续失败，阈值去抖）────────────────────────

func TestExceptionCenterProbeTrigger(t *testing.T) {
	f := newExceptionCenterFixture(t, "探针触发", "环境失败信号")
	c := f.newTestCenter()

	fail := []healthProbeResult{{Probe: "worker_pool", OK: false, Detail: "池枯竭"}}
	ok := []healthProbeResult{{Probe: "worker_pool", OK: true, Detail: "正常"}}

	// 抖动（1-2 轮失败）不打扰人。
	c.OnProbeResults(fail)
	c.OnProbeResults(fail)
	if kinds := f.openKindsOf(t); kinds[db.ExceptionEnvFailure] {
		t.Fatal("连续失败未达阈值不应立案（探针抖动去抖）")
	}
	// 第三轮仍失败（≈3 分钟持续故障）→ 立案。
	c.OnProbeResults(fail)
	if kinds := f.openKindsOf(t); !kinds[db.ExceptionEnvFailure] {
		t.Fatal("连续失败达阈值应立案 env_failure")
	}
	// 去重：持续失败不堆卡。
	c.OnProbeResults(fail)
	if open, _ := f.pg.OpenByTask(f.task.ExpID); len(open) != 1 {
		t.Fatalf("open 去重失效：实际 %d 张", len(open))
	}
	// 恢复正常 → 计数清零；清卡后再单轮失败不立案（阈值复位验证）。
	c.OnProbeResults(ok)
	f.resolveKind(t, db.ExceptionEnvFailure)
	c.OnProbeResults(fail)
	if kinds := f.openKindsOf(t); kinds[db.ExceptionEnvFailure] {
		t.Fatal("恢复后计数应清零（单轮失败不立案）")
	}
}

// ── 触发接线③：budget_exhausted（llm_usage 聚合近似）────────────────────────

func TestExceptionCenterBudgetTrigger(t *testing.T) {
	f := newExceptionCenterFixture(t, "预算触发", "token 用量近似闸")
	c := f.newTestCenter()
	c.BudgetTokens = 1000

	// 未超限：不立案。
	if err := f.pg.InsertLLMUsage(&db.LLMUsage{TaskID: f.task.ID, ExplorationID: f.task.ExpID,
		Worker: "worker", Model: "m", InputTokens: 300, OutputTokens: 300, Status: "ok"}); err != nil {
		t.Fatalf("落用量: %v", err)
	}
	c.CheckBudgets()
	if kinds := f.openKindsOf(t); kinds[db.ExceptionBudgetExhausted] {
		t.Fatal("未超限不应立案")
	}
	// 超限（合计 1100 ≥ 1000）→ 立案，payload 带近似口径标注。
	if err := f.pg.InsertLLMUsage(&db.LLMUsage{TaskID: f.task.ID, ExplorationID: f.task.ExpID,
		Worker: "planner", Model: "m", InputTokens: 250, OutputTokens: 250, Status: "ok"}); err != nil {
		t.Fatalf("落用量: %v", err)
	}
	c.CheckBudgets()
	if kinds := f.openKindsOf(t); !kinds[db.ExceptionBudgetExhausted] {
		t.Fatal("超限应立案 budget_exhausted")
	}
	open, _ := f.pg.OpenByTask(f.task.ExpID)
	var payload map[string]any
	if err := json.Unmarshal(open[0].Payload, &payload); err != nil {
		t.Fatalf("payload 应是合法 JSON: %v", err)
	}
	if payload["approx"] != true || payload["source"] != "llm_usage_aggregate" {
		t.Fatalf("payload 应标明 llm_usage 近似口径: %v", payload)
	}
	// 去重。
	c.CheckBudgets()
	if open, _ = f.pg.OpenByTask(f.task.ExpID); len(open) != 1 {
		t.Fatalf("open 去重失效：实际 %d 张", len(open))
	}
	// 阈值关闭（0 且无 settings）→ 不扫不立案。
	f.resolveKind(t, db.ExceptionBudgetExhausted)
	c2 := f.newTestCenter()
	c2.CheckBudgets()
	if kinds := f.openKindsOf(t); len(kinds) != 0 {
		t.Fatalf("阈值关闭不应立案: %v", kinds)
	}
}

// ── 触发接线④：cannot_judge_safely（裁决器 escalate）────────────────────────

func TestExceptionCenterEscalateTrigger(t *testing.T) {
	f := newExceptionCenterFixture(t, "escalate 触发", "无法安全判断的升级落点")
	c := f.newTestCenter()

	// escalate 结论 → 立案（exception id 即 escalation_id 的载体）。
	a, _, _ := newTestAdjudicator(`{"action":"escalate","risk_class":"critical","scope_verified":false,"reason":"材料不足交人工"}`)
	c.AttachAdjudicator(a)
	req := AdjudicationRequest{TaskID: f.task.ID, ToolKey: "Bash", Category: "egress",
		ActionSummary: "对 example.org 发起探测"}
	if v, _ := a.Adjudicate(context.Background(), req); v.Action != "escalate" {
		t.Fatalf("假成员应回 escalate，实际 %+v", v)
	}
	if kinds := f.openKindsOf(t); !kinds[db.ExceptionCannotJudgeSafely] {
		t.Fatal("escalate 结论应立案 cannot_judge_safely")
	}
	open, _ := f.pg.OpenByTask(f.task.ExpID)
	var payload map[string]any
	if err := json.Unmarshal(open[0].Payload, &payload); err != nil {
		t.Fatalf("payload 应是合法 JSON: %v", err)
	}
	if payload["tool_key"] != "Bash" || payload["reason"] != "材料不足交人工" {
		t.Fatalf("payload 应带裁决上下文: %v", payload)
	}

	// deny 结论不立案。
	f.resolveKind(t, db.ExceptionCannotJudgeSafely)
	a2, _, _ := newTestAdjudicator(`{"action":"deny","risk_class":"high","scope_verified":false,"reason":"越界"}`)
	c.AttachAdjudicator(a2)
	if v, _ := a2.Adjudicate(context.Background(), req); v.Action != "deny" {
		t.Fatalf("假成员应回 deny，实际 %+v", v)
	}
	if kinds := f.openKindsOf(t); len(kinds) != 0 {
		t.Fatalf("deny 结论不应立案: %v", kinds)
	}

	// 任务不在册（已删除等）：降级为日志，不 panic、不立案到别处。
	a3, _, _ := newTestAdjudicator(`{"action":"escalate","risk_class":"high","scope_verified":false}`)
	c.AttachAdjudicator(a3)
	a3.Adjudicate(context.Background(), AdjudicationRequest{TaskID: "999999", ToolKey: "Bash", Category: "egress"})
	if kinds := f.openKindsOf(t); len(kinds) != 0 {
		t.Fatalf("不在册任务的 escalate 不得立案到其他任务: %v", kinds)
	}
}

// ── 超时自动恢复（AUTO-30）：五类系统异常不再停世界，逐类确定性处置 ──────────

func TestExceptionCenterSweepAutoRecoveryContinues(t *testing.T) {
	f := newExceptionCenterFixture(t, "超时自动恢复", "五类自动处置继续跑")
	c := f.newTestCenter()

	// 四个自动类各立一案（evidence_conflict 触发源未接，但处置语义已定义）。
	ids := map[string]int64{}
	for _, kind := range []string{db.ExceptionEnvFailure, db.ExceptionGoalChanged,
		db.ExceptionCannotJudgeSafely, db.ExceptionEvidenceConflict} {
		ids[kind] = f.raise(t, kind)
	}
	// 一张新卡（不回拨）：不在超时窗口内，sweep 不动它。
	freshID := f.raise(t, db.ExceptionEnvFailure)
	for _, id := range ids {
		f.backdate(t, id)
	}

	if err := c.SweepTimeouts(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	// AUTO-30：任务绝不被自动恢复暂停（卡面：其余任务继续，不再停世界等人）。
	if f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("自动恢复不得暂停任务（不再默认停世界等人）")
	}
	// 四张卡全部 resolved 且 resolution 标 auto-recovery:<action>（逐类动作钉死）。
	wantAction := map[string]string{
		db.ExceptionEnvFailure:        "auto-recovery:blocked_marker",
		db.ExceptionGoalChanged:       "auto-recovery:replan_record",
		db.ExceptionCannotJudgeSafely: "auto-recovery:deny_continue",
		db.ExceptionEvidenceConflict:  "auto-recovery:resolve_unresolved",
	}
	for kind, id := range ids {
		e, err := f.pg.ExceptionByID(id)
		if err != nil || e == nil {
			t.Fatalf("读回 %s 异常: %+v err=%v", kind, e, err)
		}
		if e.Status != db.ExceptionStatusResolved {
			t.Fatalf("%s 超时后应 resolved，实际 %q", kind, e.Status)
		}
		if !strings.Contains(e.Resolution, wantAction[kind]) {
			t.Fatalf("%s resolution 应标 %s，实际 %q", kind, wantAction[kind], e.Resolution)
		}
		if e.ResolvedBy != ExceptionCenterActor || !e.ResolvedAt.Valid {
			t.Fatalf("%s 处置三件套应落全（resolved_by=exception-center）: %+v", kind, e)
		}
	}
	// 新卡未动。
	if e, _ := f.pg.ExceptionByID(freshID); e.Status != db.ExceptionStatusOpen {
		t.Fatalf("窗口内的新卡不得被 sweep 处置，实际 %q", e.Status)
	}
	// 播报面：四类各有一条【自动恢复】活动（恢复过程可见可回放）。
	var acts int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM activity WHERE exploration_id=$1 AND summary LIKE '%【自动恢复】%'`,
		f.task.ExpID,
	).Scan(&acts); err != nil {
		t.Fatalf("活动流查询: %v", err)
	}
	if acts < 4 {
		t.Fatalf("四类自动恢复应各播报一条（≥4），实际 %d", acts)
	}
}

// ── AUTO-30 六类处置表（纯函数真值表）：唯一人工类 + 结束态逐行钉死 ──────────

func TestAutoRecoveryTable(t *testing.T) {
	// delete_action 是唯一人工类：Redirect 指向专账，异常侧永不自动处置。
	pol, ok := AutoRecoveryFor(db.ExceptionDeleteAction)
	if !ok || !pol.Human || pol.Redirect != "delete_approvals" || pol.Action != "" {
		t.Fatalf("delete_action 应是唯一人工类且转 delete_approvals: %+v ok=%v", pol, ok)
	}
	if pol.EndState != "approval_terminal" {
		t.Fatalf("delete_action 结束态应为 approval_terminal（确认/拒绝/超时）: %s", pol.EndState)
	}
	// 五类自动表逐行钉死 Action 与 EndState（卡面表格列②③）。
	want := map[string][2]string{
		db.ExceptionEnvFailure:        {"blocked_marker", "blocked"},
		db.ExceptionEvidenceConflict:  {"resolve_unresolved", "unresolved"},
		db.ExceptionBudgetExhausted:   {"settle_partial", "partial"},
		db.ExceptionGoalChanged:       {"replan_record", "replanned"},
		db.ExceptionCannotJudgeSafely: {"deny_continue", "continue"},
	}
	for kind, pair := range want {
		p, ok := AutoRecoveryFor(kind)
		if !ok || p.Human {
			t.Fatalf("%s 应是自动类（非人工）: %+v ok=%v", kind, p, ok)
		}
		if p.Action != pair[0] || p.EndState != pair[1] {
			t.Fatalf("%s 处置应为 %s/%s，实际 %s/%s", kind, pair[0], pair[1], p.Action, p.EndState)
		}
		if p.Summary == "" {
			t.Fatalf("%s 播报文本不应为空", kind)
		}
	}
	// 白名单外：表缺行＝不自动处置。
	if _, ok := AutoRecoveryFor("bogus_kind"); ok {
		t.Fatal("白名单外 kind 不应有处置策略")
	}
}

// ── delete_action（唯一人工类）：sweep 永不自动处置，终态在专账 ────────────────

func TestExceptionCenterSweepSkipsDeleteAction(t *testing.T) {
	f := newExceptionCenterFixture(t, "删除类保护", "异常与审批不混淆")
	c := f.newTestCenter()

	id := f.raise(t, db.ExceptionDeleteAction)
	f.backdate(t, id)
	if err := c.SweepTimeouts(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	e, _ := f.pg.ExceptionByID(id)
	if e == nil || e.Status != db.ExceptionStatusOpen {
		t.Fatalf("delete_action 永不自动处置（应保持 open，终态在 delete_approvals 专账），实际 %+v", e)
	}
	if f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("delete_action 不得触发任何异常侧动作（挂起该次删除由管道闸与专账承担）")
	}
	// 白名单：第六类可立案（Raise 白名单与 CHECK 同源拓宽）。
	if !db.ValidExceptionKind(db.ExceptionDeleteAction) {
		t.Fatal("delete_action 应在六类白名单内")
	}
}

// ── pending_review 永不自动处置（llm-proposal 复核是 Supervisor 的权）────────

func TestExceptionCenterSweepKeepsPendingReview(t *testing.T) {
	f := newExceptionCenterFixture(t, "pending_review 保护", "模型提议不被自动采纳或驳回")
	c := f.newTestCenter()

	id, err := f.pg.RaiseException(f.task.ExpID, db.ExceptionGoalChanged, []byte(`{}`), db.RaiseByLLMProposal)
	if err != nil {
		t.Fatalf("llm-proposal 立案: %v", err)
	}
	f.backdate(t, id)
	if err := c.SweepTimeouts(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	e, _ := f.pg.ExceptionByID(id)
	if e.Status != db.ExceptionStatusPendingReview {
		t.Fatalf("pending_review 永不自动处置，实际 %q", e.Status)
	}
	if f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("pending_review 不得触发任何处置动作（未复核不打扰也不动作）")
	}
}

// ── 超时默认处置：收尾类（budget → C-05 闸门，终态 timeout 不是 done）────────

func TestExceptionCenterSweepBudgetSettle(t *testing.T) {
	f := newExceptionCenterFixture(t, "预算超时收尾", "终态 timeout 不是 done")
	c := f.newTestCenter()

	id := f.raise(t, db.ExceptionBudgetExhausted)
	f.backdate(t, id)

	if err := c.SweepTimeouts(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	// 卡面验收口径：终态为 timeout，不是 done（自动路径只写 timeout）。
	if got := f.server.m.TaskStatus(f.task.ID); got != "timeout" {
		t.Fatalf("budget 超时收尾终态应为 timeout，实际 %q", got)
	}
	// 异常已处置 + auto-recovery:settle_partial 标记 + 审计一条（按 payload 的 exception_id 过滤）。
	e, err := f.pg.ExceptionByID(id)
	if err != nil || e == nil {
		t.Fatalf("读回异常: %+v err=%v", e, err)
	}
	if e.Status != db.ExceptionStatusResolved || !strings.Contains(e.Resolution, "auto-recovery:settle_partial") {
		t.Fatalf("处置应 resolved 且标 auto-recovery:settle_partial: %+v", e)
	}
	var n int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM audit_events
		  WHERE action='exception.resolved' AND payload::jsonb->>'exception_id'=$1`,
		strconv.FormatInt(id, 10),
	).Scan(&n); err != nil {
		t.Fatalf("审计计数: %v", err)
	}
	if n != 1 {
		t.Fatalf("自动处置应落审计恰好一条，实际 %d", n)
	}
}

// ── Tier 语义：Tier3 动作仍需人工；Tier1/2 确定性子集可自动 ─────────────────

func TestExceptionCenterTier3ActionNeedsHuman(t *testing.T) {
	f := newExceptionCenterFixture(t, "Tier 语义", "异常处理不另起权限")
	c := f.newTestCenter()

	// Tier3 动作（换目标/加预算/一次性授权）一律拒绝自动执行。
	for _, tc := range []struct{ kind, key string }{
		{db.ExceptionEnvFailure, "switch_target"},
		{db.ExceptionBudgetExhausted, "add_budget"},
		{db.ExceptionCannotJudgeSafely, "one_time_grant"},
	} {
		if err := c.ExecuteAction(f.task, tc.kind, tc.key); err == nil ||
			!strings.Contains(err.Error(), "人工") {
			t.Fatalf("Tier3 动作 %s/%s 必须拒绝自动执行并明示人工，实际 %v", tc.kind, tc.key, err)
		}
	}
	// 白名单外动作拒绝。
	if err := c.ExecuteAction(f.task, db.ExceptionEnvFailure, "nuke_everything"); err == nil {
		t.Fatal("白名单外动作必须拒绝")
	}
	// Tier1/2 确定性子集可自动：暂停走既有控制链。
	if err := c.ExecuteAction(f.task, db.ExceptionEnvFailure, "pause_task"); err != nil {
		t.Fatalf("Tier2 pause_task 应可自动执行: %v", err)
	}
	if !f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("pause_task 应走人工暂停同一条控制链把任务暂停")
	}
	// 已终态任务上的收尾动作：SetTaskStatusGuarded won=false ⇒ 显式报错不假装成功。
	if _, err := f.server.m.SetTaskStatusGuarded(f.task.ID, "timeout"); err != nil {
		t.Fatalf("预置终态: %v", err)
	}
	if err := c.ExecuteAction(f.task, db.ExceptionGoalChanged, "abandon_goal"); err == nil {
		t.Fatal("终态任务上的收尾动作应显式报错（won=false 正常竞争）")
	}
}
