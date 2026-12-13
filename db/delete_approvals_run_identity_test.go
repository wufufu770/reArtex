package db

// AUTO-59（0.18.38）「建单侧运行面身份绑定」——存储面（A59-1）验收用例。
//
// 钉住的是**承诺**，不是实现细节：
//   T1  建单写入三列：结构体三字段与入参逐字相同，库内三列非 NULL 且逐字一致；
//   T2  建单 fail-closed ×4（agent_key="" / intent_id=0 / intent_id<0 /
//       working_dir=""）：报错且**不落行**（count 前后相等）；
//   T3  核销**十一面**逐面 tamper：表驱动 11 例，每例只改一面 ⇒ 0 行 +
//       ErrDeleteApprovalInvalid，且 11 例的错误文案**逐字相同**（不指认哪一面）；
//   T7  存量行（三列 NULL，建列之前的老单）：核销 0 行；读面折成零值；到期翻
//       expired 正常（存量单靠既有过期扫描收口，不回填、不迁移）；
//   T10 在途合并隔离：同 task+digest、不同身份 ⇒ **各建一单**；同身份 ⇒ 复用
//       （A 意图的在途单不得被 B 意图借走）；
//   T12 AUTO-56 不受影响：建单仍写密文、核销同语句销毁、A 行密文挪到 B 行解不开
//       （AAD 未变）、**身份列变化不影响解密**（身份未进 AAD）；
//   T15 读面一致：deleteApprovalColumns 与 scanDeleteApproval 列序对账；
//       ListDeleteApprovals 返回三字段。
//   并发首启：整段 DDL 多连接并发跑（列幂等）+ 42710（duplicate_object）捕获路径实跑。
//
// 库纪律：ARTEX_PG_DSN 由 TestMain 指到派生测试库（artex_test_<pkg>），绝不触碰
// 现役运行库 artex；不含任何形似真实的凭据。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ridReq 造一条带显式运行面身份的最小建单请求（digest 随 marker 变化 ⇒ 互不合并）。
func ridReq(taskID int64, marker, agentKey string, intentID int64, workingDir string) DeleteApprovalRequest {
	r := deleteApprovalReq(taskID, `{"path":"/tmp/rid-`+marker+`"}`)
	r.TargetRefs = []string{"/tmp/rid-" + marker}
	r.Digest = "digest-rid-" + marker
	r.AgentKey = agentKey
	r.IntentID = intentID
	r.WorkingDir = workingDir
	return r
}

// ridClaim 建单 → 入队 → 认领，返回处于 executing 的行（核销的前置状态）。
func ridClaim(t *testing.T, d *DB, req DeleteApprovalRequest) *DeleteApproval {
	t.Helper()
	ctx := context.Background()
	row, err := d.CreateDeleteApproval(ctx, req)
	if err != nil {
		t.Fatalf("建单（%s/%d/%s）: %v", req.AgentKey, req.IntentID, req.WorkingDir, err)
	}
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, row.ID, "operator-rid"); err != nil || !enq {
		t.Fatalf("入队: enqueued=%v err=%v", enq, err)
	}
	claimed, err := d.ClaimDeleteApprovalForExecution(ctx, row.ID)
	if err != nil {
		t.Fatalf("认领: %v", err)
	}
	return claimed
}

// ridExec 直接执行一条测试用 SQL（造存量行 / 改台账 / 挪密文）。
func ridExec(t *testing.T, d *DB, q string, args ...any) {
	t.Helper()
	if _, err := d.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("执行 %q: %v", q, err)
	}
}

// ridConstraintInfo 读运行面身份约束的「在位数 / 是否已校验」。
func ridConstraintInfo(t *testing.T, d *DB) (n int, validated bool) {
	t.Helper()
	var nv int
	var convalidated bool
	if err := d.QueryRow(
		`SELECT count(*), COALESCE(bool_and(c.convalidated), false)
		   FROM pg_constraint c
		  WHERE c.conrelid = 'delete_approvals'::regclass
		    AND c.conname  = 'delete_approvals_run_identity_binding'`,
	).Scan(&nv, &convalidated); err != nil {
		t.Fatalf("读运行面身份约束: %v", err)
	}
	return nv, convalidated
}

// ── T1 + T15：建单写入三列 / 读面一致 ─────────────────────────────────────

func TestDeleteApprovalRunIdentityWrittenOnCreate(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	req := ridReq(taskID, "t1", "worker", 42, "/work/intent-42")
	row, err := d.CreateDeleteApproval(ctx, req)
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	// 返回行与入参**逐字**相同。
	if row.AgentKey != req.AgentKey || row.IntentID != req.IntentID || row.WorkingDir != req.WorkingDir {
		t.Fatalf("返回行身份三面应与入参逐字相同: got=(%q,%d,%q) want=(%q,%d,%q)",
			row.AgentKey, row.IntentID, row.WorkingDir, req.AgentKey, req.IntentID, req.WorkingDir)
	}
	// 库内三列非 NULL 且逐字一致（NULL 会让核销永远失配，所以「非 NULL」是硬要求）。
	var agentKey, workingDir sql.NullString
	var intentID sql.NullInt64
	if err := d.QueryRowContext(ctx,
		`SELECT agent_key, intent_id, working_dir FROM delete_approvals WHERE id=$1`, row.ID).
		Scan(&agentKey, &intentID, &workingDir); err != nil {
		t.Fatalf("读落库身份三面: %v", err)
	}
	if !agentKey.Valid || !intentID.Valid || !workingDir.Valid {
		t.Fatalf("新建单的身份三列必须非 NULL: agentValid=%v intentValid=%v dirValid=%v",
			agentKey.Valid, intentID.Valid, workingDir.Valid)
	}
	if agentKey.String != req.AgentKey || intentID.Int64 != req.IntentID || workingDir.String != req.WorkingDir {
		t.Fatalf("落库身份三面应与入参逐字相同: got=(%q,%d,%q) want=(%q,%d,%q)",
			agentKey.String, intentID.Int64, workingDir.String, req.AgentKey, req.IntentID, req.WorkingDir)
	}

	// T15：列序与扫描一致 —— deleteApprovalColumns 的字段序列必须与扫描顺序对账
	// （最后三列恰是身份三面；顺序错位会静默取错值）。
	want := []string{
		"id", "task_id", "session_id", "tool_name", "target_refs", "action_payload",
		"action_digest", "reason", "status", "requested_at", "expires_at",
		"approved_by", "approved_at", "consumed_at", "result_summary", "scope_version",
		"agent_key", "intent_id", "working_dir",
	}
	got := strings.Split(strings.ReplaceAll(deleteApprovalColumns, "\n", " "), ",")
	if len(got) != len(want) {
		t.Fatalf("读面列数应 %d（got=%d）: %v", len(want), len(got), got)
	}
	for i, w := range want {
		if strings.TrimSpace(got[i]) != w {
			t.Fatalf("读面第 %d 列应是 %q，得到 %q（列序错位 ⇒ 扫描取错值）", i, w, strings.TrimSpace(got[i]))
		}
	}

	// T15：ListDeleteApprovals 返回三字段。
	list, err := d.ListDeleteApprovals(ctx, string(DeleteApprovalPending))
	if err != nil {
		t.Fatalf("查台账: %v", err)
	}
	var read *DeleteApproval
	for _, r := range list {
		if r.ID == row.ID {
			read = r
		}
	}
	if read == nil {
		t.Fatal("台账应含新审批")
	}
	if read.AgentKey != req.AgentKey || read.IntentID != req.IntentID || read.WorkingDir != req.WorkingDir {
		t.Fatalf("读面三字段应与建单一致: got=(%q,%d,%q)", read.AgentKey, read.IntentID, read.WorkingDir)
	}
}

// ── T2：建单 fail-closed ×4 ───────────────────────────────────────────────

func TestCreateDeleteApprovalRunIdentityFailClosed(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	rows := func() int {
		t.Helper()
		var n int
		if err := d.QueryRowContext(ctx,
			`SELECT count(*) FROM delete_approvals WHERE task_id=$1`, taskID).Scan(&n); err != nil {
			t.Fatalf("读台账行数: %v", err)
		}
		return n
	}
	before := rows()

	cases := []struct {
		name   string
		mutate func(*DeleteApprovalRequest)
	}{
		{"agent_key 为空", func(r *DeleteApprovalRequest) { r.AgentKey = "" }},
		{"intent_id = 0", func(r *DeleteApprovalRequest) { r.IntentID = 0 }},
		{"intent_id < 0", func(r *DeleteApprovalRequest) { r.IntentID = -7 }},
		{"working_dir 为空", func(r *DeleteApprovalRequest) { r.WorkingDir = "" }},
	}
	for _, tc := range cases {
		req := ridReq(taskID, "t2", "worker", 9, "/work/intent-9")
		tc.mutate(&req)
		if _, err := d.CreateDeleteApproval(ctx, req); err == nil {
			t.Fatalf("[%s] 身份不全必须拒建单", tc.name)
		}
	}
	if after := rows(); after != before {
		t.Fatalf("fail-closed 不得留下审批行: %d -> %d", before, after)
	}
}

// ── T3：核销十一面逐面 tamper ─────────────────────────────────────────────

func TestConsumeDeleteApprovalRunIdentityTamper(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	// 十一面 = 核销语句里的十一条条件：task_id / tool_name / session_id /
	// target_refs / action_digest / expires_at / scope_version / agent_key /
	// intent_id / working_dir / status（未经执行器认领）。
	// wantStatus 是该例失配核销后台账应保持的状态（空=executing）。
	cases := []struct {
		name       string
		prepare    func(row *DeleteApproval)      // 改库内行（nil=不改库）
		bind       func(b *DeleteApprovalBinding) // 改核销绑定（nil=用台账值）
		wantStatus string
	}{
		{"换任务", nil, func(b *DeleteApprovalBinding) { b.TaskID = taskID + 999999 }, ""},
		{"换工具", nil, func(b *DeleteApprovalBinding) { b.ToolName = "shell" }, ""},
		{"换会话", nil, func(b *DeleteApprovalBinding) { b.SessionID = "sess-other" }, ""},
		{"换目标值", nil, func(b *DeleteApprovalBinding) { b.TargetRefs = []string{"/tmp/other"} }, ""},
		{"换摘要", nil, func(b *DeleteApprovalBinding) { b.Digest = "digest-other" }, ""},
		{"已过期", func(row *DeleteApproval) {
			ridExec(t, d, `UPDATE delete_approvals SET expires_at = now() - interval '1 second' WHERE id=$1`, row.ID)
		}, nil, ""},
		{"范围已变更", func(row *DeleteApproval) { bumpScopeForApproval(t, d, taskID, "rid-tamper.example") }, nil, ""},
		{"换 lane（agent_key）", nil, func(b *DeleteApprovalBinding) { b.AgentKey = "auditor" }, ""},
		{"换意图（intent_id）", nil, func(b *DeleteApprovalBinding) { b.IntentID = b.IntentID + 1 }, ""},
		{"换目录（working_dir）", nil, func(b *DeleteApprovalBinding) { b.WorkingDir = "/work/other-intent" }, ""},
		{"未经执行器认领", func(row *DeleteApproval) {
			ridExec(t, d, `UPDATE delete_approvals SET status='approved' WHERE id=$1`, row.ID)
		}, nil, string(DeleteApprovalApproved)},
	}

	msgs := map[string]string{}
	for i, tc := range cases {
		row := ridClaim(t, d, ridReq(taskID, "t3-"+strconv.Itoa(i), "worker", 21, "/work/intent-21"))
		if tc.prepare != nil {
			tc.prepare(row)
		}
		bind := bindOf(row, taskID)
		if tc.bind != nil {
			tc.bind(&bind)
		}
		_, err := d.ConsumeDeleteApproval(ctx, row.ID, bind)
		if !errors.Is(err, ErrDeleteApprovalInvalid) {
			t.Fatalf("[%s] 单面失配核销应凭证无效: %v", tc.name, err)
		}
		if !strings.Contains(err.Error(), "凭证无效") {
			t.Fatalf("[%s] 失配文案应是「凭证无效」口径: %v", tc.name, err)
		}
		// 失配核销不得改动台账（状态原样、未消费）。
		wantStatus := tc.wantStatus
		if wantStatus == "" {
			wantStatus = string(DeleteApprovalExecuting)
		}
		if got, gerr := d.DeleteApprovalByID(ctx, row.ID); gerr != nil || got == nil ||
			got.Status != wantStatus || got.ConsumedAt != nil {
			t.Fatalf("[%s] 失配核销不得改动台账（应仍 %s、未消费）: %v %+v", tc.name, wantStatus, gerr, got)
		}
		msgs[tc.name] = err.Error()
	}

	// 文案**不指认哪一面**：11 例（含三条身份面）的错误文本必须逐字相同。
	var first, firstName string
	for name, m := range msgs {
		if first == "" {
			first, firstName = m, name
			continue
		}
		if m != first {
			t.Fatalf("失配文案必须与具体哪一面无关：%q → %q，而 %q → %q", firstName, first, name, m)
		}
	}
	// 反向确认文案没有把身份三面的列名/取值泄出来。
	for _, leak := range []string{"agent_key", "intent_id", "working_dir", "auditor", "/work/other-intent"} {
		if strings.Contains(first, leak) {
			t.Fatalf("失配文案不得泄露绑定面 %q: %s", leak, first)
		}
	}
}

// TestConsumeDeleteApprovalRunIdentityCrossIntent 是本卡的存在理由：同 task、同
// digest、同目录，只有 intent_id（或 agent_key）不同 ⇒ 核销必失败（A 意图的单不得
// 被 B 意图用掉）；三面全同才核销成功。
func TestConsumeDeleteApprovalRunIdentityCrossIntent(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	row := ridClaim(t, d, ridReq(taskID, "cross", "worker", 31, "/work/intent-31"))
	otherIntent := bindOf(row, taskID)
	otherIntent.IntentID = 32
	otherIntent.WorkingDir = "/work/intent-32"
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, otherIntent); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("跨意图核销必须失败（本卡存在理由）: %v", err)
	}
	otherLane := bindOf(row, taskID)
	otherLane.AgentKey = "auditor"
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, otherLane); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("跨 lane 核销必须失败: %v", err)
	}
	if got, err := d.DeleteApprovalByID(ctx, row.ID); err != nil || got == nil ||
		got.Status != string(DeleteApprovalExecuting) {
		t.Fatalf("失配核销不得改动台账（仍 executing）: %v %+v", err, got)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); err != nil {
		t.Fatalf("三面全同应核销成功: %v", err)
	}
}

// ── T7：存量行（三列 NULL） ───────────────────────────────────────────────

func TestDeleteApprovalRunIdentityLegacyNullRows(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	// 直接 SQL 造「建列之前的老单」：不写身份三列（落 NULL）。
	const legacyID = "11111111-2222-3333-4444-555555555555"
	const legacyPendingID = "11111111-2222-3333-4444-666666666666"
	t.Cleanup(func() {
		_, _ = d.ExecContext(context.Background(),
			`DELETE FROM delete_approvals WHERE id IN ($1,$2)`, legacyID, legacyPendingID)
	})
	ridExec(t, d,
		`INSERT INTO delete_approvals
		   (id, task_id, session_id, tool_name, target_refs, action_payload,
		    action_digest, status, expires_at)
		 VALUES ($1,$2,'','delete_file','[]'::jsonb,'{}'::jsonb,'legacy-digest','executing',
		         now() + interval '10 minutes')`, legacyID, taskID)

	// ① 三列 NULL ⇒ 精确相等永不成立 ⇒ 核销 0 行（即使绑定「看起来」是合法身份）。
	bind := DeleteApprovalBinding{
		TaskID: taskID, SessionID: "", ToolName: "delete_file",
		TargetRefs: []string{}, Digest: "legacy-digest",
		AgentKey: "worker", IntentID: 1, WorkingDir: "/work/intent-1",
	}
	if _, err := d.ConsumeDeleteApproval(ctx, legacyID, bind); !errors.Is(err, ErrDeleteApprovalInvalid) {
		t.Fatalf("存量单（三列 NULL）核销必须失败（fail-closed）: %v", err)
	}
	// 台账不动；读面把 NULL 折成零值（结构体保持值类型）。
	got, err := d.DeleteApprovalByID(ctx, legacyID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
		t.Fatalf("被拒核销不得改动存量单: %v %+v", err, got)
	}
	if got.AgentKey != "" || got.IntentID != 0 || got.WorkingDir != "" {
		t.Fatalf("NULL 身份应读成零值: (%q,%d,%q)", got.AgentKey, got.IntentID, got.WorkingDir)
	}

	// ② 到期由既有扫描翻 expired（存量单靠过期收口，不回填、不迁移）。
	ridExec(t, d,
		`INSERT INTO delete_approvals
		   (id, task_id, session_id, tool_name, target_refs, action_payload,
		    action_digest, status, expires_at)
		 VALUES ($1,$2,'','delete_file','[]'::jsonb,'{}'::jsonb,'legacy-due','pending', now())`,
		legacyPendingID, taskID)
	flipped, err := d.ExpireDeleteApprovals(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("翻面过期审批: %v", err)
	}
	hit := false
	for _, row := range flipped {
		if row.ID == legacyPendingID {
			hit = true
		}
	}
	if !hit {
		t.Fatal("到期的存量单必须被既有过期扫描翻 expired")
	}
	expired, err := d.DeleteApprovalByID(ctx, legacyPendingID)
	if err != nil || expired == nil || expired.Status != string(DeleteApprovalExpired) {
		t.Fatalf("存量单应已翻 expired: %v %+v", err, expired)
	}
}

// ── T10：在途合并隔离 ─────────────────────────────────────────────────────

func TestDeleteApprovalRunIdentityMergeIsolation(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	base := ridReq(taskID, "m10", "worker", 51, "/work/intent-51")
	first, err := d.CreateDeleteApproval(ctx, base)
	if err != nil {
		t.Fatalf("建单: %v", err)
	}
	// 同 task + 同 digest + 同 scope_version + **同身份** ⇒ 复用同一单。
	again, err := d.CreateDeleteApproval(ctx, base)
	if err != nil {
		t.Fatalf("重发同身份: %v", err)
	}
	if again.ID != first.ID {
		t.Fatalf("同身份在途单应复用: %s vs %s", first.ID, again.ID)
	}

	// 只换 intent_id（+ 对应目录）⇒ 各建一单。
	otherIntent := base
	otherIntent.IntentID = 52
	otherIntent.WorkingDir = "/work/intent-52"
	rowB, err := d.CreateDeleteApproval(ctx, otherIntent)
	if err != nil {
		t.Fatalf("建单（另一意图）: %v", err)
	}
	if rowB.ID == first.ID {
		t.Fatal("身份不同的在途单**不得**被合并复用（A 意图的单不能被 B 借走）")
	}

	// 只换 agent_key ⇒ 各建一单。
	otherLane := base
	otherLane.AgentKey = "auditor"
	rowC, err := d.CreateDeleteApproval(ctx, otherLane)
	if err != nil {
		t.Fatalf("建单（另一 lane）: %v", err)
	}
	if rowC.ID == first.ID || rowC.ID == rowB.ID {
		t.Fatal("lane 不同的在途单不得被合并复用")
	}

	// 再发原身份 ⇒ **绝不会**复用他人身份的在途单（合并候选只看最新一张在途
	// pending——既有 LIMIT 1 语义；混杂场景下可能新开一单，这方向是安全的：
	// 多一张同身份的单不会放宽任何比对）。关键是「复用只发生在同身份之间」。
	again2, err := d.CreateDeleteApproval(ctx, base)
	if err != nil {
		t.Fatalf("再发原身份: %v", err)
	}
	if again2.ID == rowB.ID || again2.ID == rowC.ID {
		t.Fatal("不得复用他人身份的在途单（跨意图/跨 lane 借用）")
	}
	if again2.AgentKey != base.AgentKey || again2.IntentID != base.IntentID ||
		again2.WorkingDir != base.WorkingDir {
		t.Fatalf("复用到的单必须与请求同身份: got=(%q,%d,%q)",
			again2.AgentKey, again2.IntentID, again2.WorkingDir)
	}
}

// ── T12：AUTO-56 不受影响（身份不进 AAD） ─────────────────────────────────

func TestDeleteApprovalRunIdentityKeepsCredentialBehaviour(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	reqA := ridReq(taskID, "t12a", "worker", 61, "/work/intent-61")
	reqA.Payload = json.RawMessage(`{"path":"/tmp/rid-t12a","api_key":"RAW-API-t12a"}`)
	rowA, err := d.CreateDeleteApproval(ctx, reqA)
	if err != nil {
		t.Fatalf("建单 A: %v", err)
	}
	// ① 建单仍写密文（库里只有密文，不含原始入参明文）。
	cipherA, _, _ := credentialCipher(t, d, rowA.ID)
	if cipherA == nil || *cipherA == "" || strings.Contains(*cipherA, "RAW-API-t12a") {
		t.Fatal("建单仍必须写密文（AUTO-56 口径不变）")
	}
	// ② 能还原**原始入参**。
	got, err := d.DeleteApprovalReplayCredential(ctx, rowA.ID)
	if err != nil {
		t.Fatalf("读凭证: %v", err)
	}
	if string(got) != string(reqA.Payload) {
		t.Fatalf("凭证应还原原始入参: %s", string(got))
	}

	// ③ 身份列变化**不影响解密**（证明身份未进 AAD，AAD 仍是 approval_id）。
	ridExec(t, d,
		`UPDATE delete_approvals SET agent_key='auditor', intent_id=99, working_dir='/work/other'
		  WHERE id=$1`, rowA.ID)
	got2, err := d.DeleteApprovalReplayCredential(ctx, rowA.ID)
	if err != nil {
		t.Fatalf("身份列变化后仍应可解密（身份不进 AAD）: %v", err)
	}
	if string(got2) != string(reqA.Payload) {
		t.Fatalf("身份列变化后应还原同一份原始入参: %s", string(got2))
	}

	// ④ A 行密文挪到 B 行 ⇒ 解不开（AAD 绑 approval_id，未变）。
	reqB := ridReq(taskID, "t12b", "worker", 62, "/work/intent-62")
	reqB.Payload = json.RawMessage(`{"path":"/tmp/rid-t12b","api_key":"RAW-API-t12b"}`)
	rowB, err := d.CreateDeleteApproval(ctx, reqB)
	if err != nil {
		t.Fatalf("建单 B: %v", err)
	}
	ridExec(t, d,
		`UPDATE delete_approval_credentials
		    SET ciphertext = (SELECT ciphertext FROM delete_approval_credentials WHERE approval_id=$1)
		  WHERE approval_id=$2`, rowA.ID, rowB.ID)
	if _, err := d.DeleteApprovalReplayCredential(ctx, rowB.ID); !errors.Is(err, ErrDeleteApprovalCredentialUnavailable) {
		t.Fatalf("错 AAD 的密文必须解不开: %v", err)
	}

	// ⑤ 核销与凭证销毁仍是同一条语句：B 核销成功即销毁凭证。
	if _, enq, err := d.ApproveAndEnqueueDelete(ctx, rowB.ID, "operator-rid"); err != nil || !enq {
		t.Fatalf("入队 B: enqueued=%v err=%v", enq, err)
	}
	claimedB, err := d.ClaimDeleteApprovalForExecution(ctx, rowB.ID)
	if err != nil {
		t.Fatalf("认领 B: %v", err)
	}
	if _, err := d.ConsumeDeleteApproval(ctx, claimedB.ID, bindOf(claimedB, taskID)); err != nil {
		t.Fatalf("核销 B: %v", err)
	}
	assertCredentialDestroyed(t, d, rowB.ID, string(DeleteApprovalCredentialDestroyedConsumed))
}

// ── 并发首启：列幂等 + 42710 捕获 ─────────────────────────────────────────

// TestEnsureDeleteApprovalRunIdentitySchemaConcurrentBoot 钉两件事：
//
//  1. 多个连接**同时**跑整段 DDL（列 + 约束）：不报错，约束恰一份且已校验；
//  2. 42710（duplicate_object）捕获路径实跑：「查 → 加」之间被另一连接抢先 ⇒
//     ADD CONSTRAINT 撞 duplicate_object ⇒ 被 DDL 的 EXCEPTION 捕获 ⇒ 按「已在位
//     即忽略」处理，随后 VALIDATE 照常成功。
//
// 第 2 条的时序是**确定性**的：会话 A 持未提交的同名约束（ALTER TABLE 的锁在位），
// 会话 B 的 pg_constraint 查（MVCC）看不到 A 的未提交行 ⇒ 去 ADD ⇒ 在 A 的锁上等
// ⇒ A 提交后 B 拿到 duplicate_object。因此 B 只可能在 A 提交之后返回，它走的必然是
// 捕获分支（不是「已存在就跳过」分支）。
func TestEnsureDeleteApprovalRunIdentitySchemaConcurrentBoot(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	dsn := os.Getenv("ARTEX_PG_DSN")
	if dsn == "" {
		t.Skip("无测试库（ARTEX_PG_DSN 未设置）")
	}
	const constraint = "delete_approvals_run_identity_binding"
	dropConstraint := func() {
		t.Helper()
		if _, err := d.ExecContext(ctx,
			`ALTER TABLE delete_approvals DROP CONSTRAINT IF EXISTS `+constraint); err != nil {
			t.Fatalf("摘约束: %v", err)
		}
	}
	t.Cleanup(func() {
		// 收尾：保证后续用例看到的是已就位的约束。
		deleteApprovalRunIdentitySchemaReady.Delete(d.DB)
		_ = d.EnsureDeleteApprovalRunIdentitySchema()
	})

	// ── 路径一：多连接并发跑整段 DDL ──
	dropConstraint()
	const conns = 5
	var wg sync.WaitGroup
	errs := make([]error, conns)
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			raw, err := sql.Open("pgx", dsn)
			if err != nil {
				errs[i] = err
				return
			}
			defer raw.Close()
			handle := &DB{DB: raw}
			errs[i] = handle.EnsureDeleteApprovalRunIdentitySchema()
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发首启第 %d 个连接失败（列与约束必须幂等）: %v", i, err)
		}
	}
	if n, ok := ridConstraintInfo(t, d); n != 1 || !ok {
		t.Fatalf("并发首启后约束应恰一份且已校验: n=%d validated=%v", n, ok)
	}
	// 取既有约束定义（供路径二复用同一份定义）。
	var def string
	if err := d.QueryRowContext(ctx,
		`SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
		  WHERE c.conrelid='delete_approvals'::regclass AND c.conname=$1`, constraint).Scan(&def); err != nil {
		t.Fatalf("读约束定义: %v", err)
	}

	// ── 路径二：42710 捕获（确定性时序） ──
	dropConstraint()
	holder, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("开会话 A: %v", err)
	}
	defer holder.Close()
	tx, err := holder.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开会话 A 事务: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	// 会话 A：加上与 DDL 完全相同的约束，**不提交**。
	if _, err := tx.ExecContext(ctx,
		`ALTER TABLE delete_approvals ADD CONSTRAINT `+constraint+" "+def+" NOT VALID"); err != nil {
		t.Fatalf("会话 A 预占约束: %v", err)
	}

	// 会话 B：只跑 DDL 的 DO 段（整段 DDL 里 ADD COLUMN 在前，会把两个连接先串行化，
	// 反而不制造冲突窗口；这里直接落在「查 → 加」这段上）。
	idx := strings.Index(deleteApprovalRunIdentitySchemaSQL, "DO $$")
	if idx < 0 {
		t.Fatal("DDL 文件里找不到 DO 段")
	}
	doBlock := deleteApprovalRunIdentitySchemaSQL[idx:]
	done := make(chan error, 1)
	go func() {
		raw, err := sql.Open("pgx", dsn)
		if err != nil {
			done <- err
			return
		}
		defer raw.Close()
		bctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err = raw.ExecContext(bctx, doBlock)
		done <- err
	}()

	// 给 B 足够时间进到 ADD CONSTRAINT 并停在 A 的锁上（而不是还没开始查）。
	select {
	case err := <-done:
		t.Fatalf("会话 B 不应在 A 提交前返回（说明没撞上锁/没走到 42710 路径）: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("会话 A 提交: %v", err)
	}
	committed = true
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("42710 必须被 DDL 捕获（已在位即忽略），得到: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("会话 B 超时")
	}
	if n, ok := ridConstraintInfo(t, d); n != 1 || !ok {
		t.Fatalf("42710 路径后约束应恰一份且已校验: n=%d validated=%v", n, ok)
	}
}
