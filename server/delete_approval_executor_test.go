package server

// 宿主回放执行器骨架的验收用例（AUTO-57 / 0.18.28）。钉住的是合同不是实现细节：
//   - invoker 未装配 ⇒ **拒绝认领**：不触库、不消耗审批、不刷通知、生产行为不变；
//   - 删除闸未装配 ⇒ 拒绝认领（没有核销凭证的消费者）；
//   - 成功判据：只有台账被闸门翻成 consumed 才算执行成功；
//   - 凭证不可用 ⇒ failed + 通知，**不执行**；
//   - 闸门第 1 段拒绝（凭证未被消耗）⇒ failed + 通知，凭证随 executing → failed
//     同语句销毁；
//   - invoker 返回后台账仍未核销 ⇒ failed + 审计 execution_unverified；
//   - 滞留：queued 到期 → expired + 通知；executing 到期 → failed + 通知；到期前不处置。
//
// invoker 接缝本身**不在本卡实现**（宿主侧不存在走统一工具安全链的单次调用入口，
// 登记为 AUTO-58）。这里的 gateInvoker / noopInvoker 是测试替身：gateInvoker 走**真实
// 闸门回放路径**（AUTO-48 两段校验 + db 原子核销），只替换「真实工具调用」那一段。
//
// ⚠️ 走真实 PG 台账与真实 Server（sweeperFixture）。

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	ap "github.com/Autumn-27/artex/internal/actionpolicy"
)

// execMasterKey 配一把主密钥（回放凭证要靠它才写得进、读得出）。
//
// ⚠️ 必须在 execFixture **之后**调用：server/manager.go 在建 Manager 时读主密钥并
// 调 pg.WithAuditKey + MigrateAuditChainToHMAC——若先设主密钥再起 Server，本用例
// 追加的审计行会变成 HMAC 行并写创世锚点，同一轮里没配密钥的用例就再也验不了整条
// 链（实测 5 条无关用例连环红）。凭证的封/解是每次调用现读 config.MasterKey()，
// 所以「先起 Server、后设密钥」两边都对，且不污染共享审计链。
func execMasterKey(t *testing.T) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master.key")
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 11)
	}
	if err := os.WriteFile(p, []byte(hex.EncodeToString(raw)), 0o600); err != nil {
		t.Fatalf("写主密钥文件: %v", err)
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}

// execFixture 起真实 Server + 真实任务，并装上真实删除闸（db 台账适配器）。
func execFixture(t *testing.T) (*Server, *db.DB, int64, *Task) {
	t.Helper()
	s, pg, taskID, task := sweeperFixture(t)
	agent.InstallActionGate(agent.ActionGateDeps{
		Store:  agent.DBDeleteApprovalStore{D: pg},
		TaskOf: func(context.Context) (int64, string) { return taskID, "sess-exec" },
	})
	t.Cleanup(agent.ResetActionGateForTest)
	return s, pg, taskID, task
}

// newExecApproval 建一条**已入队**的删除审批：目标引用与摘要都取闸核自己的口径
// （ClassifyAction 产出目标、InputDigest 算摘要），保证回放核销的全绑定能对上。
func newExecApproval(t *testing.T, pg *db.DB, taskID int64, path string, expiresIn time.Duration) *db.DeleteApproval {
	t.Helper()
	ctx := context.Background()
	raw := json.RawMessage(`{"path":"` + path + `","api_key":"RAW-EXEC-SECRET"}`)
	_, targets, err := ap.ClassifyAction(ap.ToolMeta{Name: "delete_file", Effect: ap.EffectDelete}, raw)
	if err != nil {
		t.Fatalf("分类动作: %v", err)
	}
	row, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID:     taskID,
		SessionID:  "sess-exec",
		ToolName:   "delete_file",
		TargetRefs: targets,
		Payload:    raw,
		Digest:     ap.InputDigest(raw),
		ExpiresIn:  expiresIn,
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, enq, err := pg.ApproveAndEnqueueDelete(ctx, row.ID, "operator"); err != nil || !enq {
		t.Fatalf("批准并入队: enqueued=%v err=%v", enq, err)
	}
	return row
}

// gateInvoker 是 invoker 接缝的测试替身：走真实闸门回放（两段校验 + 原子核销），
// 只把「真实工具调用」那一段省掉。denyStage1 让第 1 段（当前执行许可）拒绝——
// 此时凭证**不被消耗**。
type gateInvoker struct {
	pg         *db.DB
	denyStage1 bool
	calls      *int
}

func (g gateInvoker) InvokeDeleteApprovalReplay(ctx context.Context, row *db.DeleteApproval, raw json.RawMessage) error {
	if g.calls != nil {
		*g.calls++
	}
	gate := &ap.ActionGate{
		Scope: func(context.Context, ap.ActionEnvelope) error {
			if g.denyStage1 {
				return errors.New("当前执行许可拒绝（测试）")
			}
			return nil
		},
		Del: agent.DBDeleteApprovalStore{D: g.pg},
	}
	res, err := gate.BeforeExecute(ctx, ap.ActionEnvelope{
		TaskID:     row.TaskID,
		SessionID:  row.SessionID,
		ToolName:   row.ToolName,
		Effect:     ap.EffectDelete,
		Input:      raw,
		CallerKind: "operator",
		ApprovalID: row.ID,
		// AUTO-59（A59-2）：invoker 接缝按台账三列**先构造运行面**再发这一次回放
		// 调用——三面只能从台账行带出（生产侧由执行器从行里读出后透传，见
		// server/delete_approval_executor.go 的接线）。这里不填 ⇒ 生产适配器无可
		// 投影 ⇒ db 侧三条谓词失配 ⇒ 核销 0 行（gate_refused）。
		AgentKey:   row.AgentKey,
		IntentID:   row.IntentID,
		WorkingDir: row.WorkingDir,
	})
	if err != nil {
		return err
	}
	if res.Decision != ap.DecisionAllow {
		return fmt.Errorf("%w: %s", ErrDeleteApprovalReplayRefused, res.Reason)
	}
	return nil
}

// noopInvoker 返回成功但**没有让闸门核销**（模拟接缝实现漏了核销/旁路）——
// 执行器必须按「未核销」落 failed。
type noopInvoker struct{ calls *int }

func (n noopInvoker) InvokeDeleteApprovalReplay(context.Context, *db.DeleteApproval, json.RawMessage) error {
	if n.calls != nil {
		*n.calls++
	}
	return nil
}

// execAuditCount 数某动作的审计条数（按审批 id 过滤）。
func execAuditCount(t *testing.T, pg *db.DB, action, approvalID string) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action=$1 AND payload LIKE '%'||$2||'%'`,
		action, approvalID).Scan(&n); err != nil {
		t.Fatalf("数审计 %s: %v", action, err)
	}
	return n
}

// execNotice 取任务会话镜像里含某关键字的最新播报（没有则空串）。
func execNotice(t *testing.T, pg *db.DB, expID int64, keyword string) string {
	t.Helper()
	var summary string
	err := pg.QueryRow(
		`SELECT summary FROM activity WHERE exploration_id=$1 AND summary LIKE '%'||$2||'%' ORDER BY id DESC LIMIT 1`,
		expID, keyword).Scan(&summary)
	if err != nil {
		return ""
	}
	return summary
}

// TestExecutorRefusesClaimWithoutInvoker 钉「invoker 未装配 ⇒ 拒绝认领」：
// 不触库、不消耗审批、不刷通知、不落审计——生产行为不变。
func TestExecutorRefusesClaimWithoutInvoker(t *testing.T) {
	s, pg, taskID, task := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-no-invoker", 15*time.Minute)

	before, err := pg.DeleteApprovalByID(ctx, row.ID)
	if err != nil || before == nil || before.Status != string(db.DeleteApprovalQueued) {
		t.Fatalf("前置：应 queued: %v %+v", err, before)
	}
	ex := &DeleteApprovalExecutor{S: s} // Invoker 未装配
	if err := ex.Execute(ctx, row.ID); !errors.Is(err, ErrDeleteApprovalInvokerNotWired) {
		t.Fatalf("invoker 未装配应拒绝认领: %v", err)
	}
	after, err := pg.DeleteApprovalByID(ctx, row.ID)
	if err != nil || after == nil || after.Status != string(db.DeleteApprovalQueued) || after.ConsumedAt != nil {
		t.Fatalf("拒绝认领不得改台账: %v %+v", err, after)
	}
	for _, action := range []string{"delete_approval.execution_started", "delete_approval.execution_consumed",
		"delete_approval.execution_failed", "delete_approval.execution_unverified", "delete_approval.claim_rejected"} {
		if n := execAuditCount(t, pg, action, row.ID); n != 0 {
			t.Fatalf("拒绝认领不得落审计 %s: %d 条", action, n)
		}
	}
	for _, kw := range []string{"DELETE_EXECUTED", "DELETE_FAILED", "DELETE_EXPIRED"} {
		if got := execNotice(t, pg, task.ExpID, kw); strings.Contains(got, row.ID) {
			t.Fatalf("拒绝认领不得刷通知 %s: %q", kw, got)
		}
	}
	// 凭证仍在（未被消耗）。
	if _, err := pg.DeleteApprovalReplayCredential(ctx, row.ID); err != nil {
		t.Fatalf("拒绝认领不得消耗凭证: %v", err)
	}
}

// TestExecutorRefusesClaimWithoutGate 钉「删除闸未装配 ⇒ 拒绝认领」：没有闸就没有
// 核销凭证的消费者，回放会绕过审批面。
func TestExecutorRefusesClaimWithoutGate(t *testing.T) {
	s, pg, taskID, _ := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-no-gate", 15*time.Minute)
	agent.ResetActionGateForTest()

	calls := 0
	ex := &DeleteApprovalExecutor{S: s, Invoker: gateInvoker{pg: pg, calls: &calls}}
	if err := ex.Execute(ctx, row.ID); !errors.Is(err, ErrDeleteApprovalGateNotInstalled) {
		t.Fatalf("闸未装配应拒绝认领: %v", err)
	}
	if calls != 0 {
		t.Fatalf("拒绝认领不得调用 invoker: %d 次", calls)
	}
	got, err := pg.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(db.DeleteApprovalQueued) {
		t.Fatalf("拒绝认领不得改台账: %v %+v", err, got)
	}
}

// TestExecutorSuccessRequiresLedgerConsumed 钉落账判据：只有台账被闸门翻成 consumed
// 才算执行成功——成功落审计与通知，且凭证随核销同语句销毁。
func TestExecutorSuccessRequiresLedgerConsumed(t *testing.T) {
	s, pg, taskID, task := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-ok", 15*time.Minute)

	calls := 0
	ex := &DeleteApprovalExecutor{S: s, Invoker: gateInvoker{pg: pg, calls: &calls}}
	if err := ex.Execute(ctx, row.ID); err != nil {
		t.Fatalf("闸门核销通过应算执行成功: %v", err)
	}
	if calls != 1 {
		t.Fatalf("invoker 应恰调用一次: %d", calls)
	}
	got, err := pg.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(db.DeleteApprovalConsumed) || got.ConsumedAt == nil {
		t.Fatalf("台账应 consumed: %v %+v", err, got)
	}
	for _, action := range []string{"delete_approval.execution_started", "delete_approval.execution_consumed"} {
		if n := execAuditCount(t, pg, action, row.ID); n != 1 {
			t.Fatalf("审计 %s 应恰一条: %d", action, n)
		}
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_unverified", row.ID); n != 0 {
		t.Fatalf("成功不得落 execution_unverified: %d", n)
	}
	if summary := execNotice(t, pg, task.ExpID, "DELETE_EXECUTED"); !strings.Contains(summary, row.ID) {
		t.Fatalf("成功应播报 DELETE_EXECUTED: %q", summary)
	}
	// 凭证随核销同语句销毁。
	if _, err := pg.DeleteApprovalReplayCredential(ctx, row.ID); !errors.Is(err, db.ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("核销后凭证必须不可读: %v", err)
	}
}

// TestExecutorCredentialUnavailableFailsWithoutExecuting 钉「凭证不可用 ⇒ failed +
// 通知、不执行、不降级」：主密钥不可用时建单不写凭证行，执行器必须 fail-closed。
func TestExecutorCredentialUnavailableFailsWithoutExecuting(t *testing.T) {
	t.Setenv("ARTEX_MASTER_KEY_FILE", "") // 主密钥不可用 ⇒ 建单不写凭证行
	s, pg, taskID, task := execFixture(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-nocred", 15*time.Minute)

	calls := 0
	ex := &DeleteApprovalExecutor{S: s, Invoker: gateInvoker{pg: pg, calls: &calls}}
	err := ex.Execute(ctx, row.ID)
	if err == nil {
		t.Fatal("凭证不可用必须失败（fail-closed）")
	}
	if calls != 0 {
		t.Fatalf("凭证不可用不得调用 invoker（不执行、不降级）: %d 次", calls)
	}
	got, gerr := pg.DeleteApprovalByID(ctx, row.ID)
	if gerr != nil || got == nil || got.Status != string(db.DeleteApprovalFailed) {
		t.Fatalf("凭证不可用应落 failed: %v %+v", gerr, got)
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_unverified", row.ID); n != 1 {
		t.Fatalf("应落 execution_unverified 审计: %d", n)
	}
	if summary := execNotice(t, pg, task.ExpID, "DELETE_FAILED"); !strings.Contains(summary, row.ID) {
		t.Fatalf("失败应播报 DELETE_FAILED: %q", summary)
	}
	// 通知与审计里不得出现原始入参。
	if summary := execNotice(t, pg, task.ExpID, "DELETE_FAILED"); strings.Contains(summary, "RAW-EXEC-SECRET") {
		t.Fatalf("播报不得含原始入参: %q", summary)
	}
}

// TestExecutorGateRefusalFailsAndDestroysCredential 钉「闸门第 1 段拒绝（凭证未被
// 消耗）⇒ failed + 通知 + 凭证随 executing → failed 同语句销毁（杜绝二次使用）」。
func TestExecutorGateRefusalFailsAndDestroysCredential(t *testing.T) {
	s, pg, taskID, task := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-refused", 15*time.Minute)

	calls := 0
	ex := &DeleteApprovalExecutor{S: s, Invoker: gateInvoker{pg: pg, denyStage1: true, calls: &calls}}
	if err := ex.Execute(ctx, row.ID); err == nil {
		t.Fatal("闸门拒绝必须落失败")
	}
	if calls != 1 {
		t.Fatalf("invoker 应恰调用一次: %d", calls)
	}
	got, gerr := pg.DeleteApprovalByID(ctx, row.ID)
	if gerr != nil || got == nil || got.Status != string(db.DeleteApprovalFailed) {
		t.Fatalf("闸门拒绝应落 failed（终态不重试）: %v %+v", gerr, got)
	}
	if _, err := pg.DeleteApprovalReplayCredential(ctx, row.ID); !errors.Is(err, db.ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("failed 后凭证必须已销毁（杜绝二次使用）: %v", err)
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_unverified", row.ID); n != 1 {
		t.Fatalf("应落 execution_unverified 审计: %d", n)
	}
	if summary := execNotice(t, pg, task.ExpID, "DELETE_FAILED"); !strings.Contains(summary, row.ID) {
		t.Fatalf("失败应播报 DELETE_FAILED: %q", summary)
	}
}

// TestExecutorUnverifiedLedgerFails 钉落账判据的防旁路面：invoker 返回成功但台账
// 没被闸门翻成 consumed ⇒ 一律按「未核销」落 failed + 审计 execution_unverified。
func TestExecutorUnverifiedLedgerFails(t *testing.T) {
	s, pg, taskID, task := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-unverified", 15*time.Minute)

	calls := 0
	ex := &DeleteApprovalExecutor{S: s, Invoker: noopInvoker{calls: &calls}}
	if err := ex.Execute(ctx, row.ID); err == nil {
		t.Fatal("台账未核销必须判失败")
	}
	if calls != 1 {
		t.Fatalf("invoker 应恰调用一次: %d", calls)
	}
	got, gerr := pg.DeleteApprovalByID(ctx, row.ID)
	if gerr != nil || got == nil || got.Status != string(db.DeleteApprovalFailed) {
		t.Fatalf("未核销应落 failed: %v %+v", gerr, got)
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_unverified", row.ID); n != 1 {
		t.Fatalf("应恰落一条 execution_unverified: %d", n)
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_consumed", row.ID); n != 0 {
		t.Fatalf("未核销不得落成功审计: %d", n)
	}
	if summary := execNotice(t, pg, task.ExpID, "DELETE_FAILED"); !strings.Contains(summary, row.ID) {
		t.Fatalf("未核销应播报 DELETE_FAILED: %q", summary)
	}
}

// TestExecutorClaimRejectedLeavesLedgerUntouched 钉认领被拒（重复触发 / 非 queued /
// 过期）不是执行失败：台账不动、不通知，只留一条 claim_rejected 审计。
func TestExecutorClaimRejectedLeavesLedgerUntouched(t *testing.T) {
	s, pg, taskID, _ := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	row := newExecApproval(t, pg, taskID, "/tmp/exec-claim-reject", 15*time.Minute)

	calls := 0
	ex := &DeleteApprovalExecutor{S: s, Invoker: noopInvoker{calls: &calls}}
	// 首次：认领成功 → noop 不核销 ⇒ 台账仍 executing ⇒ 按「未核销」落 failed（返回错误）。
	if err := ex.Execute(ctx, row.ID); err == nil {
		t.Fatal("首次执行应认领成功并因未核销落 failed（必须返回错误）")
	}
	if got, gerr := pg.DeleteApprovalByID(ctx, row.ID); gerr != nil || got == nil ||
		got.Status != string(db.DeleteApprovalFailed) {
		t.Fatalf("首次执行后台账应 failed: %v %+v", gerr, got)
	}
	if calls != 1 {
		t.Fatalf("invoker 应恰调用一次: %d", calls)
	}
	// 第二次触发：单已是 failed，认领被拒——不得再调 invoker、不得改台账。
	if err := ex.Execute(ctx, row.ID); err == nil {
		t.Fatal("重复触发应被拒")
	}
	if calls != 1 {
		t.Fatalf("认领被拒不得调用 invoker: %d", calls)
	}
	got, gerr := pg.DeleteApprovalByID(ctx, row.ID)
	if gerr != nil || got == nil || got.Status != string(db.DeleteApprovalFailed) {
		t.Fatalf("重复触发不得改台账: %v %+v", gerr, got)
	}
	if n := execAuditCount(t, pg, "delete_approval.claim_rejected", row.ID); n != 1 {
		t.Fatalf("认领被拒应恰留一条审计: %d", n)
	}
}

// TestExecutorSweepStranded 钉滞留口径：queued 到期 → expired + DELETE_EXPIRED 通知；
// executing 到期 → failed + 通知；到期前一律不处置。
func TestExecutorSweepStranded(t *testing.T) {
	s, pg, taskID, task := execFixture(t)
	execMasterKey(t)
	ctx := context.Background()
	ex := &DeleteApprovalExecutor{S: s}

	queuedDue := newExecApproval(t, pg, taskID, "/tmp/exec-str-queued-due", 15*time.Minute)
	if _, err := pg.Exec(`UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, queuedDue.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	queuedLive := newExecApproval(t, pg, taskID, "/tmp/exec-str-queued-live", 15*time.Minute)
	execLive := newExecApproval(t, pg, taskID, "/tmp/exec-str-exec-live", 15*time.Minute)
	if _, err := pg.ClaimDeleteApprovalForExecution(ctx, execLive.ID); err != nil {
		t.Fatalf("认领: %v", err)
	}
	execDue := newExecApproval(t, pg, taskID, "/tmp/exec-str-exec-due", 15*time.Minute)
	if _, err := pg.ClaimDeleteApprovalForExecution(ctx, execDue.ID); err != nil {
		t.Fatalf("认领2: %v", err)
	}
	if _, err := pg.Exec(`UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, execDue.ID); err != nil {
		t.Fatalf("拨过期2: %v", err)
	}

	if err := ex.SweepStranded(ctx); err != nil {
		t.Fatalf("滞留处置: %v", err)
	}
	statusOf := func(id string) string {
		t.Helper()
		got, err := pg.DeleteApprovalByID(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("读台账 %s: %v %+v", id, err, got)
		}
		return got.Status
	}
	if statusOf(queuedDue.ID) != string(db.DeleteApprovalExpired) {
		t.Fatalf("到期 queued 应翻 expired: %s", statusOf(queuedDue.ID))
	}
	if statusOf(queuedLive.ID) != string(db.DeleteApprovalQueued) {
		t.Fatalf("未到期 queued 不得被处置: %s", statusOf(queuedLive.ID))
	}
	if statusOf(execDue.ID) != string(db.DeleteApprovalFailed) {
		t.Fatalf("到期 executing 应翻 failed: %s", statusOf(execDue.ID))
	}
	if statusOf(execLive.ID) != string(db.DeleteApprovalExecuting) {
		t.Fatalf("未到期 executing 不得被处置: %s", statusOf(execLive.ID))
	}
	if summary := execNotice(t, pg, task.ExpID, "DELETE_EXPIRED"); !strings.Contains(summary, queuedDue.ID) {
		t.Fatalf("到期 queued 应播报 DELETE_EXPIRED: %q", summary)
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_stranded_failed", execDue.ID); n != 1 {
		t.Fatalf("到期 executing 应落滞留审计: %d", n)
	}
	// 幂等：再跑一轮不重复翻面、不重复通知。
	if err := ex.SweepStranded(ctx); err != nil {
		t.Fatalf("重复滞留处置: %v", err)
	}
	if n := execAuditCount(t, pg, "delete_approval.execution_stranded_failed", execDue.ID); n != 1 {
		t.Fatalf("重复处置不得重复落审计: %d", n)
	}
}
