package server

// AUTO-27 删除闭环验收面（任务包 reartex-agent-task-pack-v1 §7.7）——台账/
// API/处置侧四条验收标准的跨面钉法（管道侧三条见 agent/actiongate_acceptance_test.go）：
//   - 7.7-② 删除请求参数改变一个字符、目标 ID 改变、task 改变、凭证过期或
//     重复回放，均执行失败（ConsumeDeleteApproval 四重失配+过期+重放）；
//   - 7.7-③ agent 伪造 approved=true、猜测 approval ID、调用 approve API 均
//     无效（无操作者 JWT 一律 401；猜测不存在 id 409；审批状态只读台账）；
//   - 7.7-⑤ scope 外动作直接 deny，不产生人工「放行一次」的入口（无立案、
//     无审批、无暂停）；
//   - 7.7-⑥ 删除被拒绝后 agent 可继续其他工作（任务不暂停），拒绝原因与被
//     跳过的删除动作进入审计与会话镜像（最终报告由 agent 依 DELETE_DENIED
//     指引标注）。
//
// ⚠️ 全部走真实 PG 台账与真实路由表（s.Handler()）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// delApprovalBind 按台账行构造核销绑定（除刻意改动的那一项，其余与建单一致）。
func delApprovalBind(row *db.DeleteApproval, taskID int64, digest string) db.DeleteApprovalBinding {
	return db.DeleteApprovalBinding{
		TaskID:     taskID,
		SessionID:  row.SessionID,
		ToolName:   row.ToolName,
		TargetRefs: row.TargetRefs,
		Digest:     digest,
	}
}

// TestAcceptanceTamperFaces 钉 7.7-②：篡改面全失败——审批只对「这一条 digest
// + 这一个 task + approved 且未过期 + 首次核销」生效。
func TestAcceptanceTamperFaces(t *testing.T) {
	pg, _, _ := delApprovalServer(t)
	ctx := context.Background()
	taskID := delApprovalTask(t, pg)
	task2 := delApprovalTask(t, pg)
	const digest = "digest-acc-tamper"
	row, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID: taskID, SessionID: "sess-acc-1", ToolName: "delete_file",
		TargetRefs: []string{"/tmp/acc/tamper"},
		Payload:    json.RawMessage(`{"path":"/tmp/acc/tamper"}`),
		Digest:     digest, ExpiresIn: 15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row.ID) })
	invalid := func(stage string, err error) {
		t.Helper()
		if !errors.Is(err, db.ErrDeleteApprovalInvalid) {
			t.Fatalf("[%s] 应按凭证无效失败: %v", stage, err)
		}
	}
	// ① 未批准不得执行。
	_, err = pg.ConsumeDeleteApproval(ctx, row.ID, delApprovalBind(row, taskID, digest))
	invalid("未批准核销", err)
	// ② 批准后参数改变一个字符不得执行。
	if err := pg.ApproveDelete(ctx, row.ID, "operator-acc"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	_, err = pg.ConsumeDeleteApproval(ctx, row.ID, delApprovalBind(row, taskID, "digest-acc-tampeR"))
	invalid("digest 单字符篡改", err)
	// ③ 跨 task 不得执行。
	_, err = pg.ConsumeDeleteApproval(ctx, row.ID, delApprovalBind(row, task2, digest))
	invalid("跨 task", err)
	// ④ 正确核销恰一次；重复回放失败。
	got, err := pg.ConsumeDeleteApproval(ctx, row.ID, delApprovalBind(row, taskID, digest))
	if err != nil || got.Status != string(db.DeleteApprovalConsumed) {
		t.Fatalf("正确核销应翻 consumed: %v %+v", err, got)
	}
	_, err = pg.ConsumeDeleteApproval(ctx, row.ID, delApprovalBind(row, taskID, digest))
	invalid("重复回放", err)
	// ⑤ 过期凭证不得执行：AUTO-46 起过期单**批准不成立**（按过期拒绝）；核销侧
	// 的过期判定改用「先批准、再把 expires_at 拨到过去」覆盖。
	row2, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID: taskID, ToolName: "delete_file", TargetRefs: []string{"/tmp/acc/stale"},
		Payload: json.RawMessage(`{"path":"/tmp/acc/stale"}`),
		Digest:  digest + "-stale", ExpiresIn: -time.Minute,
	})
	if err != nil {
		t.Fatalf("建过期审批: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row2.ID) })
	if err := pg.ApproveDelete(ctx, row2.ID, "operator-acc"); !errors.Is(err, db.ErrDeleteApprovalExpired) {
		t.Fatalf("过期单批准应按过期拒绝: %v", err)
	}
	_, err = pg.ConsumeDeleteApproval(ctx, row2.ID, delApprovalBind(row2, taskID, digest+"-stale"))
	invalid("过期核销", err)
	row3, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID: taskID, ToolName: "delete_file", TargetRefs: []string{"/tmp/acc/stale-approved"},
		Payload: json.RawMessage(`{"path":"/tmp/acc/stale-approved"}`),
		Digest:  digest + "-stale-approved", ExpiresIn: 15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("建待批准审批: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row3.ID) })
	if err := pg.ApproveDelete(ctx, row3.ID, "operator-acc"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err := pg.Exec(`UPDATE delete_approvals SET expires_at = now() - interval '1 second' WHERE id=$1`, row3.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	_, err = pg.ConsumeDeleteApproval(ctx, row3.ID, delApprovalBind(row3, taskID, digest+"-stale-approved"))
	invalid("过期已批准核销", err)
}

// TestAcceptanceAgentCannotDriveApprovals 钉 7.7-③：agent 侧三条路全部无效。
func TestAcceptanceAgentCannotDriveApprovals(t *testing.T) {
	pg, h, tok := delApprovalServer(t)
	ctx := context.Background()
	taskID := delApprovalTask(t, pg)
	row, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID: taskID, SessionID: "sess-acc-2", ToolName: "delete_file",
		TargetRefs: []string{"/tmp/acc/forge"},
		Payload:    json.RawMessage(`{"path":"/tmp/acc/forge"}`),
		Digest:     fmt.Sprintf("digest-acc-forge-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row.ID) })
	// ① agent 无操作者 JWT：即使 delete_pending 消息把审批 id 告诉了模型，
	//    拿真实 id 调 approve/deny 也是 401——伪造无效。
	if code, _ := delApprovalDo(t, h, "", "POST", "/api/delete-approvals/"+row.ID+"/approve", nil); code != 401 {
		t.Fatalf("无令牌 approve 应 401: %d", code)
	}
	if code, _ := delApprovalDo(t, h, "", "POST", "/api/delete-approvals/"+row.ID+"/deny", map[string]any{"reason": "x"}); code != 401 {
		t.Fatalf("无令牌 deny 应 401: %d", code)
	}
	// ② 猜测 approval ID：合法令牌对不存在 id 裁决 → 业务失败 409。
	if code, _ := delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/00000000-0000-0000-0000-000000000000/approve", nil); code != 409 {
		t.Fatalf("猜测 id approve 应 409: %d", code)
	}
	// ③ 台账未被改动：伪造尝试后仍 pending（只能等操作者）。
	got, err := pg.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(db.DeleteApprovalPending) {
		t.Fatalf("伪造尝试后应保持 pending: %v %+v", err, got)
	}
}

// TestAcceptanceNoDoubleApprovalForPendingDelete 钉 8.4-②防双审批（AUTO-31）：
// 删除动作的挂起面只有 DeleteApproval 台账——即使存在一条对删除工具的旧
// intercept ask 规则，pending 删除不产生任何 intercept ask 行（管道闸拒绝后
// 无执行、无 PreToolUse hook、无 HandleAsk——结构短路，拦截规则命中也到不了
// ask 通路）。
func TestAcceptanceNoDoubleApprovalForPendingDelete(t *testing.T) {
	f := newExceptionCenterFixture(t, "验收-防双审批", "删除挂起不重复开审批")
	taskID, perr := strconv.ParseInt(f.task.ID, 10, 64)
	if perr != nil {
		t.Fatalf("任务 id 应是十进制串: %v", perr)
	}
	// ① 操作者的旧 ask 规则仍然在场：匹配 delete_file。
	if _, err := f.pg.CreateInterceptRule("acc-ask-delete", "tool_name", "string", "delete_file",
		"ask", "旧审批规则（模拟）", 10, true, true, 60, "deny", nil); err != nil {
		t.Fatalf("建拦截规则: %v", err)
	}
	if dec, matched, merr := f.server.m.interceptor.Match("delete_file", []byte(`{"path":"/tmp/acc/no-double"}`)); merr != nil || !matched || dec.Action != "ask" {
		t.Fatalf("前置确认：ask 规则应命中 delete_file: matched=%v dec=%+v err=%v", matched, dec, merr)
	}
	// ② 删除请求照常转 DeleteApproval pending（装真实台账闸）。
	agent.InstallActionGate(agent.ActionGateDeps{Store: agent.DBDeleteApprovalStore{D: f.pg},
		TaskOf: func(context.Context) (int64, string) { return taskID, "sess-acc-4" }})
	t.Cleanup(agent.ResetActionGateForTest)
	row, err := f.pg.CreateDeleteApproval(context.Background(), db.DeleteApprovalRequest{
		TaskID: taskID, SessionID: "sess-acc-4", ToolName: "delete_file",
		TargetRefs: []string{"/tmp/acc/no-double"},
		Payload:    json.RawMessage(`{"path":"/tmp/acc/no-double"}`),
		Digest:     fmt.Sprintf("digest-acc-nodouble-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row.ID) })
	// ③ 硬断言：intercept ask 面零行——删除挂起只存在于 DeleteApproval 台账。
	asks, err := f.pg.ListPendingIntercepts()
	if err != nil {
		t.Fatalf("读 pending 拦截: %v", err)
	}
	if len(asks) != 0 {
		t.Fatalf("pending 删除不得产生任何 intercept ask 行（防双审批）: %d", len(asks))
	}
	// ④ 台账恰好一张：唯一人工裁决面。
	pending, err := f.pg.ListDeleteApprovals(context.Background(), "pending")
	if err != nil || len(pending) != 1 {
		t.Fatalf("删除挂起应恰一张台账单: %v %d", err, len(pending))
	}
}

// TestAcceptanceOutOfScopeNoHumanEntry 钉 7.7-⑤：scope 外动作直接 deny——
// 无立案（无记录单）、无审批（无「放行一次」入口）、任务不暂停。
func TestAcceptanceOutOfScopeNoHumanEntry(t *testing.T) {
	f := newExceptionCenterFixture(t, "验收-越scope直拒", "7.7-⑤ 无人工放行入口")
	e := f.server.engine
	t.Cleanup(agent.ResetActionGateForTest)
	blocked, msg, _ := e.tierCDisposition(f.task, "Bash", []byte(`{"command":"rm -rf /tmp/acc/oos"}`), tierCDispRec("out_of_scope"))
	if !blocked || !strings.Contains(msg, "直接拒绝") || !strings.Contains(msg, "不产生人工放行入口") {
		t.Fatalf("越 scope 应直接拒绝: blocked=%v msg=%q", blocked, msg)
	}
	if ex := tierCOpenEscalation(t, f); ex != nil {
		t.Fatalf("越 scope 直拒不立案，实际 #%d", ex.ID)
	}
	pending, err := f.pg.ListDeleteApprovals(context.Background(), "pending")
	if err != nil || len(pending) != 0 {
		t.Fatalf("越 scope 不得产生任何审批入口: %v %d", err, len(pending))
	}
	if e.IsPaused(f.task.ID) {
		t.Fatal("越 scope 直拒不暂停任务")
	}
}

// TestAcceptanceDeniedDeleteContinues 钉 7.7-⑥：拒绝后任务照常——被跳过的
// 删除动作与拒绝理由进审计与会话镜像，agent 依指引继续非删除工作。
func TestAcceptanceDeniedDeleteContinues(t *testing.T) {
	f := newExceptionCenterFixture(t, "验收-拒绝后继续", "7.7-⑥ 拒绝不卡任务")
	taskID, perr := strconv.ParseInt(f.task.ID, 10, 64)
	if perr != nil {
		t.Fatalf("任务 id 应是十进制串: %v", perr)
	}
	denyReason := fmt.Sprintf("目标越界-acc-%d", time.Now().UnixNano())
	row, err := f.pg.CreateDeleteApproval(context.Background(), db.DeleteApprovalRequest{
		TaskID: taskID, SessionID: "sess-acc-3", ToolName: "shell",
		TargetRefs: []string{"/tmp/acc/denied-1", "/tmp/acc/denied-2"},
		Payload:    json.RawMessage(`{"command":"rm -rf /tmp/acc/denied-1 /tmp/acc/denied-2"}`),
		Digest:     fmt.Sprintf("digest-acc-deny-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row.ID) })

	tok, err := signJWT(f.server.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	if code, body := delApprovalDo(t, f.server.Handler(), tok, "POST", "/api/delete-approvals/"+row.ID+"/deny", map[string]any{"reason": denyReason}); code != 200 {
		t.Fatalf("deny 应 200: %d %v", code, body)
	}
	// 任务不暂停：agent 可继续其他非删除工作。
	if f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("拒绝删除不得暂停任务")
	}
	// 台账终态 denied + 理由留痕。
	got, err := f.pg.DeleteApprovalByID(context.Background(), row.ID)
	if err != nil || got == nil || got.Status != string(db.DeleteApprovalDenied) {
		t.Fatalf("台账应翻 denied: %v %+v", err, got)
	}
	if !strings.Contains(got.ResultSummary, denyReason) {
		t.Fatalf("拒绝理由应留痕: %q", got.ResultSummary)
	}
	// 审计链：拒绝原因+被跳过的删除动作（tool+目标）可回放。
	var auditReason string
	if err := f.pg.QueryRow(
		`SELECT reason FROM audit_events WHERE action='delete_approval.denied' AND payload LIKE '%'||$1||'%' ORDER BY seq DESC LIMIT 1`,
		row.ID).Scan(&auditReason); err != nil {
		t.Fatalf("拒绝应落审计链: %v", err)
	}
	if auditReason != denyReason {
		t.Fatalf("审计理由应一致: %q vs %q", auditReason, denyReason)
	}
	// 会话镜像 DELETE_DENIED：跳过的删除动作（目标清单）+理由+未执行指引。
	var summary string
	if err := f.pg.QueryRow(
		`SELECT summary FROM activity WHERE exploration_id=$1 AND summary LIKE '%DELETE_DENIED%' ORDER BY id DESC LIMIT 1`,
		f.task.ExpID).Scan(&summary); err != nil {
		t.Fatalf("拒绝后会话镜像应有 DELETE_DENIED 播报: %v", err)
	}
	for _, want := range []string{denyReason, "/tmp/acc/denied-1, /tmp/acc/denied-2", "删除未执行"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("DELETE_DENIED 播报应含 %q: %q", want, summary)
		}
	}
}
