package server

// 删除审批过期面的验收用例（AUTO-46）。钉住的是承诺：
//   - 过期单批准不成立（409），并被原子翻成 expired；
//   - 无人操作的过期 pending 被扫描翻面，并通知 Agent 与 UI（会话镜像 + 审计链）；
//   - 过期与拒绝是两件事：事件类型与措辞分开（DELETE_EXPIRED vs DELETE_DENIED）；
//   - 重复扫描/重复批准不重复通知（只有翻面成功的那一次播报）；
//   - 数据库未装配时扫描器不 panic、不忙等。
//
// ⚠️ 走真实 PG 台账与真实路由表（s.Handler()）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// sweeperFixture 起一个真实 Server + 一条真实任务（会话镜像可播报），返回
// server、库句柄、任务行 id（bigint）与任务对象。
func sweeperFixture(t *testing.T) (*Server, *db.DB, int64, *Task) {
	t.Helper()
	delApprovalResetSoDSlot(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable — skipping delete approval sweeper test")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	task, err := m.CreateTask("AUTO-46 过期面验收任务", "过期单不可批准 + 定时扫描", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatalf("任务 id 应是十进制串: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM delete_approvals WHERE task_id=$1`, taskID)
		_, _ = m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)
	})
	return s, m.pg, taskID, task
}

// newSweepApproval 建一条审批（expiresIn<=0 表示建出来即已过期）。
func newSweepApproval(t *testing.T, pg *db.DB, taskID int64, path string, expiresIn time.Duration) *db.DeleteApproval {
	t.Helper()
	row, err := pg.CreateDeleteApproval(context.Background(), db.DeleteApprovalRequest{
		TaskID:     taskID,
		SessionID:  "sess-auto46",
		ToolName:   "delete_file",
		TargetRefs: []string{path},
		Payload:    json.RawMessage(`{"path":"` + path + `"}`),
		Digest:     fmt.Sprintf("digest-auto46-%s-%d", path, time.Now().UnixNano()),
		ExpiresIn:  expiresIn,
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建审批 %s: %v", path, err)
	}
	return row
}

// expiredNoticeCount 数任务会话镜像里的 DELETE_EXPIRED 播报条数。
func expiredNoticeCount(t *testing.T, pg *db.DB, expID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM activity WHERE exploration_id=$1 AND summary LIKE '%DELETE_EXPIRED%'`,
		expID).Scan(&n); err != nil {
		t.Fatalf("数 DELETE_EXPIRED 播报: %v", err)
	}
	return n
}

// TestDeleteApprovalSweeperFlipsNotifiesAndIsIdempotent 钉扫描面：过期 pending 被
// 翻面并通知（Agent 会话镜像 + UI 活动流 + 审计链），未过期单不被碰，重复扫描
// 不重复通知。
func TestDeleteApprovalSweeperFlipsNotifiesAndIsIdempotent(t *testing.T) {
	s, pg, taskID, task := sweeperFixture(t)
	ctx := context.Background()
	due := newSweepApproval(t, pg, taskID, "/tmp/auto46-due", -time.Minute)
	live := newSweepApproval(t, pg, taskID, "/tmp/auto46-live", 15*time.Minute)

	s.sweepExpiredDeleteApprovals(ctx)

	got, err := pg.DeleteApprovalByID(ctx, due.ID)
	if err != nil || got == nil || got.Status != string(db.DeleteApprovalExpired) {
		t.Fatalf("过期 pending 应被扫描翻成 expired: %v %+v", err, got)
	}
	if liveGot, lerr := pg.DeleteApprovalByID(ctx, live.ID); lerr != nil || liveGot.Status != string(db.DeleteApprovalPending) {
		t.Fatalf("未过期单不得被扫描触碰: %v %+v", lerr, liveGot)
	}
	// 通知面：会话镜像（Agent 每轮读会话历史即收到；同一活动流是 UI 面）。
	var summary string
	if err := pg.QueryRow(
		`SELECT summary FROM activity WHERE exploration_id=$1 AND summary LIKE '%DELETE_EXPIRED%' ORDER BY id DESC LIMIT 1`,
		task.ExpID).Scan(&summary); err != nil {
		t.Fatalf("扫描后应有 DELETE_EXPIRED 播报: %v", err)
	}
	for _, want := range []string{"delete_file", "/tmp/auto46-due", "无人裁决", "删除未执行"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("DELETE_EXPIRED 播报应含 %q: %q", want, summary)
		}
	}
	// 与拒绝分开：过期播报不得自称被拒绝。
	if strings.Contains(summary, "DELETE_DENIED") || strings.Contains(summary, "被操作者拒绝") {
		t.Fatalf("过期不得伪装成拒绝: %q", summary)
	}
	// 审计链留痕。
	var auditN int
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action='delete_approval.expired' AND payload LIKE '%'||$1||'%'`,
		due.ID).Scan(&auditN); err != nil || auditN != 1 {
		t.Fatalf("过期应恰落一条审计: n=%d err=%v", auditN, err)
	}
	// 幂等：再扫两轮，不重复翻面、不重复通知。
	s.sweepExpiredDeleteApprovals(ctx)
	s.sweepExpiredDeleteApprovals(ctx)
	if n := expiredNoticeCount(t, pg, task.ExpID); n != 1 {
		t.Fatalf("重复扫描不得重复通知: %d 条", n)
	}
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action='delete_approval.expired' AND payload LIKE '%'||$1||'%'`,
		due.ID).Scan(&auditN); err != nil || auditN != 1 {
		t.Fatalf("重复扫描不得重复落审计: n=%d err=%v", auditN, err)
	}
}

// TestDeleteApprovalApproveExpiredRejectedAndNotified 钉批准面：过期单批准拿 409
// （不是 200、不是 500），台账翻 expired 并通知；重复批准不重复通知；未过期单
// 照常批准。
func TestDeleteApprovalApproveExpiredRejectedAndNotified(t *testing.T) {
	s, pg, taskID, task := sweeperFixture(t)
	ctx := context.Background()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	h := s.Handler()
	due := newSweepApproval(t, pg, taskID, "/tmp/auto46-approve-due", -time.Minute)

	code, body := delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+due.ID+"/approve", nil)
	if code != 409 {
		t.Fatalf("过期单批准应 409: %d %v", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), "过期") {
		t.Fatalf("拒绝理由应是过期而不是笼统无效: %v", body)
	}
	got, err := pg.DeleteApprovalByID(ctx, due.ID)
	if err != nil || got == nil || got.Status != string(db.DeleteApprovalExpired) {
		t.Fatalf("过期单批准被拒后应翻 expired: %v %+v", err, got)
	}
	if n := expiredNoticeCount(t, pg, task.ExpID); n != 1 {
		t.Fatalf("批准路径应恰通知一次: %d 条", n)
	}
	// 再批准一次：仍是 409，且不重复通知（翻面幂等）。
	if code, _ = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+due.ID+"/approve", nil); code != 409 {
		t.Fatalf("已 expired 单再批准应 409: %d", code)
	}
	if n := expiredNoticeCount(t, pg, task.ExpID); n != 1 {
		t.Fatalf("重复批准不得重复通知: %d 条", n)
	}
	// 未过期单照常批准（既有行为不变）。
	live := newSweepApproval(t, pg, taskID, "/tmp/auto46-approve-live", 15*time.Minute)
	if code, body = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+live.ID+"/approve", nil); code != 200 {
		t.Fatalf("未过期单批准应 200: %d %v", code, body)
	}
	if got, err = pg.DeleteApprovalByID(ctx, live.ID); err != nil || got.Status != string(db.DeleteApprovalQueued) {
		t.Fatalf("未过期单应批准并入队为 queued（AUTO-49：批准 ≠ 执行）: %v %+v", err, got)
	}
}

// TestDeleteApprovalSweeperWithoutDB 钉 DB 不可用时的行为：不 panic、不忙等——
// 启动即如实记日志返回；单轮扫描对未装配的库是空操作。
func TestDeleteApprovalSweeperWithoutDB(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Server{}).RunDeleteApprovalSweeper(ctx)
		(&Server{m: &Manager{}}).RunDeleteApprovalSweeper(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("数据库未装配时扫描器应立即返回（不得忙等）")
	}
	// 单轮扫描对未装配的库是空操作，不 panic。
	(&Server{}).sweepExpiredDeleteApprovals(ctx)
	(&Server{m: &Manager{}}).sweepExpiredDeleteApprovals(ctx)
}

// TestDeleteApprovalSweeperStopsWithContext 钉生命周期：ctx 取消后循环退出。
func TestDeleteApprovalSweeperStopsWithContext(t *testing.T) {
	s, _, _, _ := sweeperFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunDeleteApprovalSweeper(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后扫描器应退出")
	}
}
