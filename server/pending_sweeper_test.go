package server

// PENDING-REAP-1 的服务层验收用例。钉住：
//   - 生命周期与 nil 安全（无库 / nil ctx 立即返回，ctx 取消即退出）；
//   - 单轮只翻过期行，恰一条 system/timeout 审计，第二轮不重复；
//   - **活等待不被杀**：真实 HandleAsk 挂起长超时 → 跑一轮清扫 → 行仍 pending →
//     Decide 解阻塞且返回 true；
//   - 任务在册时按 task 聚合一条 INTERCEPT_EXPIRED 活动；任务不在册只留审计；
//   - 启动首轮回收上一进程 owner 的过期行（不等 30s ticker）。
//
// ⚠️ 走真实 PG（TestMain 的派生库 artex_test_server），绝不碰现役库。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

// pendingSweepInsert 直接造一行待审审批（显式 owner/心跳/创建时间），用例结束删除。
func pendingSweepInsert(t *testing.T, pg *db.DB, taskID any, owner any, heartbeat any, createdAt time.Time, tool string) int64 {
	t.Helper()
	var id int64
	if err := pg.QueryRow(`INSERT INTO intercept_pending(task_id, agent_name, tool_name, tool_input, reason, status, created_at, owner, heartbeat_at, audit)
VALUES ($1,'worker',$2,'{}'::jsonb,'需人工确认','pending',$3,$4,$5,'{"initial_action":"ask","execution_status":"not_started"}'::jsonb) RETURNING id`,
		taskID, tool, createdAt, owner, heartbeat).Scan(&id); err != nil {
		t.Fatalf("造 intercept_pending fixture: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	return id
}

func pendingSweepStatus(t *testing.T, pg *db.DB, id int64) (status, kind string) {
	t.Helper()
	if err := pg.QueryRow(`SELECT status, COALESCE(decision_kind,'') FROM intercept_pending WHERE id=$1`, id).Scan(&status, &kind); err != nil {
		t.Fatalf("读审批行 %d: %v", id, err)
	}
	return status, kind
}

// pendingSweepAuditCount 数某条审批的回收审计（system / intercept_decide / timeout）。
func pendingSweepAuditCount(t *testing.T, pg *db.DB, id int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT COUNT(*) FROM audit_events
WHERE actor='system' AND tool_name='intercept_decide' AND action='timeout'
  AND (payload::jsonb)->>'pending_id'=$1`, fmt.Sprint(id)).Scan(&n); err != nil {
		t.Fatalf("数回收审计: %v", err)
	}
	return n
}

// pendingSweepWaitPending 轮询等 HandleAsk 把 pending 行写进库，返回 id。
func pendingSweepWaitPending(t *testing.T, pg *db.DB, tool string) int64 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var id int64
		err := pg.QueryRow(`SELECT id FROM intercept_pending WHERE tool_name=$1 AND status='pending' ORDER BY id DESC LIMIT 1`, tool).Scan(&id)
		if err == nil {
			return id
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等 pending 行落库超时（tool=%s）", tool)
	return 0
}

func TestPendingSweeperNilSafety(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Server{}).RunPendingSweeper(ctx)
		(&Server{m: &Manager{}}).RunPendingSweeper(ctx)
		(&Server{}).RunPendingSweeper(nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("数据库未装配或 ctx 为空时回收扫描应立即返回（不得忙等）")
	}
	// 单轮扫描对未装配的库 / nil ctx 是空操作，不 panic。
	(&Server{}).sweepStalePendingIntercepts(ctx)
	(&Server{m: &Manager{}}).sweepStalePendingIntercepts(ctx)
	(&Server{}).sweepStalePendingIntercepts(nil)
}

func TestPendingSweeperStopsWithContext(t *testing.T) {
	s, _ := taskHallTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunPendingSweeper(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后回收扫描应退出")
	}
}

func TestPendingSweeperReapsOnlyStaleAndAuditsOnce(t *testing.T) {
	s, pg := taskHallTestServer(t)
	ctx := context.Background()
	stale := pendingSweepInsert(t, pg, nil, "other-instance:1:stale", time.Now().Add(-10*time.Minute), time.Now().Add(-time.Hour), "ReapStaleProbe")
	fresh := pendingSweepInsert(t, pg, nil, "other-instance:1:fresh", time.Now(), time.Now(), "ReapStaleProbe")

	s.sweepStalePendingIntercepts(ctx)

	if status, kind := pendingSweepStatus(t, pg, stale); status != "timeout" || kind != "auto" {
		t.Fatalf("过期行应翻面为 timeout/auto: %s/%s", status, kind)
	}
	if status, _ := pendingSweepStatus(t, pg, fresh); status != "pending" {
		t.Fatalf("新鲜心跳的活等待不得被碰: %s", status)
	}
	if n := pendingSweepAuditCount(t, pg, stale); n != 1 {
		t.Fatalf("翻面行应恰一条审计: %d", n)
	}
	if n := pendingSweepAuditCount(t, pg, fresh); n != 0 {
		t.Fatalf("未翻面行不得有审计: %d", n)
	}
	// 第二轮不再翻、不再审计。
	s.sweepStalePendingIntercepts(ctx)
	if n := pendingSweepAuditCount(t, pg, stale); n != 1 {
		t.Fatalf("重复扫描不得重复审计: %d", n)
	}
}

// TestPendingSweeperLeavesLiveWaitAlone 是「绝不误杀另一实例正在等待的审批」的
// 直接验收：真实 HandleAsk 挂起长超时（本进程 owner），清扫一轮后行仍 pending，
// Decide 仍能解阻塞并返回 true。
func TestPendingSweeperLeavesLiveWaitAlone(t *testing.T) {
	s, pg := taskHallTestServer(t)
	tool := fmt.Sprintf("ReapLiveProbe-%d", time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	decided := make(chan bool, 1)
	go func() {
		decided <- s.m.interceptor.HandleAsk(ctx, 0, intercept.Decision{
			Action: "ask", Message: "活等待探针", TimeoutEnabled: true, TimeoutSeconds: 3600, TimeoutAction: "deny",
		}, tool, []byte(`{"command":"pwd"}`))
	}()
	pendingID := pendingSweepWaitPending(t, pg, tool)
	var owner string
	if err := pg.QueryRow(`SELECT owner FROM intercept_pending WHERE id=$1`, pendingID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != db.PendingOwner() {
		t.Fatalf("HandleAsk 的行应记本进程 owner: %q != %q", owner, db.PendingOwner())
	}

	s.sweepStalePendingIntercepts(context.Background())

	if status, _ := pendingSweepStatus(t, pg, pendingID); status != "pending" {
		t.Fatalf("活等待被误杀: status=%s", status)
	}
	if err := s.m.interceptor.Decide(pendingID, true); err != nil {
		t.Fatalf("清扫后人工裁决应仍成功: %v", err)
	}
	select {
	case allowed := <-decided:
		if !allowed {
			t.Fatal("Decide(true) 后 HandleAsk 应回 true")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Decide 后 HandleAsk 应返回")
	}
}

func TestPendingSweeperAggregatesTaskActivityAndAuditsOrphans(t *testing.T) {
	s, pg := taskHallTestServer(t)
	ctx := context.Background()
	task, err := s.m.CreateTask("REAP 回收活动聚合任务", "验证回收播报", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskRowID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM activity WHERE exploration_id=$1`, task.ExpID)
		_, _ = pg.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, task.ID)
		_ = pg.DeleteTask(taskRowID)
	})

	a := pendingSweepInsert(t, pg, task.ID, "other-instance:2:x", time.Now().Add(-time.Hour), time.Now().Add(-time.Hour), "ReapTaskProbe")
	b := pendingSweepInsert(t, pg, task.ID, "other-instance:2:x", time.Now().Add(-time.Hour), time.Now().Add(-time.Hour), "ReapTaskProbe")
	orphanRef := fmt.Sprintf("99%d", time.Now().UnixNano()%100000000)
	orphan := pendingSweepInsert(t, pg, orphanRef, "other-instance:2:x", time.Now(), time.Now(), "ReapTaskProbe")

	s.sweepStalePendingIntercepts(ctx)

	for _, id := range []int64{a, b, orphan} {
		if status, _ := pendingSweepStatus(t, pg, id); status != "timeout" {
			t.Fatalf("行 %d 应被回收: %s", id, status)
		}
	}
	// 同一任务的两行聚合成一条活动。
	var activityCount int
	if err := pg.QueryRow(`SELECT COUNT(*) FROM activity WHERE exploration_id=$1 AND summary LIKE '%INTERCEPT_EXPIRED%'`, task.ExpID).Scan(&activityCount); err != nil {
		t.Fatal(err)
	}
	if activityCount != 1 {
		t.Fatalf("同任务应聚合一条回收活动，实际 %d", activityCount)
	}
	var summary string
	if err := pg.QueryRow(`SELECT summary FROM activity WHERE exploration_id=$1 AND summary LIKE '%INTERCEPT_EXPIRED%' LIMIT 1`, task.ExpID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	lo, hi := a, b
	if lo > hi {
		lo, hi = hi, lo
	}
	for _, want := range []string{
		fmt.Sprintf("#%d、#%d", lo, hi),
		"无等待者",
		"未执行",
		"不是人工拒绝",
		"重新发起",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("回收播报应含 %q: %q", want, summary)
		}
	}
	// 任务不在册：只留审计，不播报。
	if n := pendingSweepAuditCount(t, pg, orphan); n != 1 {
		t.Fatalf("不在册任务的行也应留审计: %d", n)
	}
	var orphanActivity int
	// 精确界定审批号「#<id> 」，避免 #78 子串误命中 #780 等其它用例记录。
	if err := pg.QueryRow(`SELECT COUNT(*) FROM activity WHERE summary LIKE '%'||$1||'%'`, fmt.Sprintf("#%d ", orphan)).Scan(&orphanActivity); err != nil {
		t.Fatal(err)
	}
	if orphanActivity != 0 {
		t.Fatalf("任务不在册不得播报: %d", orphanActivity)
	}
}

// TestPendingSweeperStartupRoundReapsPreviousProcessRows 钉启动首轮：上一进程
// 留下的 owner 心跳已过期，RunPendingSweeper 起来后的首轮（不等 30s ticker）
// 就把它回收。
func TestPendingSweeperStartupRoundReapsPreviousProcessRows(t *testing.T) {
	s, pg := taskHallTestServer(t)
	id := pendingSweepInsert(t, pg, nil, "previous-process:4242:0123456789abcdef", time.Now().Add(-6*time.Minute), time.Now().Add(-2*time.Hour), "ReapPrevProbe")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunPendingSweeper(ctx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if status, _ := pendingSweepStatus(t, pg, id); status == "timeout" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后回收扫描应退出")
	}
	if status, kind := pendingSweepStatus(t, pg, id); status != "timeout" || kind != "auto" {
		t.Fatalf("启动首轮应回收上一进程的过期行: %s/%s", status, kind)
	}
}
