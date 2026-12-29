package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
)

// arch/2.4 红断言：自动切入 pianfeng 的强门槛（常规高优意图清空 + 连续多次
// 无进展 + 可用预算充足）与单任务 ≤1 次。纯 agent 工具面一律过自动门槛（B-3）。
func TestEdgeAutoEntryRequiresThreeConditionsAndSingleUse(t *testing.T) {
	s, pg := taskHallTestServer(t)
	// arch/3.2 默认 strict_manual（仅人工）；本用例钉 2.4 的三条件自动门，需显式提到 guarded_auto。
	prevTier, _, err := db.EffectiveExpansionTier(pg)
	if err != nil {
		t.Fatalf("读三档门槛: %v", err)
	}
	if _, err := db.SetExpansionTier(pg, "guarded_auto"); err != nil {
		t.Fatalf("设置 guarded_auto: %v", err)
	}
	t.Cleanup(func() { _, _ = db.SetExpansionTier(pg, prevTier) })
	task := drainTestTask(t, s, "arch24 自动切入强门槛")
	tid := task.ID
	tidStr := strconv.FormatInt(taskIDNum(t, tid), 10)
	expID := task.ExpID
	budget := int64(10000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: tidStr, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatalf("设预算: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTokenBudget(db.BudgetScopeTask, tidStr, db.BudgetPeriodPerTask) })
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+tidStr)

	seedIntent := func(summary, state string, priority, attempts int, outcomes string) {
		t.Helper()
		_, err := pg.Exec(`INSERT INTO exploration_nodes(exploration_id,kind,payload,priority,state,attempts,outcomes,completed_at)
			VALUES ($1,'intent',jsonb_build_object('summary',$2::text),$3,$4,$5,$6::jsonb,now())`,
			expID, summary, priority, state, attempts, outcomes)
		if err != nil {
			t.Fatalf("播种意图: %v", err)
		}
	}
	// 连续 3 条无进展的常规终态意图（复用 exploration_nodes.attempts/outcomes，跨 run 语义）。
	for i := 0; i < 3; i++ {
		seedIntent(fmt.Sprintf("无进展意图 %d", i), "blocked", 6, 2, `["blocked"]`)
	}

	anchorCtx := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskIDNum(t, tid)})
	activate := func(extra map[string]any) (string, bool) {
		t.Helper()
		in := map[string]any{"task_id": taskIDNum(t, tid)}
		for k, v := range extra {
			in[k] = v
		}
		b, _ := json.Marshal(in)
		r, err := s.toolEdgeActivate().Call(anchorCtx, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.Flatten(), !r.IsError
	}
	// B-3：模型自报 auto=false/true 一律拒绝；无 RunInfo 上下文也 fail-closed。
	for _, autoVal := range []bool{false, true} {
		if out, ok := activate(map[string]any{"auto": autoVal}); ok {
			t.Fatalf("edge_activate 不得接受模型自报 auto=%v: %s", autoVal, out)
		}
	}
	if r, err := s.toolEdgeActivate().Call(context.Background(), []byte(`{"task_id":`+strconv.FormatInt(taskIDNum(t, tid), 10)+`}`), nil); err != nil || !r.IsError {
		t.Fatalf("缺少运行上下文的 edge_activate 必须 fail-closed: err=%v result=%v", err, r)
	}
	// 条件①不满足：仍有常规高优意图在途 ⇒ 自动切入必须被拒。
	seedIntent("常规高优在途", "open", 9, 0, `[]`)
	if out, ok := activate(nil); ok {
		t.Fatalf("常规高优意图未清空时自动切入必须被拒，实际放行: %s", out)
	}
	if _, err := pg.Exec(`DELETE FROM exploration_nodes WHERE exploration_id=$1 AND payload->>'summary'='常规高优在途'`, expID); err != nil {
		t.Fatal(err)
	}

	// 三条件满足 ⇒ 自动切入恰允许 1 次。
	out, ok := activate(nil)
	if !ok {
		t.Fatalf("三条件满足时自动切入应放行: %s", out)
	}
	if out2, ok2 := activate(nil); ok2 {
		t.Fatalf("单任务自动切入必须 ≤1 次，实际重复放行: %s", out2)
	}
}

func taskIDNum(t *testing.T, id string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// arch/2.4 红断言：edge 宿主侧同样挂两层 LoopGuard，重复同签名下发达阈值后
// 熔断并将 halt 状态持久化进 scheduler_state（保留 edge 七类 stop_reason）。
func TestEdgeHostLoopGuardHaltsAndPersists(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "arch24 宿主 loopguard")
	tid := taskIDNum(t, task.ID)
	tidStr := task.ID
	if err := pg.SetTaskEdgeMode(tid, true, "reverse-negative"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.StartEdgeRun(tid, "reverse-negative"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeBreakerKey(tid))
		_, _ = pg.Exec(`DELETE FROM edge_runs WHERE task_id=$1`, tid)
		_, _ = pg.Exec(`DELETE FROM edge_cells WHERE task_id=$1`, tid)
	})
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeBreakerKey(tid))

	in := `{"task_id":` + tidStr + `,"cell_id":"lg:1","summary":"重复同签名假设",` +
		`"observation_basis":"既有观察事实","predicted_vulnclass":"info_disclosure",` +
		`"prediction":"可观察到 X","falsifier":"看不到 X 即证伪"}`
	// 第 1 次下发新建意图 ⇒ ResetOnProgress 清零；其后同签名重复提交
	// 第 2 次软警告、第 3 次硬拦（与 agent.LoopGuard 两层口径一致）。
	for i := 0; i < 4; i++ {
		r, err := s.toolEdgeDispatch().Call(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskIDNum(t, tidStr)}), json.RawMessage(in), nil)
		if err != nil {
			t.Fatal(err)
		}
		if i == 3 && !strings.Contains(r.Flatten(), "loopguard") {
			t.Fatalf("第 3 次同签名重投应被两层 LoopGuard 拦下并提示 loopguard，实际: %s", r.Flatten())
		}
	}
	raw, _, err := pg.GetSetting(edgeBreakerKey(tid))
	if err != nil || !strings.Contains(raw, `"loopguard_halted":true`) {
		t.Fatalf("LoopGuard 熔断状态必须持久化进 scheduler_state，got %q err=%v", raw, err)
	}
	run, err := pg.OpenEdgeRun(tid)
	if err != nil {
		t.Fatal(err)
	}
	if run != nil && !strings.Contains(string(run.StopDetail), "loopguard") {
		t.Fatalf("stop_detail 必须记录 loopguard 附加分类，got %s", run.StopDetail)
	}
}

// arch/2.4 红断言：任务预算耗尽时 fireEdgeWake 不得继续唤醒 edge_exec 烧 token，
// 而是按主 Loop 同一 ReserveTaskBudget 账本题外终止（七类 stop_reason 内）。
func TestEdgeWakeConcludesOnExhaustedBudget(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "arch24 预算耗尽唤醒")
	tid := taskIDNum(t, task.ID)
	tidStr := task.ID
	if err := pg.SetTaskEdgeMode(tid, true, "reverse-negative"); err != nil {
		t.Fatal(err)
	}
	runID, err := pg.StartEdgeRun(tid, "reverse-negative")
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.UpsertEdgeCell(tid, "budget:1", "reverse-negative", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: tidStr, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = pg.DeleteTokenBudget(db.BudgetScopeTask, tidStr, db.BudgetPeriodPerTask)
		_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeWakeKey(tid))
		_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeBreakerKey(tid))
		_, _ = pg.Exec(`DELETE FROM edge_runs WHERE id=$1`, runID)
		_, _ = pg.Exec(`DELETE FROM edge_cells WHERE task_id=$1`, tid)
	})
	rid, err := pg.ReserveTaskBudget(tidStr, 900, db.QuotaPurposeExecution)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SettleTaskBudget(rid, 900); err != nil {
		t.Fatal(err)
	}
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeWakeKey(tid))

	sc := newScheduler(s)
	sc.now = func() time.Time { return time.Unix(1797900000, 0) }
	before := schedCounters.wakeFired.Load()
	sc.fireEdgeWake()
	if got := schedCounters.wakeFired.Load(); got != before {
		t.Fatalf("预算耗尽时不得唤醒 edge_exec: wakeFired %d → %d", before, got)
	}
	run, err := pg.OpenEdgeRun(tid)
	if err != nil {
		t.Fatal(err)
	}
	if run != nil {
		t.Fatalf("预算耗尽应终止 open edge run，实际仍开放: %+v", run)
	}
	var stop string
	if err := pg.QueryRow(`SELECT stop_reason FROM edge_runs WHERE id=$1`, runID).Scan(&stop); err != nil {
		t.Fatal(err)
	}
	if stop != db.StopReasonOperatorGuard {
		t.Fatalf("预算耗尽 stop_reason=%q，期望 %q", stop, db.StopReasonOperatorGuard)
	}
}

// arch/2.4 红断言：edge 产出证据与主 Loop 同格式（evidence.Store.Record/Bind）
// 且归属绑定一致，edge_conclude 的 stop_detail 携带该口径。
func TestEdgeConcludeCarriesEvidenceStoreFormat(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "arch24 证据格式")
	tid := taskIDNum(t, task.ID)
	tidStr := task.ID
	if err := pg.SetTaskEdgeMode(tid, true, "reverse-negative"); err != nil {
		t.Fatal(err)
	}
	runID, err := pg.StartEdgeRun(tid, "reverse-negative")
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.UpsertEdgeCell(tid, "ev:1", "reverse-negative", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := pg.FoldEdgeCell(tid, "ev:1", db.EdgeCellConfirmed); err != nil {
		t.Fatal(err)
	}
	store := evidence.New(pg, nil, t.TempDir())
	rec, err := store.Record(context.Background(), db.RecordFindingInput{
		TaskID: tid, ExplorationID: task.ExpID, Summary: "偏锋证据", Severity: "low",
		VulnClass: "info_disclosure", Name: "edge-finding", Evidence: "https://example.com/a",
		Worker: "worker",
	}, nil)
	if err != nil {
		t.Fatalf("evidence.Store.Record: %v", err)
	}
	if _, err := store.Bind(context.Background(), rec.FindingID, nil); err != nil {
		t.Fatalf("evidence.Store.Bind: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM edge_runs WHERE id=$1`, runID)
		_, _ = pg.Exec(`DELETE FROM edge_cells WHERE task_id=$1`, tid)
	})
	in := `{"task_id":` + tidStr + `,"summary":"判据成立收尾"}`
	r, err := s.toolEdgeConclude().Call(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskIDNum(t, tidStr)}), json.RawMessage(in), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.IsError {
		t.Fatalf("edge_conclude 失败: %s", r.Flatten())
	}
	var detail []byte
	if err := pg.QueryRow(`SELECT stop_detail FROM edge_runs WHERE id=$1`, runID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(detail, &parsed); err != nil {
		t.Fatalf("解析 stop_detail: %v", err)
	}
	if parsed["evidence_format"] != "evidence_store" || parsed["evidence_total"] != float64(1) {
		t.Fatalf("edge 收尾必须记录与主 Loop 一致的 evidence.Store 证据格式口径，got %s", detail)
	}
}
