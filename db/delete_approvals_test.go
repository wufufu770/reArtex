package db

// 删除审批台账的验收用例（任务包 reartex-agent-task-pack-v1 §7.5 / 卡
// AUTO-25）。钉住的是承诺不是实现细节：
//   - 状态流 pending → approved/denied/expired → consumed 单向不可逆；
//   - ConsumeDeleteApproval 一次性核销：重复消费、参数变化（digest 失配）、
//     过期、跨 task 使用一律失败（卡面明文条款）；
//   - action_payload 写库前脱敏（secret 形键值不落库）；
//   - task_id FK：审批是任务作用域面，无任务行不落库。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// openDeleteApprovalTask 建一条真实任务行（FK 目标）并注册清理。
func openDeleteApprovalTask(t *testing.T, d *DB) int64 {
	t.Helper()
	task, err := d.CreateTask("AUTO-25 删除审批验收任务", "验证删除审批状态流", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.ExecContext(context.Background(), `DELETE FROM delete_approvals WHERE task_id=$1`, task.ID)
		_, _ = d.ExecContext(context.Background(), `DELETE FROM tasks WHERE id=$1`, task.ID)
	})
	return task.ID
}

// bindOf 按台账行构造核销绑定（除刻意改动的那一项，其余与建单一致）。
func bindOf(row *DeleteApproval, taskID int64) DeleteApprovalBinding {
	return DeleteApprovalBinding{
		TaskID:     taskID,
		SessionID:  row.SessionID,
		ToolName:   row.ToolName,
		TargetRefs: row.TargetRefs,
		Digest:     row.ActionDigest,
		AgentKey:   row.AgentKey,
		IntentID:   row.IntentID,
		WorkingDir: row.WorkingDir,
	}
}

// deleteApprovalReq 是测试用最小请求。
//
// AUTO-59：建单侧运行面身份三面是必填（缺失即 fail-closed 拒建单）——这里给测试
// 夹具一组固定的真实身份，既有用例的断言一律不动。需要换身份的用例照旧在返回的
// 结构体上改字段。
func deleteApprovalReq(taskID int64, payload string) DeleteApprovalRequest {
	return DeleteApprovalRequest{
		TaskID:     taskID,
		SessionID:  "sess-del-1",
		ToolName:   "delete_file",
		TargetRefs: []string{"/tmp/secret.txt"},
		Payload:    json.RawMessage(payload),
		Digest:     "digest-" + payload,
		Reason:     "测试删除",
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	}
}

// claimForExecution 把一条已批准（或 pending）的单推进到 executing（AUTO-57：核销
// 前置状态是 executing，未经执行器认领的单不可核销）。建态前置用：入队走
// ApproveAndEnqueueDelete（遗留 approved 单补做合法转移），认领走专用入口。
func claimForExecution(t *testing.T, d *DB, id, actor string) *DeleteApproval {
	t.Helper()
	if _, enq, err := d.ApproveAndEnqueueDelete(context.Background(), id, actor); err != nil || !enq {
		t.Fatalf("入队 %s: enqueued=%v err=%v", id, enq, err)
	}
	row, err := d.ClaimDeleteApprovalForExecution(context.Background(), id)
	if err != nil {
		t.Fatalf("认领 %s: %v", id, err)
	}
	return row
}

func TestDeleteApprovalsLifecycle(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	// ① 建 pending：payload 脱敏、目标与 digest 精确落库、默认 TTL。
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID,
		`{"path":"/tmp/secret.txt","api_key":"SK-live-9","nested":{"token":"t1"}}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if row.Status != string(DeleteApprovalPending) {
		t.Fatalf("新审批应 pending: %s", row.Status)
	}
	if !strings.Contains(string(row.ActionPayload), "[REDACTED]") ||
		strings.Contains(string(row.ActionPayload), "SK-live-9") ||
		strings.Contains(string(row.ActionPayload), `"t1"`) {
		t.Fatalf("payload 应脱敏 secret 键值且原值不落库: %s", string(row.ActionPayload))
	}
	if !strings.Contains(string(row.ActionPayload), "/tmp/secret.txt") {
		t.Fatalf("非敏感字段应原样保留: %s", string(row.ActionPayload))
	}
	if time.Until(row.ExpiresAt) <= 0 {
		t.Fatalf("默认 TTL 应在将来: %v", row.ExpiresAt)
	}

	// ② 台账可按 pending 查到。
	pending, err := d.ListDeleteApprovals(ctx, string(DeleteApprovalPending))
	if err != nil {
		t.Fatalf("查台账: %v", err)
	}
	found := false
	for _, p := range pending {
		if p.ID == row.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("pending 台账应含新审批")
	}

	// ③ pending 态核销 → 业务失败（状态不符）。
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("pending 态核销应业务失败: %v", err)
	}

	// ④ 核销三重失配：digest 失配 / 跨任务 / 不存在的 id。
	if err = d.ApproveDelete(ctx, row.ID, "operator-1"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	// AUTO-57：核销前置是 executing —— 先入队并认领（认领不销毁凭证、不执行工具）。
	claimForExecution(t, d, row.ID, "operator-1")
	badDigest := bindOf(row, taskID)
	badDigest.Digest = "wrong-digest"
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, badDigest); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("digest 失配核销应业务失败: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID+999999)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("跨任务核销应业务失败: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, "00000000-0000-0000-0000-000000000000", bindOf(row, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("不存在的审批核销应业务失败: %v", err)
	}

	// ⑤ 正确核销：consumed；重复核销 → 业务失败（一次性）。
	consumed, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID))
	if err != nil || consumed.Status != string(DeleteApprovalConsumed) || consumed.ConsumedAt == nil {
		t.Fatalf("核销应翻 consumed: %v %+v", err, consumed)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("重复核销应业务失败: %v", err)
	}

	// ⑥ deny 流：denied 后核销业务失败。
	row2, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/b"}`))
	if err != nil {
		t.Fatalf("建审批2: %v", err)
	}
	if err = d.DenyDelete(ctx, row2.ID, "operator-2", "目标不对"); err != nil {
		t.Fatalf("驳回: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row2.ID, bindOf(row2, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("denied 核销应业务失败: %v", err)
	}
	denied, err := d.ListDeleteApprovals(ctx, string(DeleteApprovalDenied))
	if err != nil {
		t.Fatalf("查 denied 台账: %v", err)
	}
	okDeny := false
	for _, p := range denied {
		if p.ID == row2.ID && strings.Contains(p.ResultSummary, "目标不对") && p.ApprovedBy == "operator-2" {
			okDeny = true
		}
	}
	if !okDeny {
		t.Fatal("denied 台账应含理由与操作人留痕")
	}

	// ⑦ 过期流（AUTO-46 起口径）：过期 pending 被 ExpireDeleteApprovals 翻面并
	// 出现在本次翻面结果里；过期单**不可批准**；过期已批准的核销仍业务失败。
	row3, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/c"}`)
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批3: %v", err)
	}
	flipped, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("过期翻面: %v", err)
	}
	okFlip := false
	for _, p := range flipped {
		if p.ID == row3.ID && p.Status == string(DeleteApprovalExpired) {
			okFlip = true
		}
	}
	if !okFlip {
		t.Fatalf("本次翻面结果应含审批3: %d 行", len(flipped))
	}
	expired, err := d.ListDeleteApprovals(ctx, string(DeleteApprovalExpired))
	if err != nil {
		t.Fatalf("查 expired 台账: %v", err)
	}
	okExp := false
	for _, p := range expired {
		if p.ID == row3.ID {
			okExp = true
		}
	}
	if !okExp {
		t.Fatal("expired 台账应含翻面审批")
	}
	// 过期单批准被拒（原子条件更新；本函数不自行翻面，由调用方翻）。
	row4, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/d"}`)
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批4: %v", err)
	}
	if err = d.ApproveDelete(ctx, row4.ID, "operator-1"); !errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("过期单批准应按过期拒绝: %v", err)
	}
	if got, gerr := d.DeleteApprovalByID(ctx, row4.ID); gerr != nil || got == nil || got.Status != string(DeleteApprovalPending) {
		t.Fatalf("被拒的批准不得改状态（翻面由调用方做）: %v %+v", gerr, got)
	}
	// 核销侧的过期判定仍要覆盖：批准路径现在拒绝过期单，故用「先批准、再把
	// expires_at 拨到过去」造出「已批准但已过期」这一形态。
	row4b, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/d2"}`))
	if err != nil {
		t.Fatalf("建审批4b: %v", err)
	}
	if err = d.ApproveDelete(ctx, row4b.ID, "operator-1"); err != nil {
		t.Fatalf("批准4b: %v", err)
	}
	claimForExecution(t, d, row4b.ID, "operator-1")
	if _, err = d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 second' WHERE id=$1`, row4b.ID); err != nil {
		t.Fatalf("拨过期 4b: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row4b.ID, bindOf(row4b, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("过期已批准核销应业务失败: %v", err)
	}

	// ⑧ 审批不是永久 allowlist：同一 digest 的第二次调用没有新审批凭证时
	// 核销失败（凭证一次性，第一处已验）；同一输入两次建审批 → 两行独立
	// pending（一次一议）。
	row5, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/secret.txt","api_key":"SK-live-9","nested":{"token":"t1"}}`))
	if err != nil {
		t.Fatalf("建审批5: %v", err)
	}
	if row5.ID == row.ID {
		t.Fatal("同输入两次应产生独立审批行")
	}

	// ⑨ 装配校验：缺 task / 缺工具名 / 缺 digest 拒绝。
	if _, err = d.CreateDeleteApproval(ctx, DeleteApprovalRequest{Digest: "d"}); err == nil {
		t.Fatal("缺 task_id 应拒绝")
	}
	if _, err = d.CreateDeleteApproval(ctx, DeleteApprovalRequest{TaskID: taskID, Digest: "d"}); err == nil {
		t.Fatal("缺 tool_name 应拒绝")
	}
	if _, err = d.CreateDeleteApproval(ctx, DeleteApprovalRequest{TaskID: taskID, ToolName: "t"}); err == nil {
		t.Fatal("缺 digest 应拒绝")
	}

	// ⑩ FK：不存在的任务行 → 落库失败（审批是任务作用域面）。
	if _, err = d.CreateDeleteApproval(ctx, deleteApprovalReq(99999999, `{}`)); err == nil {
		t.Fatal("不存在的 task_id 应被 FK 拒绝")
	}
}

func TestValidDeleteApprovalStatus(t *testing.T) {
	for _, s := range []string{"pending", "approved", "denied", "expired", "consumed"} {
		if !ValidDeleteApprovalStatus(s) {
			t.Fatalf("状态 %s 应合法", s)
		}
	}
	for _, s := range []string{"", "PENDING", "done", "approved "} {
		if ValidDeleteApprovalStatus(s) {
			t.Fatalf("状态 %q 应不合法", s)
		}
	}
}

// TestDeleteApprovalMergeAndBurst 钉 A-08 审批防疲劳（AUTO-31，卡面 8.4-④）：
// 合并与限速只对 delete approvals 做——同 task+digest 在途 pending 合并复用
// （一个在途 digest 恰一张单，一次一议不变）；窗口内待审超限拒绝建单（闸侧
// fail-closed 拒绝该次删除申请）；已裁决行不合并（拒绝后重新申请照常新开）。
func TestDeleteApprovalMergeAndBurst(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	mk := func(path string) DeleteApprovalRequest {
		return deleteApprovalReq(taskID, `{"path":"`+path+`"}`)
	}
	// ① 合并：同 digest 两次建单复用同一 pending 行（防刷屏）。
	p1, err := d.CreateDeleteApproval(ctx, mk("/tmp/m1"))
	if err != nil {
		t.Fatalf("建单1: %v", err)
	}
	p1b, err := d.CreateDeleteApproval(ctx, mk("/tmp/m1"))
	if err != nil {
		t.Fatalf("重发同 digest: %v", err)
	}
	if p1b.ID != p1.ID {
		t.Fatalf("同 task+digest 在途单应合并复用: %s vs %s", p1.ID, p1b.ID)
	}
	// ② 已裁决不合并：批准后同 digest 新建 → 新单。
	if err := d.ApproveDelete(ctx, p1.ID, "operator-m"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	p2, err := d.CreateDeleteApproval(ctx, mk("/tmp/m1"))
	if err != nil {
		t.Fatalf("裁决后重发应新开单: %v", err)
	}
	if p2.ID == p1.ID {
		t.Fatal("已裁决行不得被合并复用")
	}
	// ③ 限速：窗口内待审达上限（DeleteApprovalBurstLimit=5）→ 第 6 张拒。
	//    当前在途 p2（1 张），补到 5 张后拒绝下一张。
	made := []*DeleteApproval{p2}
	for i := 2; i <= DeleteApprovalBurstLimit; i++ {
		row, err := d.CreateDeleteApproval(ctx, mk(fmt.Sprintf("/tmp/b%d", i)))
		if err != nil {
			t.Fatalf("建单%d: %v", i, err)
		}
		made = append(made, row)
	}
	if _, err := d.CreateDeleteApproval(ctx, mk("/tmp/over")); err == nil {
		t.Fatal("窗口内待审超限应拒绝建单")
	} else if !strings.Contains(err.Error(), "防疲劳") {
		t.Fatalf("拒绝应载明防疲劳: %v", err)
	}
	// ④ 清场后恢复：在途单全部裁决后可再建单。
	for _, row := range made {
		if err := d.DenyDelete(ctx, row.ID, "operator-m", "清场"); err != nil {
			t.Fatalf("清场 #%s: %v", row.ID, err)
		}
	}
	if _, err := d.CreateDeleteApproval(ctx, mk("/tmp/after")); err != nil {
		t.Fatalf("清场后应恢复建单: %v", err)
	}
}

// TestApproveDeleteRejectsExpiredApproval 钉 AUTO-46 的批准面：过期 pending 单
// 批准不成立（一条带条件的原子更新，不产生 approved），拒绝理由是「已过期」
// 而不是笼统的凭证无效；翻面由 ExpireDeleteApprovalIfDue 做且幂等；未过期单的
// 批准行为与改动前一致。
func TestApproveDeleteRejectsExpiredApproval(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/exp-approve"}`)
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建过期审批: %v", err)
	}
	// ① 过期批准被拒：理由是过期，且仍是业务性失败（闸门侧映射不变）。
	err = d.ApproveDelete(ctx, row.ID, "operator-x")
	if !errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("过期单批准应按过期拒绝: %v", err)
	}
	if !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("过期拒绝仍应是业务性失败: %v", err)
	}
	// ② 批准不成立：台账既没翻 approved、也没留操作人。
	got, err := d.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalPending) || got.ApprovedBy != "" {
		t.Fatalf("被拒的批准不得改台账: %v %+v", err, got)
	}
	// ③ 翻面原子且幂等：第一次 true（本次翻面），第二次 false（已非 pending）。
	flipped, err := d.ExpireDeleteApprovalIfDue(ctx, row.ID)
	if err != nil || !flipped {
		t.Fatalf("到期单应被翻面: flipped=%v err=%v", flipped, err)
	}
	flipped, err = d.ExpireDeleteApprovalIfDue(ctx, row.ID)
	if err != nil || flipped {
		t.Fatalf("重复翻面应幂等（false）: flipped=%v err=%v", flipped, err)
	}
	// ④ 已 expired 再批准：仍按过期拒绝，台账不动。
	if err = d.ApproveDelete(ctx, row.ID, "operator-x"); !errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("已 expired 单再批准应按过期拒绝: %v", err)
	}
	if got, err = d.DeleteApprovalByID(ctx, row.ID); err != nil || got.Status != string(DeleteApprovalExpired) {
		t.Fatalf("已 expired 单不得被改写: %v %+v", err, got)
	}
	// ⑤ 未过期单照常批准（既有行为不变）。
	live, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/exp-live"}`))
	if err != nil {
		t.Fatalf("建未过期审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, live.ID, "operator-x"); err != nil {
		t.Fatalf("未过期单应照常批准: %v", err)
	}
	if got, err = d.DeleteApprovalByID(ctx, live.ID); err != nil || got.Status != string(DeleteApprovalApproved) || got.ApprovedBy != "operator-x" {
		t.Fatalf("未过期单应翻 approved 并留痕: %v %+v", err, got)
	}
}

// TestExpireDeleteApprovalsSweepSemantics 钉扫描口径：只翻过期 pending；未过期
// pending 与非 pending（approved/denied/consumed，即使 expires_at 已过）一律
// 不碰；重复扫描幂等（第二轮不再返回已翻面的行）；limit 是单轮水位。
func TestExpireDeleteApprovalsSweepSemantics(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	pushDue := func(id string) {
		t.Helper()
		if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, id); err != nil {
			t.Fatalf("拨过期 %s: %v", id, err)
		}
	}
	due, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/sweep-due"}`)
		r.ExpiresIn = -time.Minute
		return r
	}())
	if err != nil {
		t.Fatalf("建过期 pending: %v", err)
	}
	live, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sweep-live"}`))
	if err != nil {
		t.Fatalf("建未过期 pending: %v", err)
	}
	approved, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sweep-approved"}`))
	if err != nil {
		t.Fatalf("建 approved: %v", err)
	}
	if err = d.ApproveDelete(ctx, approved.ID, "operator-s"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	pushDue(approved.ID)
	denied, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sweep-denied"}`))
	if err != nil {
		t.Fatalf("建 denied: %v", err)
	}
	if err = d.DenyDelete(ctx, denied.ID, "operator-s", "清场"); err != nil {
		t.Fatalf("驳回: %v", err)
	}
	pushDue(denied.ID)
	consumed, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sweep-consumed"}`))
	if err != nil {
		t.Fatalf("建 consumed: %v", err)
	}
	if err = d.ApproveDelete(ctx, consumed.ID, "operator-s"); err != nil {
		t.Fatalf("批准 consumed 前置: %v", err)
	}
	claimForExecution(t, d, consumed.ID, "operator-s")
	if _, err = d.ConsumeDeleteApproval(ctx, consumed.ID, bindOf(consumed, taskID)); err != nil {
		t.Fatalf("核销: %v", err)
	}
	pushDue(consumed.ID)

	// ① 扫描：只有过期 pending 出现在本次翻面结果里。
	flipped, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("扫描: %v", err)
	}
	inFlipped := map[string]bool{}
	for _, p := range flipped {
		inFlipped[p.ID] = true
	}
	if !inFlipped[due.ID] {
		t.Fatalf("过期 pending 应被翻面: %d 行", len(flipped))
	}
	for _, untouched := range []*DeleteApproval{live, approved, denied, consumed} {
		if inFlipped[untouched.ID] {
			t.Fatalf("非过期 pending 不得被扫描触碰: %s", untouched.ID)
		}
	}
	// ② 终态：只有 due 变 expired，其余状态原样。
	for id, want := range map[string]string{
		due.ID:      string(DeleteApprovalExpired),
		live.ID:     string(DeleteApprovalPending),
		approved.ID: string(DeleteApprovalApproved),
		denied.ID:   string(DeleteApprovalDenied),
		consumed.ID: string(DeleteApprovalConsumed),
	} {
		got, gerr := d.DeleteApprovalByID(ctx, id)
		if gerr != nil || got == nil || got.Status != want {
			t.Fatalf("扫描后 %s 应为 %s: %v %+v", id, want, gerr, got)
		}
	}
	// ③ 幂等：再扫一轮，due 不再出现（不重复翻面、不重复通知）。
	flipped2, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("复扫: %v", err)
	}
	for _, p := range flipped2 {
		if p.ID == due.ID {
			t.Fatal("重复扫描不得再次返回已翻面的行")
		}
	}
	// ④ 水位：limit=1 时单轮最多翻 1 行。
	due2, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/sweep-due2"}`)
		r.ExpiresIn = -time.Minute
		return r
	}())
	if err != nil {
		t.Fatalf("建过期 pending2: %v", err)
	}
	limited, err := d.ExpireDeleteApprovals(ctx, time.Now(), 1)
	if err != nil || len(limited) != 1 || limited[0].ID != due2.ID {
		t.Fatalf("limit=1 应恰翻 1 行: %d %v", len(limited), err)
	}
}

// TestApproveAndSweepConcurrency 钉并发：批准与扫描同时打同一批过期单，终态
// 全部 expired、零 approved，每次批准都按过期拒绝（批准的条件更新与扫描的
// 条件更新在库里互斥，不存在「过期单被批准」的窗口）。
func TestApproveAndSweepConcurrency(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	const n = 4 // 防疲劳窗口上限 5 张 pending，留一张余量
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		row, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
			r := deleteApprovalReq(taskID, fmt.Sprintf(`{"path":"/tmp/race-%d"}`, i))
			r.ExpiresIn = -time.Second
			return r
		}())
		if err != nil {
			t.Fatalf("建过期审批%d: %v", i, err)
		}
		ids = append(ids, row.ID)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	approveErrs := make([]error, 0, n)
	sweepErrs := make([]error, 0, n+2)
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			err := d.ApproveDelete(ctx, id, "operator-race")
			mu.Lock()
			approveErrs = append(approveErrs, err)
			mu.Unlock()
		}(id)
	}
	for i := 0; i < n+2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := d.ExpireDeleteApprovals(ctx, time.Now(), i%2)
			mu.Lock()
			sweepErrs = append(sweepErrs, err)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	for _, err := range sweepErrs {
		if err != nil {
			t.Fatalf("扫描不得报错: %v", err)
		}
	}
	for _, err := range approveErrs {
		if !errors.Is(err, ErrDeleteApprovalExpired) {
			t.Fatalf("过期单批准必须一律按过期拒绝: %v", err)
		}
	}
	// 补一轮无上限扫描收尾（并发轮里 limit=1 的可能只翻了一部分）。
	if _, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0); err != nil {
		t.Fatalf("收尾扫描: %v", err)
	}
	for _, id := range ids {
		got, err := d.DeleteApprovalByID(ctx, id)
		if err != nil || got == nil || got.Status != string(DeleteApprovalExpired) {
			t.Fatalf("终态应为 expired（不得有 approved）: %v %+v", err, got)
		}
	}
}

// TestApproveRejectsIllegalTransitions 钉非法状态转移：已 expired / denied /
// consumed / 不存在的 id 再批准一律被拒，且台账不被改写。
func TestApproveRejectsIllegalTransitions(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	newRow := func(path string) *DeleteApproval {
		t.Helper()
		row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"`+path+`"}`))
		if err != nil {
			t.Fatalf("建审批 %s: %v", path, err)
		}
		return row
	}
	// ① denied 再批准 → 凭证无效（状态已变，不是过期）。
	denied := newRow("/tmp/illegal-denied")
	if err := d.DenyDelete(ctx, denied.ID, "operator-i", "目标不对"); err != nil {
		t.Fatalf("驳回: %v", err)
	}
	if err := d.ApproveDelete(ctx, denied.ID, "operator-i"); !errors.Is(err, ErrDeleteApprovalInvalid) || errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("denied 再批准应按状态已变拒绝: %v", err)
	}
	// ② consumed 再批准 → 凭证无效。
	consumed := newRow("/tmp/illegal-consumed")
	if err := d.ApproveDelete(ctx, consumed.ID, "operator-i"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	claimForExecution(t, d, consumed.ID, "operator-i")
	if _, err := d.ConsumeDeleteApproval(ctx, consumed.ID, bindOf(consumed, taskID)); err != nil {
		t.Fatalf("核销: %v", err)
	}
	if err := d.ApproveDelete(ctx, consumed.ID, "operator-i"); !errors.Is(err, ErrDeleteApprovalInvalid) || errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("consumed 再批准应按状态已变拒绝: %v", err)
	}
	// ③ expired 再批准 → 过期理由。
	expired := newRow("/tmp/illegal-expired")
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, expired.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	if flipped, err := d.ExpireDeleteApprovalIfDue(ctx, expired.ID); err != nil || !flipped {
		t.Fatalf("翻面: flipped=%v err=%v", flipped, err)
	}
	if err := d.ApproveDelete(ctx, expired.ID, "operator-i"); !errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("expired 再批准应按过期拒绝: %v", err)
	}
	// ④ 不存在的 id → 凭证无效（不 panic、不建行）。
	if err := d.ApproveDelete(ctx, "00000000-0000-0000-0000-000000000000", "operator-i"); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("不存在的 id 应按凭证无效拒绝: %v", err)
	}
	// ⑤ 台账未被改写。
	for id, want := range map[string]string{
		denied.ID:   string(DeleteApprovalDenied),
		consumed.ID: string(DeleteApprovalConsumed),
		expired.ID:  string(DeleteApprovalExpired),
	} {
		got, err := d.DeleteApprovalByID(ctx, id)
		if err != nil || got == nil || got.Status != want {
			t.Fatalf("非法转移不得改写台账 %s（应 %s）: %v %+v", id, want, err, got)
		}
	}
}

// TestConsumeDeleteApprovalFullBinding 钉 AUTO-47 的消费侧全绑定：核销是单条
// 带条件的原子更新，task_id / tool_name / session_id / target_refs /
// action_digest 任何一项与建单不一致都 0 行 ⇒ 凭证无效（fail-closed），且失配
// 核销不得改动台账；全绑定匹配才翻 consumed，且只能成功一次。
func TestConsumeDeleteApprovalFullBinding(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/bind"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, row.ID, "operator-bind"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	claimForExecution(t, d, row.ID, "operator-bind")
	mutate := func(f func(b *DeleteApprovalBinding)) DeleteApprovalBinding {
		b := bindOf(row, taskID)
		f(&b)
		return b
	}
	cases := []struct {
		name string
		bind DeleteApprovalBinding
	}{
		{"换工具", mutate(func(b *DeleteApprovalBinding) { b.ToolName = "shell" })},
		{"换会话", mutate(func(b *DeleteApprovalBinding) { b.SessionID = "sess-other" })},
		{"会话置空（不许为空即跳过）", mutate(func(b *DeleteApprovalBinding) { b.SessionID = "" })},
		{"换目标值", mutate(func(b *DeleteApprovalBinding) { b.TargetRefs = []string{"/tmp/other"} })},
		{"目标多一项", mutate(func(b *DeleteApprovalBinding) { b.TargetRefs = []string{"/tmp/secret.txt", "/tmp/extra"} })},
		{"目标为空", mutate(func(b *DeleteApprovalBinding) { b.TargetRefs = nil })},
		{"换任务", mutate(func(b *DeleteApprovalBinding) { b.TaskID = taskID + 999999 })},
		{"换摘要", mutate(func(b *DeleteApprovalBinding) { b.Digest = "digest-other" })},
	}
	for _, tc := range cases {
		if _, err := d.ConsumeDeleteApproval(ctx, row.ID, tc.bind); !errors.Is(err, ErrDeleteApprovalInvalid) {
			t.Fatalf("[%s] 绑定失配核销应凭证无效: %v", tc.name, err)
		}
	}
	// 失配核销不得改动台账（仍 approved、未消费）。
	got, err := d.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
		t.Fatalf("失配核销不得改台账（仍 executing、未消费）: %v %+v", err, got)
	}
	// 顺序敏感：两目标单按相反顺序核销同样失配（JSONB 精确相等）。
	rowB, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/order"}`)
		r.TargetRefs = []string{"/tmp/a", "/tmp/b"}
		r.Digest = "digest-order"
		return r
	}())
	if err != nil {
		t.Fatalf("建两目标审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, rowB.ID, "operator-bind"); err != nil {
		t.Fatalf("批准两目标审批: %v", err)
	}
	claimForExecution(t, d, rowB.ID, "operator-bind")
	reversed := bindOf(rowB, taskID)
	reversed.TargetRefs = []string{"/tmp/b", "/tmp/a"}
	if _, err = d.ConsumeDeleteApproval(ctx, rowB.ID, reversed); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("目标顺序不同应失配: %v", err)
	}
	// 全绑定匹配才核销；再核销一次失败（一次性）。
	consumed, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID))
	if err != nil || consumed.Status != string(DeleteApprovalConsumed) || consumed.ConsumedAt == nil {
		t.Fatalf("全绑定匹配应核销: %v %+v", err, consumed)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("重复核销应凭证无效: %v", err)
	}
}

// TestConsumeDeleteApprovalEmptySessionBinds 钉 session 精确相等：任务内运行
// 两侧都是空串即匹配；非空与空串互不匹配（不许「有一边为空就跳过」）。
func TestConsumeDeleteApprovalEmptySessionBinds(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/sess-empty"}`)
		r.SessionID = ""
		return r
	}())
	if err != nil {
		t.Fatalf("建空会话审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, row.ID, "operator-sess"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	claimForExecution(t, d, row.ID, "operator-sess")
	withSession := bindOf(row, taskID)
	withSession.SessionID = "sess-x"
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, withSession); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("非空会话核销空串单应失配: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); err != nil {
		t.Fatalf("空串核销空串单应成功: %v", err)
	}
}

// TestConsumeDeleteApprovalConcurrentSingleWinner 钉一次性与并发：并发核销同一
// 审批只有一方成功（条件更新在库里对同一行互斥），终态恰一次 consumed。
func TestConsumeDeleteApprovalConcurrentSingleWinner(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/race-consume"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, row.ID, "operator-race"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	claimForExecution(t, d, row.ID, "operator-race")
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	okN, invalidN := 0, 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cerr := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case cerr == nil:
				okN++
			case errors.Is(cerr, ErrDeleteApprovalInvalid):
				invalidN++
			default:
				t.Errorf("并发核销不得报基础设施错误: %v", cerr)
			}
		}()
	}
	wg.Wait()
	if okN != 1 || invalidN != n-1 {
		t.Fatalf("并发核销应恰一方成功: ok=%d invalid=%d", okN, invalidN)
	}
	got, err := d.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalConsumed) {
		t.Fatalf("终态应恰一次 consumed: %v %+v", err, got)
	}
}

// ---------- AUTO-48：审批绑定任务授权范围版本 ----------

// bumpScopeForApproval 插一条范围行（触发器抬版本）并返回变更后的版本号。
func bumpScopeForApproval(t *testing.T, d *DB, taskID int64, domain string) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRowContext(context.Background(),
		`INSERT INTO task_scope(task_id, kind, domain, source) VALUES ($1,'root_domain',$2,'agent') RETURNING id`,
		taskID, domain).Scan(&id); err != nil {
		t.Fatalf("插入范围行: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.ExecContext(context.Background(), `DELETE FROM task_scope WHERE id=$1`, id)
	})
	v, err := d.ScopeVersionOf(context.Background(), taskID)
	if err != nil {
		t.Fatalf("读任务范围版本: %v", err)
	}
	return v
}

// TestCreateDeleteApprovalBindsScopeVersion 钉 AUTO-48 的建单绑定：审批行记下建单
// 当时的范围版本（落库列值与返回行一致）；范围变更后新建的单绑新版本；任务不存在
// 时 fail-closed 不建单（不写 0 冒充「未变更」）。
func TestCreateDeleteApprovalBindsScopeVersion(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	v0, err := d.ScopeVersionOf(ctx, taskID)
	if err != nil {
		t.Fatalf("读范围版本: %v", err)
	}
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sv-0"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if row.ScopeVersion != v0 {
		t.Fatalf("审批应绑定建单时的范围版本: got=%d want=%d", row.ScopeVersion, v0)
	}
	var stored int64
	if err := d.QueryRowContext(ctx, `SELECT scope_version FROM delete_approvals WHERE id=$1`, row.ID).Scan(&stored); err != nil {
		t.Fatalf("读落库 scope_version: %v", err)
	}
	if stored != v0 {
		t.Fatalf("落库 scope_version 应与建单版本一致: got=%d want=%d", stored, v0)
	}

	// 范围变更后新建的单绑新版本（旧单不会被合并复用成新单）。
	v1 := bumpScopeForApproval(t, d, taskID, "sv-one.example")
	if v1 <= v0 {
		t.Fatalf("范围变更应抬版本: %d -> %d", v0, v1)
	}
	row2, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sv-1"}`))
	if err != nil {
		t.Fatalf("范围变更后建审批: %v", err)
	}
	if row2.ScopeVersion != v1 {
		t.Fatalf("范围变更后新建的单应绑新版本: got=%d want=%d", row2.ScopeVersion, v1)
	}
	if row2.ID == row.ID {
		t.Fatal("范围变更后不得复用旧在途单")
	}

	// fail-closed：任务不存在（读不到范围版本）→ 不建单。
	before := 0
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM delete_approvals WHERE task_id=$1`, int64(99999999)).Scan(&before); err != nil {
		t.Fatalf("读台账: %v", err)
	}
	if _, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(99999999, `{"path":"/tmp/sv-nope"}`)); err == nil {
		t.Fatal("任务不存在时建单必须 fail-closed 失败（不写 0 冒充未变更）")
	}
	after := 0
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM delete_approvals WHERE task_id=$1`, int64(99999999)).Scan(&after); err != nil {
		t.Fatalf("读台账: %v", err)
	}
	if after != before {
		t.Fatalf("fail-closed 不得留下审批行: %d -> %d", before, after)
	}
}

// TestConsumeDeleteApprovalRejectsAfterScopeChange 钉「范围一旦变更，旧审批失效」：
// 建单并批准后范围变更 → 回放核销被拒（凭证**不消耗**：台账仍 approved、未消费）；
// 范围未变更的单照常核销成功。
func TestConsumeDeleteApprovalRejectsAfterScopeChange(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	stale, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sv-stale"}`))
	if err != nil {
		t.Fatalf("建旧审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, stale.ID, "operator-sv"); err != nil {
		t.Fatalf("批准旧审批: %v", err)
	}
	claimForExecution(t, d, stale.ID, "operator-sv")
	// 范围变更（撤销/新增都算：触发器按行变更抬版本）。
	bumpScopeForApproval(t, d, taskID, "sv-change.example")

	// ① 旧审批核销被拒，且凭证不被消耗。
	if _, err := d.ConsumeDeleteApproval(ctx, stale.ID, bindOf(stale, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("范围变更后旧审批核销应凭证无效: %v", err)
	}
	got, err := d.DeleteApprovalByID(ctx, stale.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
		t.Fatalf("被拒的核销不得改动台账（凭证不消耗，仍 executing）: %v %+v", err, got)
	}

	// ② 范围变更后重新审批的新单照常核销成功。
	fresh, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sv-fresh"}`))
	if err != nil {
		t.Fatalf("建新审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, fresh.ID, "operator-sv"); err != nil {
		t.Fatalf("批准新审批: %v", err)
	}
	claimForExecution(t, d, fresh.ID, "operator-sv")
	consumed, err := d.ConsumeDeleteApproval(ctx, fresh.ID, bindOf(fresh, taskID))
	if err != nil || consumed.Status != string(DeleteApprovalConsumed) {
		t.Fatalf("范围未再变更的新单应核销成功: %v %+v", err, consumed)
	}
}

// TestConsumeScopeVersionComparedInsideStatement 钉 TOCTOU 闭合：当前范围版本在
// **核销那一条语句里**取，不靠 Go 侧预读。
//
// 形态：同一事务里先读一次旧版本（模拟「Go 侧先读一次再核销」），随后另一连接提交
// 范围变更，再在**同一事务**里执行核销语句（用与生产同一份谓词常量）。若比对只靠
// Go 侧预读，这一步会核销成功；语句内取当前版本 ⇒ 0 行 ⇒ 仍被拒。
func TestConsumeScopeVersionComparedInsideStatement(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sv-toctou"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, row.ID, "operator-toctou"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	claimForExecution(t, d, row.ID, "operator-toctou")

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开事务: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	var preRead int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE((SELECT version FROM task_scope_version WHERE task_id=$1), 0) FROM tasks WHERE id=$1`,
		taskID).Scan(&preRead); err != nil {
		t.Fatalf("事务内预读版本: %v", err)
	}
	if preRead != row.ScopeVersion {
		t.Fatalf("预读版本应等于审批绑定版本: preRead=%d bind=%d", preRead, row.ScopeVersion)
	}

	// 另一连接提交范围变更（预读之后、核销之前）。
	newV := bumpScopeForApproval(t, d, taskID, "sv-toctou.example")
	if newV == preRead {
		t.Fatalf("范围变更应抬版本: %d", newV)
	}

	targets, err := json.Marshal(row.TargetRefs)
	if err != nil {
		t.Fatalf("序列化目标引用: %v", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE delete_approvals SET status='consumed', consumed_at=now()
		   WHERE id=$1 AND status='executing' AND task_id=$2 AND tool_name=$3
		     AND session_id=$4 AND target_refs=$5::jsonb AND action_digest=$6
		     AND expires_at > now()
		     AND `+consumeScopeVersionPredicate,
		row.ID, taskID, row.ToolName, row.SessionID, string(targets), row.ActionDigest)
	if err != nil {
		t.Fatalf("事务内核销语句: %v", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("读影响行数: %v", err)
	}
	if n != 0 {
		t.Fatalf("范围在预读之后变更，语句内核销必须 0 行（TOCTOU 未闭合）: %d", n)
	}
	_ = tx.Rollback()

	// 台账未被改写、凭证未消耗；公开接口同样被拒。
	got, err := d.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
		t.Fatalf("被拒核销不得改动台账（仍 executing）: %v %+v", err, got)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("范围已变更的审批核销应凭证无效: %v", err)
	}
}

// TestDeleteApprovalScopeVersionSchemaIdempotent 钉迁移幂等：重复应用 DDL 不报错，
// 列在位且 NOT NULL BIGINT。
func TestDeleteApprovalScopeVersionSchemaIdempotent(t *testing.T) {
	d := openTestDB(t)
	deleteApprovalScopeVersionSchemaReady.Delete(d.DB)
	if err := d.EnsureDeleteApprovalScopeVersionSchema(); err != nil {
		t.Fatalf("首次应用 DDL: %v", err)
	}
	deleteApprovalScopeVersionSchemaReady.Delete(d.DB)
	if err := d.EnsureDeleteApprovalScopeVersionSchema(); err != nil {
		t.Fatalf("重复应用 DDL 应幂等: %v", err)
	}
	var nullable, dtype string
	if err := d.QueryRow(
		`SELECT is_nullable, data_type FROM information_schema.columns
		  WHERE table_name='delete_approvals' AND column_name='scope_version'`).Scan(&nullable, &dtype); err != nil {
		t.Fatalf("读列定义: %v", err)
	}
	if nullable != "NO" || dtype != "bigint" {
		t.Fatalf("scope_version 应为 NOT NULL BIGINT: nullable=%s type=%s", nullable, dtype)
	}
}

// ---------- AUTO-49：八值状态机 + 批准并入队（批准 ≠ 执行） ----------

// allDeleteApprovalStatuses 是状态机八值（测试枚举面）。
var allDeleteApprovalStatuses = []DeleteApprovalStatus{
	DeleteApprovalPending, DeleteApprovalApproved, DeleteApprovalDenied, DeleteApprovalExpired,
	DeleteApprovalConsumed, DeleteApprovalQueued, DeleteApprovalExecuting, DeleteApprovalFailed,
}

// TestDeleteApprovalTransitionTable 钉转移表本身（纯函数，不触库）：
// 合法转移恰为 8 条（AUTO-57 补 queued → expired），其余 56 条组合一律非法；
// 含未知状态值一律非法。
func TestDeleteApprovalTransitionTable(t *testing.T) {
	legal := map[[2]DeleteApprovalStatus]bool{
		{DeleteApprovalPending, DeleteApprovalApproved}:   true,
		{DeleteApprovalPending, DeleteApprovalDenied}:     true,
		{DeleteApprovalPending, DeleteApprovalExpired}:    true,
		{DeleteApprovalApproved, DeleteApprovalQueued}:    true,
		{DeleteApprovalQueued, DeleteApprovalExecuting}:   true,
		{DeleteApprovalQueued, DeleteApprovalExpired}:     true, // AUTO-57：到期 queued 翻 expired
		{DeleteApprovalExecuting, DeleteApprovalConsumed}: true,
		{DeleteApprovalExecuting, DeleteApprovalFailed}:   true,
	}
	if len(legal) != 8 {
		t.Fatalf("合法转移应为 8 条: %d", len(legal))
	}
	legalN := 0
	for _, from := range allDeleteApprovalStatuses {
		for _, to := range allDeleteApprovalStatuses {
			got := ValidDeleteApprovalTransition(string(from), string(to))
			want := legal[[2]DeleteApprovalStatus{from, to}]
			if got != want {
				t.Fatalf("转移 %s → %s 判定错误: got=%v want=%v", from, to, got, want)
			}
			if got {
				legalN++
			}
		}
	}
	if legalN != len(legal) {
		t.Fatalf("枚举到的合法转移数应等于表大小: %d vs %d", legalN, len(legal))
	}
	// 终态无出边。
	for _, terminal := range []DeleteApprovalStatus{DeleteApprovalDenied, DeleteApprovalExpired,
		DeleteApprovalConsumed, DeleteApprovalFailed} {
		for _, to := range allDeleteApprovalStatuses {
			if ValidDeleteApprovalTransition(string(terminal), string(to)) {
				t.Fatalf("终态 %s 不得有出边（→ %s）", terminal, to)
			}
		}
	}
	// 未知状态值 / 空串一律非法。
	for _, bad := range []string{"", "PENDING", "done", "approved ", "queue"} {
		if ValidDeleteApprovalTransition(bad, string(DeleteApprovalQueued)) ||
			ValidDeleteApprovalTransition(string(DeleteApprovalPending), bad) {
			t.Fatalf("未知状态值 %q 不得构成合法转移", bad)
		}
	}
}

// TestTransitionDeleteApprovalLegalAndIllegal 钉：每条合法转移经其**拥有路径**成功；
// 每条非法转移被拒且台账一个字节都不改写。
func TestTransitionDeleteApprovalLegalAndIllegal(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	newRow := func(path string) *DeleteApproval {
		t.Helper()
		row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"`+path+`"}`))
		if err != nil {
			t.Fatalf("建审批 %s: %v", path, err)
		}
		return row
	}
	statusOf := func(id string) string {
		t.Helper()
		got, err := d.DeleteApprovalByID(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("读台账 %s: %v %+v", id, err, got)
		}
		return got.Status
	}

	// —— 合法转移：逐条经各自拥有路径 ——
	// pending → approved（专用：ApproveDelete）
	a := newRow("/tmp/sm-approved")
	if err := d.ApproveDelete(ctx, a.ID, "op-sm"); err != nil {
		t.Fatalf("pending → approved: %v", err)
	}
	if statusOf(a.ID) != string(DeleteApprovalApproved) {
		t.Fatalf("应 approved: %s", statusOf(a.ID))
	}
	// pending → denied（专用：DenyDelete）
	b := newRow("/tmp/sm-denied")
	if err := d.DenyDelete(ctx, b.ID, "op-sm", "目标不对"); err != nil {
		t.Fatalf("pending → denied: %v", err)
	}
	if statusOf(b.ID) != string(DeleteApprovalDenied) {
		t.Fatalf("应 denied: %s", statusOf(b.ID))
	}
	// pending → expired（专用：ExpireDeleteApprovalIfDue）
	c := newRow("/tmp/sm-expired")
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, c.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	if flipped, err := d.ExpireDeleteApprovalIfDue(ctx, c.ID); err != nil || !flipped {
		t.Fatalf("pending → expired: flipped=%v err=%v", flipped, err)
	}
	// approved → queued（通用转移入口）
	if _, err := d.TransitionDeleteApproval(ctx, a.ID, DeleteApprovalApproved, DeleteApprovalQueued); err != nil {
		t.Fatalf("approved → queued: %v", err)
	}
	if statusOf(a.ID) != string(DeleteApprovalQueued) {
		t.Fatalf("应 queued: %s", statusOf(a.ID))
	}
	// queued → executing（专用：ClaimDeleteApprovalForExecution；通用入口不提供，
	// 避免绕过未过期条件——AUTO-57）
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, a.ID); err != nil {
		t.Fatalf("queued → executing: %v", err)
	}
	if statusOf(a.ID) != string(DeleteApprovalExecuting) {
		t.Fatalf("应 executing: %s", statusOf(a.ID))
	}
	// executing → failed（终态、不重试）
	if _, err := d.TransitionDeleteApproval(ctx, a.ID, DeleteApprovalExecuting, DeleteApprovalFailed); err != nil {
		t.Fatalf("executing → failed: %v", err)
	}
	if statusOf(a.ID) != string(DeleteApprovalFailed) {
		t.Fatalf("应 failed: %s", statusOf(a.ID))
	}
	// executing → consumed：只能走专用核销路径（ConsumeDeleteApproval）。通用入口必须
	// 拒绝，不得提供绕过全绑定与 scope_version 条件的旁路。
	e := newRow("/tmp/sm-exec")
	if err := d.ApproveDelete(ctx, e.ID, "op-sm"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err := d.TransitionDeleteApproval(ctx, e.ID, DeleteApprovalApproved, DeleteApprovalQueued); err != nil {
		t.Fatalf("入队: %v", err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, e.ID); err != nil {
		t.Fatalf("执行中: %v", err)
	}
	if _, err := d.TransitionDeleteApproval(ctx, e.ID, DeleteApprovalExecuting, DeleteApprovalConsumed); !errors.Is(err, ErrDeleteApprovalTransitionOwned) {
		t.Fatalf("executing → consumed 应由专用核销路径承担: %v", err)
	}
	if statusOf(e.ID) != string(DeleteApprovalExecuting) {
		t.Fatalf("被拒的转移不得改写台账: %s", statusOf(e.ID))
	}

	// —— 非法转移：全枚举，台账不被改写 ——
	before := map[string]string{a.ID: string(DeleteApprovalFailed), b.ID: string(DeleteApprovalDenied),
		c.ID: string(DeleteApprovalExpired), e.ID: string(DeleteApprovalExecuting)}
	owned := map[[2]DeleteApprovalStatus]bool{
		{DeleteApprovalPending, DeleteApprovalApproved}:   true,
		{DeleteApprovalPending, DeleteApprovalDenied}:     true,
		{DeleteApprovalPending, DeleteApprovalExpired}:    true,
		{DeleteApprovalQueued, DeleteApprovalExecuting}:   true, // AUTO-57：认领专用
		{DeleteApprovalQueued, DeleteApprovalExpired}:     true, // AUTO-57：滞留处置专用
		{DeleteApprovalExecuting, DeleteApprovalConsumed}: true,
	}
	for _, from := range allDeleteApprovalStatuses {
		for _, to := range allDeleteApprovalStatuses {
			if ValidDeleteApprovalTransition(string(from), string(to)) {
				if !owned[[2]DeleteApprovalStatus{from, to}] {
					continue // 通用入口负责的合法转移，上面已单独验过
				}
				if _, err := d.TransitionDeleteApproval(ctx, e.ID, from, to); !errors.Is(err, ErrDeleteApprovalTransitionOwned) {
					t.Fatalf("%s → %s 应由专用路径承担: %v", from, to, err)
				}
				continue
			}
			if _, err := d.TransitionDeleteApproval(ctx, e.ID, from, to); !errors.Is(err, ErrDeleteApprovalIllegalTransition) {
				t.Fatalf("非法转移 %s → %s 必须被拒: %v", from, to, err)
			}
		}
	}
	// 空 id / 不存在的 id。
	if _, err := d.TransitionDeleteApproval(ctx, "  ", DeleteApprovalApproved, DeleteApprovalQueued); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("空 id 应被拒: %v", err)
	}
	if _, err := d.TransitionDeleteApproval(ctx, "00000000-0000-0000-0000-000000000000",
		DeleteApprovalApproved, DeleteApprovalQueued); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("不存在的 id 应按凭证无效拒绝: %v", err)
	}
	// 台账未被任何非法转移改写。
	for id, want := range before {
		if got := statusOf(id); got != want {
			t.Fatalf("非法转移不得改写台账 %s: got=%s want=%s", id, got, want)
		}
	}
	// 前置状态不满足（合法转移但当前状态已不是 from）同样被拒。
	if _, err := d.TransitionDeleteApproval(ctx, a.ID, DeleteApprovalApproved, DeleteApprovalQueued); !errors.Is(err, ErrDeleteApprovalIllegalTransition) {
		t.Fatalf("前置状态不满足应被拒: %v", err)
	}
	if statusOf(a.ID) != string(DeleteApprovalFailed) {
		t.Fatalf("前置状态不满足的转移不得改写台账: %s", statusOf(a.ID))
	}
}

// TestApproveAndEnqueueAtomicAndIdempotent 钉批准并入队：原子（终态 queued 且留批准
// 痕迹）、幂等（重复批准不重复入队）、过期/已裁决单不可批准（AUTO-46 不回归）。
func TestApproveAndEnqueueAtomicAndIdempotent(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	newRow := func(path string) *DeleteApproval {
		t.Helper()
		row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"`+path+`"}`))
		if err != nil {
			t.Fatalf("建审批 %s: %v", path, err)
		}
		return row
	}

	// ① 批准并入队：终态 queued、留操作人与批准时间；本次入队为 true。
	row := newRow("/tmp/aq-1")
	got, enqueued, err := d.ApproveAndEnqueueDelete(ctx, row.ID, "op-aq")
	if err != nil || !enqueued {
		t.Fatalf("批准并入队应成功且本次入队: enqueued=%v err=%v", enqueued, err)
	}
	if got.Status != string(DeleteApprovalQueued) || got.ApprovedBy != "op-aq" || got.ApprovedAt == nil {
		t.Fatalf("终态应 queued 且留批准痕迹: %+v", got)
	}
	if got.ConsumedAt != nil {
		t.Fatalf("批准不得执行（consumed_at 必须为空）: %+v", got)
	}

	// ② 幂等：重复批准返回既有结果、enqueued=false、台账不动（不产生第二次执行机会）。
	again, enqueued2, err := d.ApproveAndEnqueueDelete(ctx, row.ID, "op-aq")
	if err != nil || enqueued2 {
		t.Fatalf("重复批准应幂等且不重复入队: enqueued=%v err=%v", enqueued2, err)
	}
	if again.Status != string(DeleteApprovalQueued) || again.ApprovedBy != "op-aq" {
		t.Fatalf("幂等返回应与既有行一致: %+v", again)
	}
	// ③ executing 也在幂等面内（已入队过）。
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, row.ID); err != nil {
		t.Fatalf("queued → executing: %v", err)
	}
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, row.ID, "op-aq"); err != nil || enq {
		t.Fatalf("executing 单重复批准应幂等: enqueued=%v err=%v", enq, err)
	}

	// ④ 过期 pending 不可批准（AUTO-46 口径：本函数不自行翻面）。
	due := newRow("/tmp/aq-due")
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, due.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, due.ID, "op-aq"); !errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("过期单批准应按过期拒绝: %v", err)
	}
	if g, err := d.DeleteApprovalByID(ctx, due.ID); err != nil || g.Status != string(DeleteApprovalPending) || g.ApprovedBy != "" {
		t.Fatalf("被拒的批准不得改台账（翻面由调用方做）: %v %+v", err, g)
	}

	// ⑤ 已裁决 / 终态 / 不存在：凭证无效，且不重复入队。
	denied := newRow("/tmp/aq-denied")
	if err := d.DenyDelete(ctx, denied.ID, "op-aq", "目标不对"); err != nil {
		t.Fatalf("驳回: %v", err)
	}
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, denied.ID, "op-aq"); !errors.Is(err, ErrDeleteApprovalInvalid) || enq {
		t.Fatalf("denied 单批准应凭证无效: enqueued=%v err=%v", enq, err)
	}
	failed := newRow("/tmp/aq-failed")
	if err := d.ApproveDelete(ctx, failed.ID, "op-aq"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err := d.TransitionDeleteApproval(ctx, failed.ID, DeleteApprovalApproved, DeleteApprovalQueued); err != nil {
		t.Fatalf("入队: %v", err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, failed.ID); err != nil {
		t.Fatalf("执行中: %v", err)
	}
	if _, err := d.TransitionDeleteApproval(ctx, failed.ID, DeleteApprovalExecuting, DeleteApprovalFailed); err != nil {
		t.Fatalf("失败: %v", err)
	}
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, failed.ID, "op-aq"); !errors.Is(err, ErrDeleteApprovalInvalid) || enq {
		t.Fatalf("failed 单批准应凭证无效（不重试、不复活）: enqueued=%v err=%v", enq, err)
	}
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, "00000000-0000-0000-0000-000000000000", "op-aq"); !errors.Is(err, ErrDeleteApprovalInvalid) || enq {
		t.Fatalf("不存在的 id 应凭证无效: enqueued=%v err=%v", enq, err)
	}

	// ⑥ 遗留 approved 单（经 ApproveDelete 留下、未入队）经批准 API 补做合法转移
	// approved → queued；已过期的 approved 单不补入队。
	legacy := newRow("/tmp/aq-legacy")
	if err := d.ApproveDelete(ctx, legacy.ID, "op-legacy"); err != nil {
		t.Fatalf("遗留批准: %v", err)
	}
	lq, enq, err := d.ApproveAndEnqueueDelete(ctx, legacy.ID, "op-aq")
	if err != nil || !enq || lq.Status != string(DeleteApprovalQueued) {
		t.Fatalf("遗留 approved 单应补入队: enqueued=%v err=%v %+v", enq, err, lq)
	}
	legacyDue := newRow("/tmp/aq-legacy-due")
	if err := d.ApproveDelete(ctx, legacyDue.ID, "op-legacy"); err != nil {
		t.Fatalf("遗留批准2: %v", err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, legacyDue.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, legacyDue.ID, "op-aq"); !errors.Is(err, ErrDeleteApprovalExpired) || enq {
		t.Fatalf("已过期的 approved 单不得入队: enqueued=%v err=%v", enq, err)
	}
	if g, err := d.DeleteApprovalByID(ctx, legacyDue.ID); err != nil || g.Status != string(DeleteApprovalApproved) {
		t.Fatalf("被拒的入队不得改台账: %v %+v", err, g)
	}

	// ⑦ 操作人必填（留痕纪律）。
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, newRow("/tmp/aq-noactor").ID, "  "); err == nil {
		t.Fatal("缺操作人应拒绝")
	}
}

// TestApproveAndEnqueueConcurrentSingleEnqueue 钉并发：N 个并发批准恰有一次入队，
// 其余幂等返回；终态恰一次 queued，不产生第二次执行机会。
func TestApproveAndEnqueueConcurrentSingleEnqueue(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/aq-race"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	enqN, noopN, errN := 0, 0, 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, enq, aerr := d.ApproveAndEnqueueDelete(ctx, row.ID, "op-race")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case aerr != nil:
				errN++
			case enq:
				enqN++
			default:
				noopN++
			}
		}()
	}
	wg.Wait()
	if errN != 0 {
		t.Fatalf("并发批准不得报错: %d 次错误", errN)
	}
	if enqN != 1 || noopN != n-1 {
		t.Fatalf("并发批准应恰一次入队: enq=%d noop=%d", enqN, noopN)
	}
	got, err := d.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalQueued) {
		t.Fatalf("终态应恰一次 queued: %v %+v", err, got)
	}
}

// TestSweeperDoesNotFlipQueuedOrExecuting 钉扫描器不回归：AUTO-46 的扫描只翻过期
// pending；queued / executing 即使 expires_at 已过也一律不碰（queued 滞留的处理登记
// 给 AUTO-57）。
func TestSweeperDoesNotFlipQueuedOrExecuting(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	pushDue := func(id string) {
		t.Helper()
		if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, id); err != nil {
			t.Fatalf("拨过期 %s: %v", id, err)
		}
	}
	queued, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sw-queued"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, queued.ID, "op-sw"); err != nil {
		t.Fatalf("批准并入队: %v", err)
	}
	pushDue(queued.ID)
	executing, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sw-executing"}`))
	if err != nil {
		t.Fatalf("建审批2: %v", err)
	}
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, executing.ID, "op-sw"); err != nil {
		t.Fatalf("批准并入队2: %v", err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, executing.ID); err != nil {
		t.Fatalf("queued → executing: %v", err)
	}
	pushDue(executing.ID)

	flipped, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("扫描: %v", err)
	}
	for _, p := range flipped {
		if p.ID == queued.ID || p.ID == executing.ID {
			t.Fatalf("扫描器不得翻 queued/executing: %s (%s)", p.ID, p.Status)
		}
	}
	for id, want := range map[string]string{
		queued.ID:    string(DeleteApprovalQueued),
		executing.ID: string(DeleteApprovalExecuting),
	} {
		got, gerr := d.DeleteApprovalByID(ctx, id)
		if gerr != nil || got == nil || got.Status != want {
			t.Fatalf("扫描后 %s 应仍为 %s: %v %+v", id, want, gerr, got)
		}
	}
}

// TestConsumeRequiresExecutorClaim 钉 AUTO-57 的核销前置口径：
//   - 核销前置状态是 **executing**：pending / approved / queued 一律不可核销
//     （未经执行器认领的单无法核销）；被拒核销不改台账；
//   - 只有被 ClaimDeleteApprovalForExecution 认领过的单可核销，且仍受 AUTO-47/48
//     的全绑定 + scope_version + 未过期条件约束（条件不放宽）。
func TestConsumeRequiresExecutorClaim(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	// ① pending 不可核销。
	pending, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/cs-pending"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, pending.ID, bindOf(pending, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("pending 单核销应凭证无效: %v", err)
	}

	// ② approved（已批准、未入队）不可核销。
	approved, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/cs-approved"}`))
	if err != nil {
		t.Fatalf("建审批2: %v", err)
	}
	if err := d.ApproveDelete(ctx, approved.ID, "op-cs"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, approved.ID, bindOf(approved, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("approved 单核销应凭证无效（未经执行器认领）: %v", err)
	}

	// ③ queued 不可核销；被拒核销不改台账。
	queued, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/cs-queued"}`))
	if err != nil {
		t.Fatalf("建审批3: %v", err)
	}
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, queued.ID, "op-cs"); err != nil {
		t.Fatalf("批准并入队: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, queued.ID, bindOf(queued, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("queued 单核销应凭证无效（未经执行器认领）: %v", err)
	}
	if got, gerr := d.DeleteApprovalByID(ctx, queued.ID); gerr != nil || got == nil ||
		got.Status != string(DeleteApprovalQueued) || got.ConsumedAt != nil {
		t.Fatalf("被拒核销不得改台账: %v %+v", gerr, got)
	}

	// ④ 认领后（executing）才可核销，且全绑定条件不回归：绑定失配仍拒。
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, queued.ID); err != nil {
		t.Fatalf("认领: %v", err)
	}
	bad := bindOf(queued, taskID)
	bad.Digest = "digest-other"
	if _, err := d.ConsumeDeleteApproval(ctx, queued.ID, bad); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("绑定失配核销应凭证无效: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, queued.ID, bindOf(queued, taskID)); err != nil {
		t.Fatalf("认领后全绑定核销应成功: %v", err)
	}

	// ⑤ 范围变更后 executing 单仍不可核销（scope_version 比对不回归）。
	stale, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/cs-stale"}`))
	if err != nil {
		t.Fatalf("建审批4: %v", err)
	}
	claimForExecution(t, d, stale.ID, "op-cs")
	bumpScopeForApproval(t, d, taskID, "cs-change.example")
	if _, err := d.ConsumeDeleteApproval(ctx, stale.ID, bindOf(stale, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("范围变更后核销应凭证无效: %v", err)
	}
}

// TestClaimDeleteApprovalForExecutionAtomicity 钉 AUTO-57 的认领面：
//   - 只有 queued 且未过期的单可认领；pending / approved / executing / 终态一律不可；
//   - 过期不可认领（理由是「已过期」，仍包住 ErrDeleteApprovalInvalid）；
//   - 并发/重复触发只有一方认领成功（幂等，不产生第二次执行机会）；
//   - 认领不销毁回放凭证（执行器认领后正要读它）；通用转移入口不提供 queued →
//     executing（避免绕过未过期条件）。
func TestClaimDeleteApprovalForExecutionAtomicity(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	newRow := func(path string) *DeleteApproval {
		t.Helper()
		row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"`+path+`"}`))
		if err != nil {
			t.Fatalf("建审批 %s: %v", path, err)
		}
		return row
	}

	// ① 非 queued 不可认领。
	pending := newRow("/tmp/claim-pending")
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, pending.ID); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("pending 不可认领: %v", err)
	}
	approved := newRow("/tmp/claim-approved")
	if err := d.ApproveDelete(ctx, approved.ID, "op-claim"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, approved.ID); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("approved 不可认领（必须先入队）: %v", err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("不存在的 id 不可认领: %v", err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, "  "); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("空 id 不可认领: %v", err)
	}

	// ② 过期不可认领（理由是过期）。
	due := newRow("/tmp/claim-due")
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, due.ID, "op-claim"); err != nil {
		t.Fatalf("批准并入队: %v", err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, due.ID); err != nil {
		t.Fatalf("拨过期: %v", err)
	}
	claimErr := func() error {
		_, err := d.ClaimDeleteApprovalForExecution(ctx, due.ID)
		return err
	}()
	if !errors.Is(claimErr, ErrDeleteApprovalExpired) || !errors.Is(claimErr, ErrDeleteApprovalInvalid) {
		t.Fatalf("过期单认领应按过期拒绝（且仍是业务性失败）: %v", claimErr)
	}

	// ③ 认领成功：executing、凭证仍在（认领不销毁凭证）。
	row := newRow("/tmp/claim-ok")
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, row.ID, "op-claim"); err != nil {
		t.Fatalf("批准并入队: %v", err)
	}
	claimed, err := d.ClaimDeleteApprovalForExecution(ctx, row.ID)
	if err != nil || claimed == nil || claimed.Status != string(DeleteApprovalExecuting) {
		t.Fatalf("认领应翻 executing: %v %+v", err, claimed)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, row.ID); err != nil {
		t.Fatalf("认领不得销毁回放凭证: %v", err)
	}
	// 重复认领被拒（幂等，不产生第二次执行机会）；通用转移入口不提供该边。
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, row.ID); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("重复认领应被拒: %v", err)
	}
	if _, err := d.TransitionDeleteApproval(ctx, row.ID, DeleteApprovalQueued, DeleteApprovalExecuting); !errors.Is(err, ErrDeleteApprovalTransitionOwned) {
		t.Fatalf("通用入口不得提供 queued → executing: %v", err)
	}

	// ④ 并发认领同一 queued 单：恰一方成功。
	race := newRow("/tmp/claim-race")
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, race.ID, "op-claim"); err != nil {
		t.Fatalf("批准并入队: %v", err)
	}
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	okN, invalidN := 0, 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cerr := d.ClaimDeleteApprovalForExecution(ctx, race.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case cerr == nil:
				okN++
			case errors.Is(cerr, ErrDeleteApprovalInvalid):
				invalidN++
			default:
				t.Errorf("并发认领不得报基础设施错误: %v", cerr)
			}
		}()
	}
	wg.Wait()
	if okN != 1 || invalidN != n-1 {
		t.Fatalf("并发认领应恰一方成功: ok=%d invalid=%d", okN, invalidN)
	}
	got, err := d.DeleteApprovalByID(ctx, race.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalExecuting) {
		t.Fatalf("终态应恰一次 executing: %v %+v", err, got)
	}
}

// TestStrandedDeleteApprovalsDisposition 钉 AUTO-57 的滞留口径：
//   - queued 到期 → expired + 凭证销毁（原因 expired），重复执行幂等；
//   - executing 到期 → failed + 凭证销毁（原因 failed）；
//   - 未到期的 queued / executing 一律不碰（executing 到期前不自动处置）；
//   - pending 过期扫描口径不回归（ExpireDeleteApprovals 只翻 pending）。
func TestStrandedDeleteApprovalsDisposition(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	pushDue := func(id string) {
		t.Helper()
		if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET expires_at = now() - interval '1 hour' WHERE id=$1`, id); err != nil {
			t.Fatalf("拨过期 %s: %v", id, err)
		}
	}
	statusOf := func(id string) string {
		t.Helper()
		got, err := d.DeleteApprovalByID(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("读台账 %s: %v %+v", id, err, got)
		}
		return got.Status
	}

	queuedDue, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/str-queued-due"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, queuedDue.ID, "op-str"); err != nil {
		t.Fatalf("批准并入队: %v", err)
	}
	pushDue(queuedDue.ID)

	queuedLive, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/str-queued-live"}`))
	if err != nil {
		t.Fatalf("建审批2: %v", err)
	}
	if _, _, err := d.ApproveAndEnqueueDelete(ctx, queuedLive.ID, "op-str"); err != nil {
		t.Fatalf("批准并入队2: %v", err)
	}

	execDue, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/str-exec-due"}`))
	if err != nil {
		t.Fatalf("建审批3: %v", err)
	}
	claimForExecution(t, d, execDue.ID, "op-str")
	pushDue(execDue.ID)

	execLive, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/str-exec-live"}`))
	if err != nil {
		t.Fatalf("建审批4: %v", err)
	}
	claimForExecution(t, d, execLive.ID, "op-str")

	// ① 到期前：两条处置都不碰任何单。
	if rows, err := d.ExpireQueuedDeleteApprovals(ctx, time.Now(), 0); err != nil || len(rows) != 1 || rows[0].ID != queuedDue.ID {
		t.Fatalf("到期 queued 应恰翻 1 行（其余不碰）: %d %v", len(rows), err)
	}
	if statusOf(queuedDue.ID) != string(DeleteApprovalExpired) {
		t.Fatalf("到期 queued 应翻 expired: %s", statusOf(queuedDue.ID))
	}
	if statusOf(queuedLive.ID) != string(DeleteApprovalQueued) {
		t.Fatalf("未到期 queued 不得被处置: %s", statusOf(queuedLive.ID))
	}
	// 凭证随翻面同语句销毁。
	assertCredentialDestroyed(t, d, queuedDue.ID, string(DeleteApprovalCredentialDestroyedExpired))

	// ② executing：到期前不处置，到期后翻 failed + 凭证销毁。
	if rows, err := d.FailStrandedExecutingDeleteApprovals(ctx, time.Now().Add(-2*time.Hour), 0); err != nil || len(rows) != 0 {
		t.Fatalf("到期前 executing 不得被处置: %d %v", len(rows), err)
	}
	if statusOf(execDue.ID) != string(DeleteApprovalExecuting) || statusOf(execLive.ID) != string(DeleteApprovalExecuting) {
		t.Fatalf("到期前 executing 应保持 executing: %s / %s", statusOf(execDue.ID), statusOf(execLive.ID))
	}
	if rows, err := d.FailStrandedExecutingDeleteApprovals(ctx, time.Now(), 0); err != nil || len(rows) != 1 || rows[0].ID != execDue.ID {
		t.Fatalf("到期 executing 应恰翻 1 行: %d %v", len(rows), err)
	}
	if statusOf(execDue.ID) != string(DeleteApprovalFailed) {
		t.Fatalf("到期 executing 应翻 failed: %s", statusOf(execDue.ID))
	}
	if statusOf(execLive.ID) != string(DeleteApprovalExecuting) {
		t.Fatalf("未到期 executing 不得被处置: %s", statusOf(execLive.ID))
	}
	assertCredentialDestroyed(t, d, execDue.ID, string(DeleteApprovalCredentialDestroyedFailed))

	// ③ 幂等：再跑一轮两条都返回空集（已翻面的不再被选中）。
	if rows, err := d.ExpireQueuedDeleteApprovals(ctx, time.Now(), 0); err != nil || len(rows) != 0 {
		t.Fatalf("重复处置 queued 应幂等: %d %v", len(rows), err)
	}
	if rows, err := d.FailStrandedExecutingDeleteApprovals(ctx, time.Now(), 0); err != nil || len(rows) != 0 {
		t.Fatalf("重复处置 executing 应幂等: %d %v", len(rows), err)
	}

	// ④ 非法边仍被转移表拒（滞留处置不得成为通用旁路）。
	if _, err := d.flipStrandedDeleteApprovals(ctx, time.Now(), 0,
		DeleteApprovalPending, DeleteApprovalConsumed, DeleteApprovalCredentialDestroyedManual); !errors.Is(err, ErrDeleteApprovalIllegalTransition) {
		t.Fatalf("非法边必须被拒: %v", err)
	}
}

// TestDeleteApprovalStatesSchemaIdempotent 钉迁移幂等与约束面：重复应用不报错、
// 约束已含八值、表外 status 被拒（23514）、已就位时不重排约束。
func TestDeleteApprovalStatesSchemaIdempotent(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	deleteApprovalStatesSchemaReady.Delete(d.DB)
	if err := d.EnsureDeleteApprovalStatesSchema(); err != nil {
		t.Fatalf("首次应用 DDL: %v", err)
	}
	deleteApprovalStatesSchemaReady.Delete(d.DB)
	if err := d.EnsureDeleteApprovalStatesSchema(); err != nil {
		t.Fatalf("重复应用 DDL 应幂等: %v", err)
	}
	var def string
	if err := d.QueryRow(
		`SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
		  WHERE c.conrelid = 'delete_approvals'::regclass AND c.contype='c'
		    AND pg_get_constraintdef(c.oid) ILIKE '%status%'`).Scan(&def); err != nil {
		t.Fatalf("读状态约束定义: %v", err)
	}
	for _, want := range []string{"queued", "executing", "failed", "pending", "consumed"} {
		if !strings.Contains(def, want) {
			t.Fatalf("状态约束应含 %q: %s", want, def)
		}
	}
	// 表外状态被约束拒。
	taskID := openDeleteApprovalTask(t, d)
	row, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/states-schema"}`))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET status='bogus' WHERE id=$1`, row.ID); err == nil {
		t.Fatal("表外 status 应被 CHECK 拒")
	}
	// 新三值可写（八值约束在位）。
	if _, err := d.ExecContext(ctx, `UPDATE delete_approvals SET status='queued' WHERE id=$1`, row.ID); err != nil {
		t.Fatalf("queued 应可写: %v", err)
	}
}

// ── AUTO-50：值级脱敏验收 ───────────────────────────────────────────────
//
// 夹具纪律：所有「秘密」都是一眼假的占位（EXAMPLE-NOT-A-SECRET 及其变体），
// 不写任何形似真实的凭据。

// TestRedactStringSecretsCoversValueLevelShapes 钉住值级脱敏覆盖的八类形状：
// 命中即整段替换为统一标记，且**不可逆**（输出里不留秘密的任何前缀）。
func TestRedactStringSecretsCoversValueLevelShapes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // 空串=只断言「原值不残留 + 有标记」
	}{
		{name: "命令行内联等号", in: "rm -f /tmp/x --password=EXAMPLE-NOT-A-SECRET", want: "rm -f /tmp/x --password=[REDACTED]"},
		{name: "命令行内联空格", in: "curl --token EXAMPLE-NOT-A-SECRET https://example.com", want: "curl --token [REDACTED] https://example.com"},
		{name: "环境变量形", in: "TOKEN=EXAMPLE-NOT-A-SECRET", want: "TOKEN=[REDACTED]"},
		{name: "export 环境变量形", in: "export API_KEY=EXAMPLE-NOT-A-SECRET", want: "export API_KEY=[REDACTED]"},
		{name: "URL 内嵌口令", in: "https://user:EXAMPLE-NOT-A-SECRET@example.com/x", want: "https://user:[REDACTED]@example.com/x"},
		{name: "Bearer 授权头", in: "Authorization: Bearer EXAMPLE-NOT-A-SECRET", want: "Authorization: Bearer [REDACTED]"},
		{name: "JWT 三段", in: "eyJEXAMPLE-NOT-A-SECRET.eyJEXAMPLE-NOT-A-SECRET.EXAMPLE-NOT-A-SECRET"},
		{name: "私钥块", in: "-----BEGIN EXAMPLE PRIVATE KEY-----\nEXAMPLE-NOT-A-SECRET\n-----END EXAMPLE PRIVATE KEY-----"},
		{name: "已知凭据前缀 ghp_", in: "ghp_EXAMPLENOTASECRET0000"},
		{name: "已知凭据前缀 sk-", in: "sk-EXAMPLE-NOT-A-SECRET-0000"},
		{name: "已知凭据前缀 AKIA", in: "AKIAEXAMPLENOTASECRET"},
		{name: "裸高熵串", in: "EXAMPLE-NOT-A-SECRET-abcdefghijklmnop"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redactStringSecrets(c.in)
			if strings.Contains(got, "EXAMPLE-NOT-A-SECRET") || strings.Contains(got, "EXAMPLENOTASECRET") {
				t.Fatalf("值内嵌秘密必须被脱敏: in=%q got=%q", c.in, got)
			}
			if strings.Contains(got, "EXAM") {
				t.Fatalf("脱敏必须不可逆（不得保留秘密前缀）: got=%q", got)
			}
			if !strings.Contains(got, redactedMarker) {
				t.Fatalf("脱敏后必须带统一标记: got=%q", got)
			}
			if c.want != "" && got != c.want {
				t.Fatalf("脱敏结果应逐字等于 %q，实际 %q", c.want, got)
			}
		})
	}
}

// TestRedactStringSecretsKeepsBenignIdentifiers 钉住误伤边界：正常长标识符 /
// 哈希 / UUID / 长路径 / 长 URL / 邮箱 / 普通删除命令**一个字节都不许变**。
// 阈值理由见 db/delete_approvals.go 的 highEntropyMin* 常量注释。
func TestRedactStringSecretsKeepsBenignIdentifiers(t *testing.T) {
	benign := []string{
		// 哈希与 UUID：显式排除（标识符不是秘密）
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4",
		"550e8400-e29b-41d4-a716-446655440000",
		// 长路径与长 URL：token 两侧是 / . : ? ⇒ 判定为路径/URL 的一部分
		"/var/lib/artex/workspaces/task-000123/artifacts/2026-12-13/output.json",
		"https://example.com/api/v1/workspaces/task-000123/artifacts?page=2",
		// 长标识符：长度够但熵不够（实测 3.72 / 3.98 / 4.12 < 4.2）
		"delete_approval_credentials_table_v2",
		"my-very-long-identifier-name-1234",
		"workspace-artifacts-2026-12-13-final-v2",
		// 普通删除命令与邮箱
		"rm -rf /tmp/stale-1 /tmp/stale-2",
		"operator@example.com",
	}
	for _, in := range benign {
		if got := redactStringSecrets(in); got != in {
			t.Fatalf("正常标识符/哈希/URL 不得被误伤: in=%q got=%q", in, got)
		}
	}
}

// TestRedactSecretsKeyNameRedactionNotRegressed 钉住既有键名脱敏不回归，且值级
// 脱敏与键名脱敏叠加生效（键名脱敏后的值不再走值级规则）。
func TestRedactSecretsKeyNameRedactionNotRegressed(t *testing.T) {
	out, err := redactSecrets(json.RawMessage(`{"path":"/tmp/secret.txt","api_key":"RAW-API-KEY","nested":{"token":"RAW-TOKEN"},"command":"rm -f /tmp/x --password=EXAMPLE-NOT-A-SECRET"}`))
	if err != nil {
		t.Fatalf("脱敏不应报错: %v", err)
	}
	s := string(out)
	for _, leak := range []string{"RAW-API-KEY", "RAW-TOKEN", "EXAMPLE-NOT-A-SECRET"} {
		if strings.Contains(s, leak) {
			t.Fatalf("秘密不得残留: %s 仍在 %s", leak, s)
		}
	}
	if !strings.Contains(s, "/tmp/secret.txt") {
		t.Fatalf("非敏感字段应原样保留: %s", s)
	}
	if !strings.Contains(s, "--password=[REDACTED]") {
		t.Fatalf("值级脱敏应与键名脱敏叠加: %s", s)
	}
}

// TestRedactSecretsIsIdempotent 钉住脱敏对已脱敏文本幂等（标记不会被二次改写）。
func TestRedactSecretsIsIdempotent(t *testing.T) {
	once := redactStringSecrets("TOKEN=EXAMPLE-NOT-A-SECRET --password=EXAMPLE-NOT-A-SECRET")
	twice := redactStringSecrets(once)
	if once != twice {
		t.Fatalf("脱敏必须幂等: once=%q twice=%q", once, twice)
	}
}

// TestCreateDeleteApprovalValueLevelRedactionKeepsDigestOnRawInput 钉住两件事：
//  1. 值内嵌秘密**不落库**、也不出现在读面（API 响应面就是这一份）；
//  2. action_digest 仍按**原始入参**计算（sha256(raw)），与脱敏规则无关。
func TestCreateDeleteApprovalValueLevelRedactionKeepsDigestOnRawInput(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)
	raw := json.RawMessage(`{"path":"/tmp/auto50/target.txt","command":"rm -f /tmp/auto50/target.txt --password=EXAMPLE-NOT-A-SECRET","env":"TOKEN=EXAMPLE-NOT-A-SECRET","url":"https://user:EXAMPLE-NOT-A-SECRET@example.com/x","note":"Bearer EXAMPLE-NOT-A-SECRET"}`)
	sum := sha256.Sum256(raw)
	wantDigest := hex.EncodeToString(sum[:])
	row, err := d.CreateDeleteApproval(ctx, DeleteApprovalRequest{
		TaskID:     taskID,
		SessionID:  "sess-auto50",
		ToolName:   "delete_file",
		TargetRefs: []string{"/tmp/auto50/target.txt"},
		Payload:    raw,
		Digest:     wantDigest,
		Reason:     "AUTO-50 值级脱敏验收",
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if row.ActionDigest != wantDigest {
		t.Fatalf("digest 必须仍按原始入参计算: want=%s got=%s", wantDigest, row.ActionDigest)
	}
	if strings.Contains(string(row.ActionPayload), "EXAMPLE-NOT-A-SECRET") {
		t.Fatalf("值内嵌秘密不得落库: %s", string(row.ActionPayload))
	}
	if !strings.Contains(string(row.ActionPayload), "/tmp/auto50/target.txt") {
		t.Fatalf("非敏感字段应原样保留: %s", string(row.ActionPayload))
	}
	rows, err := d.ListDeleteApprovals(ctx, string(DeleteApprovalPending))
	if err != nil {
		t.Fatalf("查台账: %v", err)
	}
	var read *DeleteApproval
	for _, r := range rows {
		if r.ID == row.ID {
			read = r
		}
	}
	if read == nil {
		t.Fatal("读面应含新审批")
	}
	if read.ActionDigest != wantDigest {
		t.Fatalf("读面 digest 必须与建单一致: %s", read.ActionDigest)
	}
	if strings.Contains(string(read.ActionPayload), "EXAMPLE-NOT-A-SECRET") {
		t.Fatalf("读面（API 响应面）不得含值内嵌秘密: %s", string(read.ActionPayload))
	}
}
