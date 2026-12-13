package db

// 删除审批回放凭证的验收用例（AUTO-56 / 0.18.25）。钉住的是承诺：
//   - 建单写入凭证 → 读取还原**原始入参**（含被脱敏掉的字段），台账 action_payload
//     的脱敏行为不变；库里只有密文；
//   - consumed / denied / expired 三种终态翻面后凭证被销毁（密文 NULL、不可恢复），
//     重复销毁幂等；
//   - 过期凭证不可读；凭证 expires_at 不晚于审批 expires_at；
//   - 密文挪到另一 approval_id（错 AAD）、篡改、换主密钥一律解不开；
//   - 主密钥不可用：建单仍成功但**无凭证行、无明文落库**，读取 fail-closed；
//   - AUTO-46/AUTO-47 语义不回归：核销仍是单条原子全绑定，失败的核销不销毁凭证，
//     过期单仍不可批准。

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// credentialReq 造一条带 secret 形键的建单请求（digest 随 marker 变化 ⇒ 互不合并）。
func credentialReq(taskID int64, marker string) DeleteApprovalRequest {
	r := deleteApprovalReq(taskID,
		`{"path":"/tmp/cred-`+marker+`.txt","api_key":"RAW-API-`+marker+`","nested":{"token":"RAW-TOKEN-`+marker+`"}}`)
	r.TargetRefs = []string{"/tmp/cred-" + marker + ".txt"}
	return r
}

// withOtherMasterKey 换一把**不同**的主密钥（换密钥后旧密文必须解不开）。
func withOtherMasterKey(t *testing.T) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master-other.key")
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(200 - i)
	}
	if err := os.WriteFile(p, []byte(hex.EncodeToString(raw)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}

// credentialCipher 读凭证行的密文与销毁态（测试观测用，不打印内容）。
func credentialCipher(t *testing.T, d *DB, approvalID string) (cipher *string, destroyedAt *time.Time, reason string) {
	t.Helper()
	if err := d.QueryRow(
		`SELECT ciphertext, destroyed_at, destroy_reason
		   FROM delete_approval_credentials WHERE approval_id=$1`, approvalID).
		Scan(&cipher, &destroyedAt, &reason); err != nil {
		t.Fatalf("读凭证行: %v", err)
	}
	return cipher, destroyedAt, reason
}

// assertCredentialDestroyed 钉「销毁后不可读、密文不可恢复、原因留痕」。
func assertCredentialDestroyed(t *testing.T, d *DB, approvalID, wantReason string) {
	t.Helper()
	if _, err := d.DeleteApprovalReplayCredential(context.Background(), approvalID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("销毁后读取必须报错（fail-closed），得到 %v", err)
	}
	cipher, destroyedAt, reason := credentialCipher(t, d, approvalID)
	if cipher != nil {
		t.Fatal("销毁后密文必须为 NULL（不可恢复、不留明文）")
	}
	if destroyedAt == nil {
		t.Fatal("销毁必须记时间")
	}
	if reason != wantReason {
		t.Fatalf("销毁原因应为 %s，得到 %s", wantReason, reason)
	}
}

// 建单写入凭证 → 读取还原原始入参（含被脱敏字段）；台账脱敏口径不变；库里只有密文。
func TestDeleteApprovalCredentialStoresRawPayload(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	req := credentialReq(taskID, "rt")
	row, err := d.CreateDeleteApproval(ctx, req)
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	// 台账 action_payload 仍是脱敏后的（口径不变，AUTO-50 范围）。
	if !strings.Contains(string(row.ActionPayload), "[REDACTED]") ||
		strings.Contains(string(row.ActionPayload), "RAW-API-rt") {
		t.Fatalf("台账 payload 脱敏行为不得改变: %s", string(row.ActionPayload))
	}
	// 凭证读回来是**原始入参**。
	got, err := d.DeleteApprovalReplayCredential(ctx, row.ID)
	if err != nil {
		t.Fatalf("读凭证: %v", err)
	}
	if string(got) != string(req.Payload) {
		t.Fatalf("凭证应还原原始入参（含被脱敏字段），得到 %s", string(got))
	}
	// 库里只有密文，且凭证不晚于审批。
	var cipher string
	var credExp, apprExp time.Time
	if err := d.QueryRowContext(ctx,
		`SELECT c.ciphertext, c.expires_at, a.expires_at
		   FROM delete_approval_credentials c JOIN delete_approvals a ON a.id = c.approval_id
		  WHERE c.approval_id = $1`, row.ID).Scan(&cipher, &credExp, &apprExp); err != nil {
		t.Fatalf("读凭证行: %v", err)
	}
	if cipher == "" || strings.Contains(cipher, "RAW-API-rt") || strings.Contains(cipher, "RAW-TOKEN-rt") {
		t.Fatal("凭证列必须是密文且不含原始入参明文")
	}
	if credExp.After(apprExp) {
		t.Fatalf("凭证不得比审批活得久: 凭证=%v 审批=%v", credExp, apprExp)
	}
	// 批准不销毁凭证（回放执行器在 approved 态取用）。
	if err := d.ApproveDelete(ctx, row.ID, "operator-1"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, row.ID); err != nil {
		t.Fatalf("批准不应销毁凭证: %v", err)
	}
}

// consumed / denied / expired 三种终态翻面后凭证被销毁；重复销毁幂等。
func TestDeleteApprovalCredentialDestroyedOnTerminalStates(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	// ① consumed
	rowC, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "c"))
	if err != nil {
		t.Fatalf("建审批 consumed: %v", err)
	}
	if err := d.ApproveDelete(ctx, rowC.ID, "operator-1"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	// AUTO-57：核销前置状态是 executing —— 批准与核销之间补「入队 + 认领」建态前置
	// （本卡裁决允许的改动；AUTO-56 的断言与语义不变）。
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, rowC.ID, "operator-1"); err != nil || !enq {
		t.Fatalf("入队: enqueued=%v err=%v", enq, err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, rowC.ID); err != nil {
		t.Fatalf("认领: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, rowC.ID, bindOf(rowC, taskID)); err != nil {
		t.Fatalf("核销: %v", err)
	}
	assertCredentialDestroyed(t, d, rowC.ID, string(DeleteApprovalCredentialDestroyedConsumed))

	// ② denied
	rowD, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "d"))
	if err != nil {
		t.Fatalf("建审批 denied: %v", err)
	}
	if err := d.DenyDelete(ctx, rowD.ID, "operator-2", "目标不对"); err != nil {
		t.Fatalf("驳回: %v", err)
	}
	assertCredentialDestroyed(t, d, rowD.ID, string(DeleteApprovalCredentialDestroyedDenied))

	// ③ expired（单条翻面）
	rowE, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := credentialReq(taskID, "e")
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批 expired: %v", err)
	}
	flipped, err := d.ExpireDeleteApprovalIfDue(ctx, rowE.ID)
	if err != nil || !flipped {
		t.Fatalf("过期翻面应成功: %v %v", flipped, err)
	}
	assertCredentialDestroyed(t, d, rowE.ID, string(DeleteApprovalCredentialDestroyedExpired))

	// ④ 幂等：重复销毁不改写首次时间与原因；对不存在的凭证销毁也成功。
	_, firstAt, firstReason := credentialCipher(t, d, rowC.ID)
	if err := d.DestroyDeleteApprovalCredential(ctx, rowC.ID, DeleteApprovalCredentialDestroyedManual); err != nil {
		t.Fatalf("重复销毁应幂等: %v", err)
	}
	_, secondAt, secondReason := credentialCipher(t, d, rowC.ID)
	if firstAt == nil || secondAt == nil || !secondAt.Equal(*firstAt) || secondReason != firstReason {
		t.Fatal("重复销毁不得改写首次销毁时间与原因")
	}
	if err := d.DestroyDeleteApprovalCredential(ctx, "00000000-0000-0000-0000-000000000000",
		DeleteApprovalCredentialDestroyedManual); err != nil {
		t.Fatalf("对不存在的凭证销毁应幂等成功: %v", err)
	}
}

// 批量过期扫描同样销毁凭证（与翻面同语句）。
func TestDeleteApprovalCredentialDestroyedOnBulkSweep(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	row, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := credentialReq(taskID, "sweep")
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	flipped, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("批量翻面: %v", err)
	}
	found := false
	for _, p := range flipped {
		if p.ID == row.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("本次翻面结果应含该审批")
	}
	assertCredentialDestroyed(t, d, row.ID, string(DeleteApprovalCredentialDestroyedExpired))
}

// 过期凭证不可读（建单即过期 + 事后把凭证 TTL 拨到过去两种形态）。
func TestDeleteApprovalCredentialExpiredUnreadable(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	past, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := credentialReq(taskID, "past")
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, past.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("过期凭证必须不可读，得到 %v", err)
	}

	live, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "live"))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, live.ID); err != nil {
		t.Fatalf("未过期凭证应可读: %v", err)
	}
	if _, err := d.ExecContext(ctx,
		`UPDATE delete_approval_credentials SET expires_at = now() - interval '1 second' WHERE approval_id=$1`,
		live.ID); err != nil {
		t.Fatalf("拨凭证 TTL: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, live.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("TTL 到期后必须不可读，得到 %v", err)
	}
}

// 密文挪到另一 approval_id（错 AAD）、篡改、换主密钥一律解不开。
func TestDeleteApprovalCredentialAADBindingAndTamper(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	rowA, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "a"))
	if err != nil {
		t.Fatalf("建审批 A: %v", err)
	}
	rowB, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "b"))
	if err != nil {
		t.Fatalf("建审批 B: %v", err)
	}
	cipherA, _, _ := credentialCipher(t, d, rowA.ID)
	cipherB, _, _ := credentialCipher(t, d, rowB.ID)
	if cipherA == nil || cipherB == nil {
		t.Fatal("两单都应有凭证密文")
	}

	// ① 挪密文：A 的密文写进 B 的行（approval_id 不变）⇒ AAD 不匹配，解不开。
	if _, err := d.ExecContext(ctx,
		`UPDATE delete_approval_credentials SET ciphertext = $2 WHERE approval_id = $1`,
		rowB.ID, *cipherA); err != nil {
		t.Fatalf("挪密文: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, rowB.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("错 AAD 必须解不开，得到 %v", err)
	}
	// 还原 B 自己的密文后应可读（确认失败来自 AAD 而不是别的）。
	if _, err := d.ExecContext(ctx,
		`UPDATE delete_approval_credentials SET ciphertext = $2 WHERE approval_id = $1`,
		rowB.ID, *cipherB); err != nil {
		t.Fatalf("还原密文: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, rowB.ID); err != nil {
		t.Fatalf("还原后应可读: %v", err)
	}

	// ② 篡改密文：翻转一个字节 ⇒ 解不开。
	raw, err := base64.StdEncoding.DecodeString(*cipherB)
	if err != nil || len(raw) == 0 {
		t.Fatalf("密文应为合法 base64: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF
	if _, err := d.ExecContext(ctx,
		`UPDATE delete_approval_credentials SET ciphertext = $2 WHERE approval_id = $1`,
		rowB.ID, base64.StdEncoding.EncodeToString(raw)); err != nil {
		t.Fatalf("写篡改密文: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, rowB.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("篡改密文必须解不开，得到 %v", err)
	}

	// ③ 换主密钥：还原密文后换一把密钥 ⇒ 解不开。
	if _, err := d.ExecContext(ctx,
		`UPDATE delete_approval_credentials SET ciphertext = $2 WHERE approval_id = $1`,
		rowB.ID, *cipherB); err != nil {
		t.Fatalf("还原密文: %v", err)
	}
	withOtherMasterKey(t)
	if _, err := d.DeleteApprovalReplayCredential(ctx, rowB.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("换主密钥后必须解不开，得到 %v", err)
	}
}

// 主密钥不可用：建单仍成功、无凭证行、无明文落库；读取 fail-closed；严格写入口报错。
func TestDeleteApprovalCredentialWithoutMasterKey(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	// ① 未配置主密钥。
	t.Setenv("ARTEX_MASTER_KEY_FILE", "")
	row, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "nokey"))
	if err != nil {
		t.Fatalf("主密钥不可用时建单仍应成功: %v", err)
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT count(*) FROM delete_approval_credentials WHERE approval_id=$1`, row.ID).Scan(&n); err != nil {
		t.Fatalf("查凭证行: %v", err)
	}
	if n != 0 {
		t.Fatal("主密钥不可用时不得写凭证行（更不得降级为明文）")
	}
	if strings.Contains(string(row.ActionPayload), "RAW-API-nokey") {
		t.Fatal("台账不得出现原始入参明文")
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, row.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("无凭证时读取必须 fail-closed，得到 %v", err)
	}
	if err := d.SaveDeleteApprovalCredential(ctx, row.ID, json.RawMessage(`{"a":1}`)); err == nil {
		t.Fatal("严格写入口在主密钥不可用时必须报错")
	}

	// ② 配置了但读不到（读取失败同样是「不可用」，不降级）。
	t.Setenv("ARTEX_MASTER_KEY_FILE", filepath.Join(t.TempDir(), "missing.key"))
	row2, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "badkey"))
	if err != nil {
		t.Fatalf("主密钥读取失败时建单仍应成功: %v", err)
	}
	if err := d.QueryRowContext(ctx,
		`SELECT count(*) FROM delete_approval_credentials WHERE approval_id=$1`, row2.ID).Scan(&n); err != nil {
		t.Fatalf("查凭证行: %v", err)
	}
	if n != 0 {
		t.Fatal("主密钥读取失败时不得写凭证行")
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, row2.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("无凭证时读取必须 fail-closed，得到 %v", err)
	}
}

// 迁移幂等：清掉就位标记后连跑两次 DDL 不报错。
func TestDeleteApprovalCredentialSchemaIdempotent(t *testing.T) {
	d := openTestDB(t)
	deleteApprovalCredentialsSchemaReady.Delete(d.DB)
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		t.Fatalf("首次应用 DDL: %v", err)
	}
	deleteApprovalCredentialsSchemaReady.Delete(d.DB)
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		t.Fatalf("重复应用 DDL 应幂等: %v", err)
	}
}

// AUTO-46/AUTO-47 不回归：失败的核销不销毁凭证；过期单仍不可批准；正确核销才销毁。
func TestDeleteApprovalCredentialSurvivesFailedConsume(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	row, err := d.CreateDeleteApproval(ctx, credentialReq(taskID, "fail"))
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	if err := d.ApproveDelete(ctx, row.ID, "operator-1"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	// AUTO-57：核销前置状态是 executing —— 批准与核销之间补「入队 + 认领」建态前置
	// （本卡裁决允许的改动；AUTO-56 的断言与语义不变）。
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, row.ID, "operator-1"); err != nil || !enq {
		t.Fatalf("入队: enqueued=%v err=%v", enq, err)
	}
	if _, err := d.ClaimDeleteApprovalForExecution(ctx, row.ID); err != nil {
		t.Fatalf("认领: %v", err)
	}
	bad := bindOf(row, taskID)
	bad.Digest = "wrong-digest"
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bad); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("绑定失配核销应业务失败: %v", err)
	}
	if _, err := d.DeleteApprovalReplayCredential(ctx, row.ID); err != nil {
		t.Fatalf("核销失败不得销毁凭证: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); err != nil {
		t.Fatalf("正确核销: %v", err)
	}
	assertCredentialDestroyed(t, d, row.ID, string(DeleteApprovalCredentialDestroyedConsumed))

	// 过期单仍不可批准（AUTO-46），且批准被拒不得改状态。
	expired, err := d.CreateDeleteApproval(ctx, func() DeleteApprovalRequest {
		r := credentialReq(taskID, "exp")
		r.ExpiresIn = -time.Second
		return r
	}())
	if err != nil {
		t.Fatalf("建过期审批: %v", err)
	}
	if err := d.ApproveDelete(ctx, expired.ID, "operator-1"); !errors.Is(err, ErrDeleteApprovalExpired) {
		t.Fatalf("过期单批准应按过期拒绝: %v", err)
	}
	if got, gerr := d.DeleteApprovalByID(ctx, expired.ID); gerr != nil || got == nil || got.Status != string(DeleteApprovalPending) {
		t.Fatalf("被拒的批准不得改状态: %v %+v", gerr, got)
	}
}
