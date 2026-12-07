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
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, row.ActionDigest, taskID); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("pending 态核销应业务失败: %v", err)
	}

	// ④ 核销三重失配：digest 失配 / 跨任务 / 不存在的 id。
	if err = d.ApproveDelete(ctx, row.ID, "operator-1"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, "wrong-digest", taskID); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("digest 失配核销应业务失败: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, row.ActionDigest, taskID+999999); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("跨任务核销应业务失败: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, "00000000-0000-0000-0000-000000000000", row.ActionDigest, taskID); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("不存在的审批核销应业务失败: %v", err)
	}

	// ⑤ 正确核销：consumed；重复核销 → 业务失败（一次性）。
	consumed, err := d.ConsumeDeleteApproval(ctx, row.ID, row.ActionDigest, taskID)
	if err != nil || consumed.Status != string(DeleteApprovalConsumed) || consumed.ConsumedAt == nil {
		t.Fatalf("核销应翻 consumed: %v %+v", err, consumed)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row.ID, row.ActionDigest, taskID); !errors.Is(err, ErrDeleteApprovalInvalid) {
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
	if _, err = d.ConsumeDeleteApproval(ctx, row2.ID, row2.ActionDigest, taskID); !errors.Is(err, ErrDeleteApprovalInvalid) {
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

	// ⑦ 过期流：过期 pending 被 ExpireDeleteApprovals 翻面；过期已批准的
	// 核销也业务失败。
	row3, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/c"}`)
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批3: %v", err)
	}
	n, err := d.ExpireDeleteApprovals(ctx, time.Now())
	if err != nil || n < 1 {
		t.Fatalf("过期翻面应至少 1 行: n=%d err=%v", n, err)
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
	row4, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := deleteApprovalReq(taskID, `{"path":"/tmp/d"}`)
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批4: %v", err)
	}
	if err = d.ApproveDelete(ctx, row4.ID, "operator-1"); err != nil {
		t.Fatalf("批准4: %v", err)
	}
	if _, err = d.ConsumeDeleteApproval(ctx, row4.ID, row4.ActionDigest, taskID); !errors.Is(err, ErrDeleteApprovalInvalid) {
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
