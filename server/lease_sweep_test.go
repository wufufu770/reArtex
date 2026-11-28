package server

import (
	"strings"
	"testing"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
)

// D-05（0.15.128）：调度器的过期租约回收——CAS 回 open + LEASE_EXPIRED 标注 +
// DAG 镜像回 pending（咽喉点钩子自动）+ 再次认领成功（双写保护由 CAS 兜底）。

func TestSweepExpiredLeasesReopensIntent(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	e := s.engine
	task, _ := concurrencyTestTask(t, s, pg, "租约回收")

	intentID := concurrencyTestIntent(t, task, "会被回收的意图")
	ps := pg.Plan(task.Store.ID())
	if err := ps.UpsertNode(&pgdb.PlanNode{NodeID: intentID}); err != nil {
		t.Fatalf("镜像写入: %v", err)
	}
	if !e.claimIntent(task, intentID, "work#1") {
		t.Fatal("认领应成功")
	}
	if _, err := pg.Exec(`UPDATE exploration_nodes SET lease_expires_at = now() - interval '1 minute' WHERE id=$1`, intentID); err != nil {
		t.Fatalf("拨快租约到期: %v", err)
	}

	// 回收：清调度水位（跨测试共享 settings 表，防节流误伤）+ 把 now 拨远。
	_ = pg.SetSchedState(schedKeyLeaseSweep, "0")
	sc := newScheduler(s)
	sc.now = func() time.Time { return time.Now().Add(time.Minute) }
	sc.sweepExpiredLeases()

	// ① 意图回 open。
	st, err := task.Store.IntentState(intentID)
	if err != nil || st != "open" {
		t.Fatalf("回收后应为 open: %s %v", st, err)
	}
	// ② outcomes 有 LEASE_EXPIRED 标注（outcomes 列不上 Node DTO，直查）。
	var outcomes []byte
	if err := pg.QueryRow(`SELECT COALESCE(outcomes,'[]'::jsonb) FROM exploration_nodes WHERE id=$1`, intentID).Scan(&outcomes); err != nil {
		t.Fatalf("读 outcomes: %v", err)
	}
	if !strings.Contains(string(outcomes), "LEASE_EXPIRED") {
		t.Fatalf("outcomes 应含 LEASE_EXPIRED: %s", string(outcomes))
	}
	// ③ DAG 镜像回 pending（transitionIntentState 咽喉点钩子自动完成）。
	nodes, _, _, _ := ps.LoadPlan()
	if len(nodes) != 1 || nodes[0].Status != pgdb.PlanNodePending {
		t.Fatalf("回收后镜像应为 pending: %+v", nodes)
	}

	// ④ 另一 worker 能重新认领（双写保护：旧持有者的写回会被 CAS 拒绝——
	// transitionIntentState(store, id, "running", "done") 此刻必然冲突）。
	if err := transitionIntentState(task.Store, intentID, "running", "done"); err == nil {
		t.Fatal("旧持有者以 running 期望写回应被 CAS 拒绝")
	}
	if !e.claimIntent(task, intentID, "work#2") {
		t.Fatal("回收后另一 worker 应能认领")
	}
}

// TestSweepThrottledByWatermark：30s 节流——水位未到点时第二次调用零动作。
func TestSweepThrottledByWatermark(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	task, _ := concurrencyTestTask(t, s, pg, "回收节流")

	intentID := concurrencyTestIntent(t, task, "节流意图")
	if _, err := pg.Exploration(task.Store.ID()).ClaimIntent(intentID, "work#1"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE exploration_nodes SET lease_expires_at = now() - interval '1 minute' WHERE id=$1`, intentID); err != nil {
		t.Fatal(err)
	}

	sc := newScheduler(s)
	base := time.Now()
	sc.now = func() time.Time { return base }
	_ = pg.SetSchedState(schedKeyLeaseSweep, "0") // 清跨测试水位
	sc.sweepExpiredLeases()                       // 第一轮：回收
	if st, _ := task.Store.IntentState(intentID); st != "open" {
		t.Fatalf("第一轮应回收: %s", st)
	}

	// 第二轮：水位在 30s 内（同一 now）→ 节流，什么都不发生。
	if _, err := pg.Exploration(task.Store.ID()).ClaimIntent(intentID, "work#2"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE exploration_nodes SET lease_expires_at = now() - interval '1 minute' WHERE id=$1`, intentID); err != nil {
		t.Fatal(err)
	}
	sc.sweepExpiredLeases() // 被节流
	if st, _ := task.Store.IntentState(intentID); st != "running" {
		t.Fatalf("节流窗口内不应回收: %s", st)
	}

	// 水位到点后可再回收。
	sc.now = func() time.Time { return base.Add(leaseSweepInterval + time.Second) }
	sc.sweepExpiredLeases()
	if st, _ := task.Store.IntentState(intentID); st != "open" {
		t.Fatalf("水位到点后应回收: %s", st)
	}
}
