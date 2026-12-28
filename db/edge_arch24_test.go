package db

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// arch/2.4 钉断言：偏锋宿主预算与自动切入强门槛，全部落在主 Loop 同一账本与
// 探索图口径上；edge_cells.attempts 与 exploration_nodes.attempts 语义严格隔离。
func edgeArch24Task(t *testing.T, d *DB, budget int64) (int64, string) {
	t.Helper()
	task, err := d.CreateTask("arch24 偏锋收编", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	tidStr := fmt.Sprintf("%d", task.ID)
	if budget > 0 {
		if err := d.SetTokenBudget(TokenBudget{
			Scope: BudgetScopeTask, TaskID: tidStr, Period: BudgetPeriodPerTask,
			TokenLimit: &budget, WarnRatio: 0.8,
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTokenBudget(BudgetScopeTask, tidStr, BudgetPeriodPerTask) })
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeAutoEntryKey(task.ID))
	})
	return task.ID, tidStr
}

func TestEdgeReserveBudgetSameLedgerAndProbe(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tid, tidStr := edgeArch24Task(t, d, 1000)

	// 并发预扣受同一主池上限（扣 10% 缓冲后 900）。
	const workers = 8
	const each = int64(200)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := d.ReserveEdgeTaskBudget(tid, each, QuotaPurposeExecution)
			if err == nil {
				if id <= 0 {
					t.Errorf("配置预算后预扣必须返回 id")
				}
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, ErrTaskBudgetExceeded) {
				t.Errorf("非预期预扣错误: %v", err)
			}
		}()
	}
	wg.Wait()
	if int64(ok)*each > AvailableBudget(1000) {
		t.Fatalf("并发预扣击穿主池: ok=%d", ok)
	}
	// 清扫未结算的预扣（模拟过期回收），把主池恢复干净。
	if _, err := d.SweepExpiredTaskBudgetReservations(time.Now().Add(time.Hour), 100); err != nil {
		t.Fatal(err)
	}

	// 主池用尽 ⇒ 唤醒预扣探测必须 false，且不留悬空预留。
	rid, err := d.ReserveTaskBudget(tidStr, 900, QuotaPurposeExecution)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SettleTaskBudget(rid, 900); err != nil {
		t.Fatal(err)
	}
	allowed, err := d.ProbeEdgeTaskBudget(tid, EdgeWakeBudgetProbeTokens, QuotaPurposeExecution)
	if err != nil || allowed {
		t.Fatalf("主池耗尽时唤醒探测应拒绝: allowed=%v err=%v", allowed, err)
	}
	// 释放占位，验证探测本身不重复计费。
	if _, err := d.Exec(`DELETE FROM task_budget_reservations WHERE task_id=$1`, tidStr); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE task_budget_periods SET consumed_tokens=0, reserved_tokens=0 WHERE task_id=$1`, tidStr); err != nil {
		t.Fatal(err)
	}
	allowed, err = d.ProbeEdgeTaskBudget(tid, EdgeWakeBudgetProbeTokens, QuotaPurposeExecution)
	if err != nil || !allowed {
		t.Fatalf("有额度时唤醒探测应放行: allowed=%v err=%v", allowed, err)
	}
	snap, err := d.TaskBudgetSnapshot(tidStr)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ReservedTokens != 0 || snap.ConsumedTokens != 0 {
		t.Fatalf("探测预扣必须立即释放，不得重复计费: %+v", snap)
	}
}

func TestEdgeAutoGateThreeConditionsAndSingleClaim(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tid, _ := edgeArch24Task(t, d, 10000)
	var expID int64
	if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, tid).Scan(&expID); err != nil {
		t.Fatal(err)
	}
	seed := func(summary, state string, priority, attempts int, outcomes string) {
		t.Helper()
		_, err := d.Exec(`INSERT INTO exploration_nodes(exploration_id,kind,payload,priority,state,attempts,outcomes,completed_at)
			VALUES ($1,'intent',jsonb_build_object('summary',$2::text),$3,$4,$5,$6::jsonb,now())`,
			expID, summary, priority, state, attempts, outcomes)
		if err != nil {
			t.Fatal(err)
		}
	}
	// ② 未满足：无进展终态不足 3 条。
	cond, err := d.EvaluateEdgeAutoGate(tid)
	if err != nil || cond.Allowed() || cond.NoProgressStreak != 0 {
		t.Fatalf("初始状态不应放行: cond=%+v err=%v", cond, err)
	}
	for i := 0; i < EdgeAutoNoProgressRounds; i++ {
		seed(fmt.Sprintf("无进展 %d", i), "blocked", 6, 2, `["blocked"]`)
	}
	cond, err = d.EvaluateEdgeAutoGate(tid)
	if err != nil || !cond.Allowed() {
		t.Fatalf("三条件满足应放行: cond=%+v err=%v", cond, err)
	}
	// ① 不满足：常规高优意图在途（priority≥7 且非 edge_cell）。
	seed("常规高优", "open", EdgeAutoHighPriorityThreshold, 0, `[]`)
	cond, err = d.EvaluateEdgeAutoGate(tid)
	if err != nil || cond.RegularHighPriorityCleared || cond.Allowed() {
		t.Fatalf("高优意图在途应拒绝自动切入: cond=%+v err=%v", cond, err)
	}
	_, _ = d.Exec(`DELETE FROM exploration_nodes WHERE exploration_id=$1 AND payload->>'summary'='常规高优'`, expID)
	// 一条 state=done 的进展意图打断连续无进展计数。
	seed("已有进展", "done", 6, 1, `["done"]`)
	cond, err = d.EvaluateEdgeAutoGate(tid)
	if err != nil || cond.NoProgressStreak != 0 || cond.Allowed() {
		t.Fatalf("done 进展应打断无进展连续计数: cond=%+v err=%v", cond, err)
	}
	_, _ = d.Exec(`DELETE FROM exploration_nodes WHERE exploration_id=$1 AND payload->>'summary'='已有进展'`, expID)

	// ③ 不满足：主池剩余不足。
	tidStr := fmt.Sprintf("%d", tid)
	rid, err := d.ReserveTaskBudget(tidStr, 8800, QuotaPurposeExecution)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SettleTaskBudget(rid, 8800); err != nil {
		t.Fatal(err)
	}
	cond, err = d.EvaluateEdgeAutoGate(tid)
	if err != nil || cond.BudgetSufficient || cond.Allowed() {
		t.Fatalf("主池剩余不足应拒绝自动切入: cond=%+v err=%v", cond, err)
	}
	_, _ = d.Exec(`UPDATE task_budget_periods SET consumed_tokens=0 WHERE task_id=$1`, tidStr)

	// 单任务 ≤1 次自动切入额度，持久化在 scheduler_state。
	claimed, err := d.ClaimEdgeAutoEntry(tid)
	if err != nil || !claimed {
		t.Fatalf("首次领取自动切入额度应成功: claimed=%v err=%v", claimed, err)
	}
	used, err := d.EdgeAutoEntryUsed(tid)
	if err != nil || !used {
		t.Fatalf("额度应持久化可读: used=%v err=%v", used, err)
	}
	claimed, err = d.ClaimEdgeAutoEntry(tid)
	if err != nil || claimed {
		t.Fatalf("同任务第 2 次自动切入必须拒绝: claimed=%v err=%v", claimed, err)
	}
}

func TestEdgeEvidenceSummaryAndAttemptsSemanticsIsolation(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tid, _ := edgeArch24Task(t, d, 0)

	// edge_cells.attempts 是格点尝试数，与 exploration_nodes.attempts（意图认领计数）无关。
	if err := d.UpsertEdgeCell(tid, "ev:1", "reverse-negative", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := d.RecordEdgeDispatch(tid, "ev:1"); err != nil {
			t.Fatal(err)
		}
	}
	var cellAttempts int
	if err := d.QueryRow(`SELECT attempts FROM edge_cells WHERE task_id=$1 AND cell_id='ev:1'`, tid).Scan(&cellAttempts); err != nil || cellAttempts != 3 {
		t.Fatalf("格点尝试数应保持独立: got=%d err=%v", cellAttempts, err)
	}
	var expID int64
	if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, tid).Scan(&expID); err != nil {
		t.Fatal(err)
	}
	_, err = d.Exec(`INSERT INTO exploration_nodes(exploration_id,kind,payload,priority,state,attempts,outcomes,completed_at)
		VALUES ($1,'intent',jsonb_build_object('summary','edge 格点假设','edge_cell','ev:1'),6,'blocked',9,'["blocked"]'::jsonb,now())`, expID)
	if err != nil {
		t.Fatal(err)
	}
	// 偏锋假设意图不得计入「常规高优意图清空」或「连续无进展」。
	cond, err := d.EvaluateEdgeAutoGate(tid)
	if err != nil || !cond.RegularHighPriorityCleared || cond.NoProgressStreak != 0 {
		t.Fatalf("偏锋假设意图不应参与强门槛判定: cond=%+v err=%v", cond, err)
	}

	// 证据格式：无 finding 时 evidence_store；统一 Store 写入的合规行；
	// 绕过 Store 缺 root_cause_key 的行标成 mixed。
	sum, err := d.EdgeEvidenceSummary(tid)
	if err != nil || sum.Format != "evidence_store" || sum.Total != 0 {
		t.Fatalf("初始证据格式口径不对: %+v err=%v", sum, err)
	}
	_, err = d.Exec(`INSERT INTO findings(task_id,node_id,vulnclass,name,severity,summary,evidence,worker,root_cause_key,evidence_status)
		VALUES ($1,NULL,'info_disclosure','合规','low','统一格式','https://example.com','worker','rc-key','na')`, tid)
	if err != nil {
		t.Fatal(err)
	}
	sum, err = d.EdgeEvidenceSummary(tid)
	if err != nil || sum.Format != "evidence_store" || sum.Total != 1 || sum.WithRootCause != 1 || sum.NonConforming != 0 {
		t.Fatalf("统一 Store 格式应合规: %+v err=%v", sum, err)
	}
	_, err = d.Exec(`INSERT INTO findings(task_id,node_id,vulnclass,name,severity,summary,evidence,worker)
		VALUES ($1,NULL,'info_disclosure','绕过','low','绕过 Store','https://example.com','worker')`, tid)
	if err != nil {
		t.Fatal(err)
	}
	sum, err = d.EdgeEvidenceSummary(tid)
	if err != nil || sum.Format != "mixed" || sum.NonConforming != 1 {
		t.Fatalf("绕过 Store 的 finding 必须标 mixed: %+v err=%v", sum, err)
	}
}
