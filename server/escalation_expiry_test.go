package server

// 升级提议有效期 + 过期扫描 + 超时通知的验收用例（G5-A，0.18.78）。钉住：
//   - 新建 pending 提议带有效期（约 now()+24h），存量 NULL 行不参与过期；
//   - 扫描只标记「已过期且未通知」的 pending 行，幂等（第二轮空集、不重复通知）；
//   - 过期不改 status：提议仍 pending，人工仍可批准/驳回；
//   - 非 pending 行与 expires_at IS NULL 的存量形态行永不被选中；
//   - 扫描落审计链（task_escalation.expired）+ 播报会话镜像，措辞与「被拒绝」区分
//     且写明「提议仍待审」；任务不在册只留审计、不 panic；
//   - 数据库未装配 / ctx 为空时扫描器直接返回、不 panic、不忙等。
//
// ⚠️ 走真实 PG 台账（TestMain 的派生库 artex_test_server），绝不碰现役库。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// g5aFixture 起一个真实 Server + 一条在册任务，返回 server、库句柄、任务、
// 本用例唯一的提议标记（用于清理，不碰共享库里的其它行）。
func g5aFixture(t *testing.T) (*Server, *db.DB, *Task, string) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	task, err := s.m.CreateTask("G5-A 提议过期验收任务", "验证待审提议有效期与超时通知", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	marker := fmt.Sprintf("g5a-%d", time.Now().UnixNano())
	taskRowID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatalf("任务 id 应是十进制串: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM task_escalation_proposals WHERE proposed_by=$1`, marker)
		_, _ = pg.Exec(`DELETE FROM activity WHERE exploration_id=$1`, task.ExpID)
		_ = pg.DeleteTask(taskRowID)
	})
	return s, pg, task, marker
}

// g5aNewProposal 建一张 pending 提议并返回 id。
func g5aNewProposal(t *testing.T, pg *db.DB, taskRef, marker, title string) int64 {
	t.Helper()
	id, err := pg.CreateTaskEscalationProposal(0, "auto", taskRef, title, "g5a goal", "g5a rationale", marker,
		[]byte(`{"description":"g5a desc","goal":"g5a goal"}`))
	if err != nil {
		t.Fatalf("建提议: %v", err)
	}
	return id
}

// g5aExpireNow 把指定提议的 expires_at 拨到过去（测试内造态）。
func g5aExpireNow(t *testing.T, pg *db.DB, id int64) {
	t.Helper()
	if _, err := pg.Exec(`UPDATE task_escalation_proposals SET expires_at = now() - interval '1 minute' WHERE id=$1`, id); err != nil {
		t.Fatalf("拨 expires_at 到过去: %v", err)
	}
}

// g5aHas 判断扫描结果里是否有指定 id。
func g5aHas(rows []*db.TaskEscalationProposal, id int64) bool {
	for _, r := range rows {
		if r != nil && r.ID == id {
			return true
		}
	}
	return false
}

// TestEscalationProposalExpiryClaimIdempotentAndStillDecidable 钉核心面：
// 有效期读回约 now()+24h；未过期不被选中；过期后恰好选中一次并置
// ExpiredNotifiedAt；第二轮空集；过期后 status 仍 pending 且仍可 approved。
func TestEscalationProposalExpiryClaimIdempotentAndStillDecidable(t *testing.T) {
	_, pg, task, marker := g5aFixture(t)
	ctx := context.Background()
	before := time.Now()
	id := g5aNewProposal(t, pg, task.ID, marker, "G5-A 待审提议")
	after := time.Now()

	p, err := pg.GetTaskEscalationProposal(id)
	if err != nil || p == nil {
		t.Fatalf("读回提议: %v %+v", err, p)
	}
	if p.ExpiresAt == nil {
		t.Fatal("新建 pending 提议应带有效期（ExpiresAt 非空）")
	}
	if p.ExpiresAt.Before(before.Add(23*time.Hour)) || p.ExpiresAt.After(after.Add(25*time.Hour)) {
		t.Fatalf("ExpiresAt=%v 应约等于 now()+24h（now≈%v）", p.ExpiresAt, before)
	}
	if p.ExpiredNotifiedAt != nil {
		t.Fatalf("新建提议不应带过期通知标记: %v", p.ExpiredNotifiedAt)
	}

	// 未过期：单轮扫描返回空集、不置通知标记。
	rows, err := pg.ClaimExpiredEscalationProposals(ctx, time.Now(), escalationExpirySweepBatch)
	if err != nil {
		t.Fatalf("未过期扫描: %v", err)
	}
	if len(rows) != 0 || g5aHas(rows, id) {
		t.Fatalf("未过期的 pending 行不得被选中: %+v", rows)
	}
	if p, _ = pg.GetTaskEscalationProposal(id); p == nil || p.ExpiredNotifiedAt != nil {
		t.Fatalf("未过期行不应被置 ExpiredNotifiedAt: %+v", p)
	}

	// 拨到过去 → 恰好选中这一行并置位。
	g5aExpireNow(t, pg, id)
	rows, err = pg.ClaimExpiredEscalationProposals(ctx, time.Now(), escalationExpirySweepBatch)
	if err != nil {
		t.Fatalf("过期扫描: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("过期扫描应恰好返回本行（id=%d）: %+v", id, rows)
	}
	if rows[0].ExpiredNotifiedAt == nil {
		t.Fatal("本次标记成功的行应带 ExpiredNotifiedAt")
	}

	// 幂等：紧接着第二轮返回空集。
	if rows, err = pg.ClaimExpiredEscalationProposals(ctx, time.Now(), escalationExpirySweepBatch); err != nil {
		t.Fatalf("第二轮扫描: %v", err)
	} else if len(rows) != 0 {
		t.Fatalf("第二轮扫描应为空集（不重复通知）: %+v", rows)
	}

	// 过期不改 status：仍 pending，且仍可被人工批准。
	p, err = pg.GetTaskEscalationProposal(id)
	if err != nil || p == nil {
		t.Fatalf("过期后读回: %v %+v", err, p)
	}
	if p.Status != "pending" {
		t.Fatalf("过期只是超时通知，status 应仍为 pending: %q", p.Status)
	}
	if p.ExpiredNotifiedAt == nil {
		t.Fatal("过期后的行应保留 ExpiredNotifiedAt")
	}
	changed, err := pg.DecideTaskEscalationProposal(id, "approved", task.ID)
	if err != nil || !changed {
		t.Fatalf("过期提议仍应可裁决（approved 返回 true）: changed=%v err=%v", changed, err)
	}
}

// TestEscalationProposalExpiryIgnoresNonPendingAndNullExpiry 钉排除条件：
// 非 pending 行（先 reject 再拨过期）与 expires_at IS NULL 的存量形态行永不被选中。
func TestEscalationProposalExpiryIgnoresNonPendingAndNullExpiry(t *testing.T) {
	_, pg, task, marker := g5aFixture(t)
	ctx := context.Background()

	rejID := g5aNewProposal(t, pg, task.ID, marker, "G5-A 已驳回提议")
	if changed, err := pg.DecideTaskEscalationProposal(rejID, "rejected", ""); err != nil || !changed {
		t.Fatalf("驳回提议: changed=%v err=%v", changed, err)
	}
	g5aExpireNow(t, pg, rejID)

	// 存量形态：显式列 INSERT 不带 expires_at（NULL）。
	var legacyID int64
	if err := pg.QueryRow(`INSERT INTO task_escalation_proposals(title, goal, payload, status, proposed_by)
		VALUES ('G5-A 存量形态', 'g', '{}'::jsonb, 'pending', $1) RETURNING id`, marker).Scan(&legacyID); err != nil {
		t.Fatalf("造存量形态行: %v", err)
	}

	rows, err := pg.ClaimExpiredEscalationProposals(ctx, time.Now(), escalationExpirySweepBatch)
	if err != nil {
		t.Fatalf("扫描: %v", err)
	}
	if g5aHas(rows, rejID) {
		t.Fatalf("非 pending 行不得被选中: %+v", rows)
	}
	if g5aHas(rows, legacyID) {
		t.Fatalf("expires_at IS NULL 的存量行不得被选中: %+v", rows)
	}
	if len(rows) != 0 {
		t.Fatalf("本次不应选中任何行: %+v", rows)
	}

	// 状态与标记均未被触碰。
	if p, _ := pg.GetTaskEscalationProposal(rejID); p == nil || p.Status != "rejected" || p.ExpiredNotifiedAt != nil {
		t.Fatalf("已驳回行应保持 rejected 且未通知: %+v", p)
	}
	if p, _ := pg.GetTaskEscalationProposal(legacyID); p == nil || p.ExpiresAt != nil || p.ExpiredNotifiedAt != nil || p.Status != "pending" {
		t.Fatalf("存量行应保持 expires_at NULL / 未通知 / pending: %+v", p)
	}
}

// TestEscalationExpirySweeperNotifiesAuditsAndIsIdempotent 钉通知面：
// 单轮扫描落审计链 + 播报会话镜像（措辞写明仍待审、与拒绝区分），重复扫描
// 不重复通知；任务不在册时只留审计、不 panic。
func TestEscalationExpirySweeperNotifiesAuditsAndIsIdempotent(t *testing.T) {
	s, pg, task, marker := g5aFixture(t)
	ctx := context.Background()

	id := g5aNewProposal(t, pg, task.ID, marker, "G5-A 超时通知任务")
	g5aExpireNow(t, pg, id)

	s.sweepExpiredEscalationProposals(ctx)

	var summary string
	if err := pg.QueryRow(
		`SELECT summary FROM activity WHERE exploration_id=$1 AND summary LIKE '%TASK_ESCALATION_EXPIRED%' ORDER BY id DESC LIMIT 1`,
		task.ExpID).Scan(&summary); err != nil {
		t.Fatalf("扫描后应有 TASK_ESCALATION_EXPIRED 播报: %v", err)
	}
	for _, want := range []string{fmt.Sprintf("#%d", id), "仍待审", "重新发起提议"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("TASK_ESCALATION_EXPIRED 播报应含 %q: %q", want, summary)
		}
	}
	if strings.Contains(summary, "被操作者拒绝") {
		t.Fatalf("超时通知不得伪装成被拒绝: %q", summary)
	}
	var auditN int
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action='task_escalation.expired' AND (payload::jsonb)->>'proposal_id'=$1`,
		strconv.FormatInt(id, 10)).Scan(&auditN); err != nil || auditN != 1 {
		t.Fatalf("超时应恰落一条审计: n=%d err=%v", auditN, err)
	}
	if p, _ := pg.GetTaskEscalationProposal(id); p == nil || p.Status != "pending" {
		t.Fatalf("扫描后提议仍应 pending: %+v", p)
	}

	// 幂等：再扫两轮，不重复播报、不重复落审计。
	s.sweepExpiredEscalationProposals(ctx)
	s.sweepExpiredEscalationProposals(ctx)
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM activity WHERE exploration_id=$1 AND summary LIKE '%TASK_ESCALATION_EXPIRED%'`,
		task.ExpID).Scan(&auditN); err != nil || auditN != 1 {
		t.Fatalf("重复扫描不得重复播报: n=%d err=%v", auditN, err)
	}
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action='task_escalation.expired' AND (payload::jsonb)->>'proposal_id'=$1`,
		strconv.FormatInt(id, 10)).Scan(&auditN); err != nil || auditN != 1 {
		t.Fatalf("重复扫描不得重复落审计: n=%d err=%v", auditN, err)
	}

	// 任务不在册：只留审计、不 panic、不播报。
	orphanRef := fmt.Sprintf("g5a-no-such-task-%d", time.Now().UnixNano())
	orphanID := g5aNewProposal(t, pg, orphanRef, marker, "G5-A 不在册任务提议")
	g5aExpireNow(t, pg, orphanID)
	s.sweepExpiredEscalationProposals(ctx)
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action='task_escalation.expired' AND (payload::jsonb)->>'proposal_id'=$1`,
		strconv.FormatInt(orphanID, 10)).Scan(&auditN); err != nil || auditN != 1 {
		t.Fatalf("不在册任务也应落审计: n=%d err=%v", auditN, err)
	}
	// 用「#<id>（」精确界定提案号，避免 #78 子串误命中 #780 等其它用例记录。
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM activity WHERE summary LIKE '%'||$1||'%'`,
		fmt.Sprintf("#%d（", orphanID)).Scan(&auditN); err != nil || auditN != 0 {
		t.Fatalf("不在册任务不应有播报: n=%d err=%v", auditN, err)
	}
}

// TestEscalationExpirySweeperWithoutDB 钉 DB 未装配 / nil ctx 时的行为：
// 直接返回、不 panic、不忙等；单轮扫描对未装配的库是空操作。
func TestEscalationExpirySweeperWithoutDB(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Server{}).RunEscalationExpirySweeper(ctx)
		(&Server{m: &Manager{}}).RunEscalationExpirySweeper(ctx)
		(&Server{}).RunEscalationExpirySweeper(nil)
		(&Server{m: &Manager{}}).RunEscalationExpirySweeper(nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("数据库未装配或 ctx 为空时扫描器应立即返回（不得忙等）")
	}
	// 单轮扫描对未装配的库是空操作，不 panic。
	(&Server{}).sweepExpiredEscalationProposals(ctx)
	(&Server{m: &Manager{}}).sweepExpiredEscalationProposals(ctx)
}

// TestEscalationExpirySweeperStopsWithContext 钉生命周期：ctx 取消后循环退出。
func TestEscalationExpirySweeperStopsWithContext(t *testing.T) {
	s, _, _, _ := g5aFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunEscalationExpirySweeper(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后扫描器应退出")
	}
}
