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
	}
}

// deleteApprovalReq 是测试用最小请求。
func deleteApprovalReq(taskID int64, payload string) DeleteApprovalRequest {
	return DeleteApprovalRequest{
		TaskID:     taskID,
		SessionID:  "sess-del-1",
		ToolName:   "delete_file",
		TargetRefs: []string{"/tmp/secret.txt"},
		Payload:    json.RawMessage(payload),
		Digest:     "digest-" + payload,
		Reason:     "测试删除",
	}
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
	if err != nil || got == nil || got.Status != string(DeleteApprovalApproved) || got.ConsumedAt != nil {
		t.Fatalf("失配核销不得改台账: %v %+v", err, got)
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
	// 范围变更（撤销/新增都算：触发器按行变更抬版本）。
	bumpScopeForApproval(t, d, taskID, "sv-change.example")

	// ① 旧审批核销被拒，且凭证不被消耗。
	if _, err := d.ConsumeDeleteApproval(ctx, stale.ID, bindOf(stale, taskID)); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("范围变更后旧审批核销应凭证无效: %v", err)
	}
	got, err := d.DeleteApprovalByID(ctx, stale.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalApproved) || got.ConsumedAt != nil {
		t.Fatalf("被拒的核销不得改动台账（凭证不消耗）: %v %+v", err, got)
	}

	// ② 范围变更后重新审批的新单照常核销成功。
	fresh, err := d.CreateDeleteApproval(ctx, deleteApprovalReq(taskID, `{"path":"/tmp/sv-fresh"}`))
	if err != nil {
		t.Fatalf("建新审批: %v", err)
	}
	if err = d.ApproveDelete(ctx, fresh.ID, "operator-sv"); err != nil {
		t.Fatalf("批准新审批: %v", err)
	}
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
		   WHERE id=$1 AND status='approved' AND task_id=$2 AND tool_name=$3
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
	if err != nil || got == nil || got.Status != string(DeleteApprovalApproved) || got.ConsumedAt != nil {
		t.Fatalf("被拒核销不得改动台账: %v %+v", err, got)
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
