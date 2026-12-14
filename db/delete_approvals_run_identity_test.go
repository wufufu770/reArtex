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

// ── T4 + T5：跨 worker / 同意图换目录 —— 逐面隔离 ─────────────────────────

// T4/T5 的真运行面：三条用例都以它为建单身份，核销时**只改一面**。
// （既有 TestConsumeDeleteApprovalRunIdentityCrossIntent 同时改了 intent_id 与
// working_dir——它能证明「跨意图借不走」，但证明不了是哪条谓词拦下的；下面补齐
// 单面隔离。既有断言一律不动。）
const (
	ridT45Agent  = "worker"
	ridT45Intent = int64(71)
	ridT45Dir    = "/work/intent-71"
)

// ridFaceDiffs 数出绑定相对台账行改了几个运行面身份，并列出面名。T4/T5/T6/T9 的
// 逐面隔离自检用：**必须恰好一面不同**，否则「哪条谓词拦下的」无从证明。
func ridFaceDiffs(row *DeleteApproval, bind DeleteApprovalBinding) (int, []string) {
	n := 0
	var which []string
	if bind.AgentKey != row.AgentKey {
		n++
		which = append(which, "agent_key")
	}
	if bind.IntentID != row.IntentID {
		n++
		which = append(which, "intent_id")
	}
	if bind.WorkingDir != row.WorkingDir {
		n++
		which = append(which, "working_dir")
	}
	return n, which
}

// TestConsumeDeleteApprovalRunIdentitySingleFaceIsolation 钉 T4（跨 worker：同任务、
// 同 digest、同目录，只换 intent_id / 只换 agent_key）与 T5（同意图换目录：只换
// working_dir，用**任务级目录**顶替意图目录）——每个用例只改一面，且：
//   - 核销失败 + ErrDeleteApprovalInvalid + 文案「凭证无效」；
//   - 台账不动（仍 executing、未消费）；
//   - 真运行面在该失败之后**仍能**核销成功 ⇒ 失败确由那**一面**拦下，不是单被弄坏；
//   - 三例文案逐字相同，且不泄露面名 / 取值（沿用 A59-1 口径）。
func TestConsumeDeleteApprovalRunIdentitySingleFaceIsolation(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	cases := []struct {
		name   string
		face   string
		mutate func(b *DeleteApprovalBinding)
	}{
		{
			"T4 只换 intent_id（跨 worker 同任务同 digest 同目录）",
			"intent_id",
			func(b *DeleteApprovalBinding) { b.IntentID = ridT45Intent + 1 },
		},
		{
			"T4 只换 agent_key（同一意图同目录的另一条 lane）",
			"agent_key",
			func(b *DeleteApprovalBinding) { b.AgentKey = "auditor" },
		},
		{
			"T5 只换 working_dir（任务级目录顶替意图目录）",
			"working_dir",
			func(b *DeleteApprovalBinding) { b.WorkingDir = "/work" },
		},
	}

	msgs := map[string]string{}
	for i, tc := range cases {
		row := ridClaim(t, d, ridReq(taskID, "iso-"+strconv.Itoa(i), ridT45Agent, ridT45Intent, ridT45Dir))

		// 前置：未改动前，绑定与台账**逐面相同**（否则后面的「只改一面」不成立）。
		bind := bindOf(row, taskID)
		if n, which := ridFaceDiffs(row, bind); n != 0 {
			t.Fatalf("[%s] 前置：绑定应与台账逐面相同，实际改了 %d 面 %v", tc.name, n, which)
		}
		tc.mutate(&bind)
		// 硬自检：恰好一面不同，且是声明的那一面。
		if n, which := ridFaceDiffs(row, bind); n != 1 || which[0] != tc.face {
			t.Fatalf("[%s] 用例必须恰好改动一面 %q，实际改了 %d 面 %v", tc.name, tc.face, n, which)
		}

		_, err := d.ConsumeDeleteApproval(ctx, row.ID, bind)
		if !errors.Is(err, ErrDeleteApprovalInvalid) {
			t.Fatalf("[%s] 单面失配核销必须凭证无效: %v", tc.name, err)
		}
		if !strings.Contains(err.Error(), "凭证无效") {
			t.Fatalf("[%s] 失配文案应是「凭证无效」口径: %v", tc.name, err)
		}
		msgs[tc.name] = err.Error()

		// 失配核销不得改动台账：仍 executing、未消费。
		if got, gerr := d.DeleteApprovalByID(ctx, row.ID); gerr != nil || got == nil ||
			got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
			t.Fatalf("[%s] 失配核销不得改动台账（应仍 executing、未消费）: %v %+v", tc.name, gerr, got)
		}

		// 真运行面仍可核销：失败只因那一面，不是因为单被前面几步弄坏。
		if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); err != nil {
			t.Fatalf("[%s] 真运行面在单面失配之后应仍可核销（一次性凭证未被误耗）: %v", tc.name, err)
		}
	}

	// 文案**不指认哪一面**：三例（含 intent_id / agent_key / working_dir）逐字相同。
	var first, firstName string
	for name, m := range msgs {
		if first == "" {
			first, firstName = m, name
			continue
		}
		if m != first {
			t.Fatalf("单面失配文案必须与具体哪一面无关：%q → %q，而 %q → %q", firstName, first, name, m)
		}
	}
	for _, leak := range []string{"agent_key", "intent_id", "working_dir", "auditor", "/work"} {
		if strings.Contains(first, leak) {
			t.Fatalf("失配文案不得泄露绑定面 %q: %s", leak, first)
		}
	}
}

// ── T6：intent_id <= 0 不受管（db 侧） ────────────────────────────────────

// TestDeleteApprovalRunIdentityIntentNonPositiveUnmanaged 钉 T6 的 db 侧三条腿：
//  1. 建单侧：intent_id = 0 / 负数一律拒建单且**不落行**（×4 全矩阵归 T2，这里只
//     为 T6 自包含重钉「不受管身份换不来审批单」这一条）；
//  2. 库层兜底：绕过 Go 校验直接 INSERT intent_id<=0 ⇒ 被 CHECK 约束
//     delete_approvals_run_identity_binding 拒（23514；NULL 仍放行 = 存量行，见 T7）；
//  3. 核销侧：拿一张真单（intent>0），绑定带 intent_id=0 / 负数 ⇒ 0 行（凭证无效）。
//
// 覆盖归属：agent 层的同一条承诺（planner/mainagent/chat 恒 IntentID=0 ⇒ 建不出
// 删除审批单）已由 A59-2 的 TestCheckActionGateIntentZeroFailsClosed 覆盖，本卡
// 不再在 agent 层重复堆用例。
func TestDeleteApprovalRunIdentityIntentNonPositiveUnmanaged(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	rows := func() int {
		t.Helper()
		var n int
		if err := d.QueryRowContext(ctx,
			"SELECT count(*) FROM delete_approvals WHERE task_id=$1", taskID).Scan(&n); err != nil {
			t.Fatalf("读台账行数: %v", err)
		}
		return n
	}

	// ① 建单侧拒（不落行）。
	before := rows()
	for _, intent := range []int64{0, -9} {
		if _, err := d.CreateDeleteApproval(ctx,
			ridReq(taskID, "t6-create", ridT45Agent, intent, ridT45Dir)); err == nil {
			t.Fatalf("建单侧 intent_id=%d 必须拒建单（不受管身份不得换来审批单）", intent)
		}
	}
	if after := rows(); after != before {
		t.Fatalf("intent_id<=0 拒建单不得留下审批行: %d -> %d", before, after)
	}

	// ② 库层兜底：CHECK 约束拒 intent_id<=0（不依赖 Go 侧校验存活）。
	backstopIDs := []string{
		"33333333-4444-5555-6666-777777777770",
		"33333333-4444-5555-6666-777777777771",
	}
	t.Cleanup(func() {
		_, _ = d.ExecContext(context.Background(),
			"DELETE FROM delete_approvals WHERE id IN ($1,$2)", backstopIDs[0], backstopIDs[1])
	})
	for i, bad := range []int64{0, -3} {
		sqlInsert := "INSERT INTO delete_approvals " +
			"(id, task_id, session_id, tool_name, target_refs, action_payload, " +
			"action_digest, status, expires_at, agent_key, intent_id, working_dir) " +
			"VALUES ($1,$2,'','delete_file','[]'::jsonb,'{}'::jsonb,$3,'pending', " +
			"now() + interval '10 minutes', $4, $5, $6)"
		_, err := d.ExecContext(ctx, sqlInsert,
			backstopIDs[i], taskID, "t6-check-"+strconv.FormatInt(bad, 10),
			ridT45Agent, bad, ridT45Dir)
		if err == nil {
			t.Fatalf("库层意图 CHECK 必须拒 intent_id=%d（兜底不得形同虚设）", bad)
		}
		if !strings.Contains(err.Error(), "delete_approvals_run_identity_binding") &&
			!strings.Contains(err.Error(), "23514") {
			t.Fatalf("intent_id=%d 应被运行面身份 CHECK 拒（23514）: %v", bad, err)
		}
	}

	// ③ 核销侧：真单（intent 71）配 intent_id=0 / 负数的绑定 ⇒ 0 行。
	row := ridClaim(t, d, ridReq(taskID, "t6-consume", ridT45Agent, ridT45Intent, ridT45Dir))
	for _, bad := range []int64{0, -1} {
		bind := bindOf(row, taskID)
		bind.IntentID = bad
		if n, which := ridFaceDiffs(row, bind); n != 1 || which[0] != "intent_id" {
			t.Fatalf("intent_id=%d 用例必须只改 intent_id 一面: %d 面 %v", bad, n, which)
		}
		if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bind); !errors.Is(err, ErrDeleteApprovalInvalid) {
			t.Fatalf("核销侧 intent_id=%d（不受管）必须 0 行、凭证无效: %v", bad, err)
		}
		if got, err := d.DeleteApprovalByID(ctx, row.ID); err != nil || got == nil ||
			got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
			t.Fatalf("intent_id=%d 失配核销不得改动台账: %v %+v", bad, err, got)
		}
	}
	// 真意图仍可核销：拒绝来自 intent_id 这一面，不是单坏了。
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); err != nil {
		t.Fatalf("真意图在 intent_id<=0 失配之后应仍可核销: %v", err)
	}
}

// ── T8：并发同身份核销 —— 恰好一个赢家 ───────────────────────────────────

// TestConsumeDeleteApprovalRunIdentityConcurrentSameIdentity 钉 T8：N 个 goroutine
// 用**同一批绑定**并发核销同一张单 ⇒ 恰好 1 个成功、其余全部 ErrDeleteApprovalInvalid
// （收集全部结果逐条判定，不断言「至少一个失败」）。
// 与 AUTO-57 的 TestConsumeDeleteApprovalConcurrentSingleWinner 的差别：那条钉的是
// 一次性语义本身（身份三面当时还不存在），本条钉的是**身份三面齐备后**同一运行面
// 的并发单赢家——两者都不放宽。
func TestConsumeDeleteApprovalRunIdentityConcurrentSameIdentity(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	row := ridClaim(t, d, ridReq(taskID, "t8", ridT45Agent, ridT45Intent, ridT45Dir))
	bind := bindOf(row, taskID) // 三面与台账逐字相同（同身份）

	const n = 8
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 齐发：尽量把 N 个 UPDATE 压到同一行上
			_, err := d.ConsumeDeleteApproval(ctx, row.ID, bind)
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()

	okN, invalidN := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			okN++
		case errors.Is(err, ErrDeleteApprovalInvalid):
			invalidN++
		default:
			t.Fatalf("第 %d 个并发核销报了非「凭证无效」错误（基础设施错误不得混进单赢家断言）: %v", i, err)
		}
	}
	if okN != 1 || invalidN != n-1 {
		t.Fatalf("并发同身份核销应恰 1 成功、其余 %d 全凭证无效: ok=%d invalid=%d (n=%d)",
			n-1, okN, invalidN, n)
	}
	got, err := d.DeleteApprovalByID(ctx, row.ID)
	if err != nil || got == nil || got.Status != string(DeleteApprovalConsumed) || got.ConsumedAt == nil {
		t.Fatalf("并发单赢家后终态应恰一次 consumed 且记 consumed_at: %v %+v", err, got)
	}
}

// ── T9：并发跨身份核销 —— 全部失败 ───────────────────────────────────────

// TestConsumeDeleteApprovalRunIdentityConcurrentCrossIdentity 钉 T9：同一张单
// （intent 71），两个不同 intent_id（72 / 73）各若干 goroutine 并发核销 ⇒
// **全部失败**（0 成功），台账仍 executing、未被消费；随后真意图仍能核销
// （证明失败来自意图面失配，不是并发把单弄坏或永久锁住）。
// 逐面隔离：目录与 lane 与台账逐字相同，只动 intent_id。
func TestConsumeDeleteApprovalRunIdentityConcurrentCrossIdentity(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	taskID := openDeleteApprovalTask(t, d)

	row := ridClaim(t, d, ridReq(taskID, "t9", ridT45Agent, ridT45Intent, ridT45Dir))
	foreign := []int64{ridT45Intent + 1, ridT45Intent + 2}
	const perIdentity = 3
	total := len(foreign) * perIdentity

	errs := make([]error, total)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for k := 0; k < total; k++ {
		bind := bindOf(row, taskID)
		bind.IntentID = foreign[k%len(foreign)] // 只换 intent_id
		if n, which := ridFaceDiffs(row, bind); n != 1 || which[0] != "intent_id" {
			t.Fatalf("并发跨身份用例必须只改 intent_id 一面: %d 面 %v", n, which)
		}
		wg.Add(1)
		go func(k int, bind DeleteApprovalBinding) {
			defer wg.Done()
			<-start
			_, err := d.ConsumeDeleteApproval(ctx, row.ID, bind)
			errs[k] = err
		}(k, bind)
	}
	close(start)
	wg.Wait()

	okN, invalidN := 0, 0
	for k, err := range errs {
		switch {
		case err == nil:
			okN++
		case errors.Is(err, ErrDeleteApprovalInvalid):
			invalidN++
		default:
			t.Fatalf("第 %d 个并发跨身份核销报了非「凭证无效」错误: %v", k, err)
		}
	}
	if okN != 0 {
		t.Fatalf("并发跨身份核销必须全部失败（A 意图的单不得被 B/C 借走）: 成功 %d/%d", okN, total)
	}
	if invalidN != total {
		t.Fatalf("并发跨身份核销应全部为凭证无效: invalid=%d total=%d", invalidN, total)
	}
	if got, err := d.DeleteApprovalByID(ctx, row.ID); err != nil || got == nil ||
		got.Status != string(DeleteApprovalExecuting) || got.ConsumedAt != nil {
		t.Fatalf("并发跨身份全败后台账不得被改动（应仍 executing、未消费）: %v %+v", err, got)
	}
	// 真意图随后仍可核销：单没有被并发弄坏，也不是「谁都核销不了」。
	if _, err := d.ConsumeDeleteApproval(ctx, row.ID, bindOf(row, taskID)); err != nil {
		t.Fatalf("真意图在跨身份并发全败后应仍可核销: %v", err)
	}
}

// ── T11：AUTO-47/48 回归锁 ────────────────────────────────────────────────

// ridT11RegressionCases 是 T11 指向的既有用例（tamper / scope / 过期 / 并发），
// 本卡**一个字符都没改**它们。T11 是「文件级」承诺：能自证的只有「这些用例仍在
// 跑且通过」，以 go test ./db/ 的全量输出为凭；此常量只做登记，避免将来顺手改掉
// 它们时没人发现。
const ridT11RegressionCases = "TestConsumeDeleteApprovalRunIdentityTamper," +
	"TestConsumeDeleteApprovalFullBinding,TestConsumeDeleteApprovalEmptySessionBinds," +
	"TestConsumeDeleteApprovalConcurrentSingleWinner,TestConsumeDeleteApprovalRejectsAfterScopeChange," +
	"TestConsumeScopeVersionComparedInsideStatement,TestExpireDeleteApprovalsSweepSemantics," +
	"TestConsumeRequiresExecutorClaim,TestApproveAndSweepConcurrency"
