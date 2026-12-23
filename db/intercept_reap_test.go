package db

// PENDING-REAP-1 的库层验收用例。钉住：
//   - 进程身份稳定且含 hostname/pid/nonce 形态；
//   - 建 pending 行即落 owner + 首个心跳；
//   - 选行口径：他人新鲜心跳不选 / 过期选 / 自己 owner 永不选 / NULL 心跳按 24h
//     年龄 / 非 pending 不碰 / 终态或缺失任务的零误杀子集；
//   - 翻面走 ResolveIntercept 的 CAS：timeout + decision_kind=auto + audit 合并 +
//     reason 列保留 + audit 为 NULL 时保持 NULL；并发裁决恰一方成功；
//   - 心跳只续自己的 owner；
//   - 旧 archive 缺 owner/heartbeat_at 键仍能 RestoreTaskArchive（两列可空）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// reapRow 是一条造出来的 intercept_pending 行；零值字段取默认。
type reapRow struct {
	taskID    any // nil ⇒ SQL NULL；否则 string
	owner     any // nil ⇒ SQL NULL；否则 string
	heartbeat any // nil ⇒ SQL NULL；否则 time.Time
	createdAt time.Time
	status    string
	reason    string
	audit     any // nil ⇒ SQL NULL；否则 JSON 文本
}

// reapInsertPending 直接造一行（显式 owner/心跳/创建时间），用例结束删除。
func reapInsertPending(t *testing.T, d *DB, f reapRow) int64 {
	t.Helper()
	if f.createdAt.IsZero() {
		f.createdAt = time.Now()
	}
	if f.status == "" {
		f.status = "pending"
	}
	if f.reason == "" {
		f.reason = "需人工确认"
	}
	var id int64
	err := d.QueryRow(`INSERT INTO intercept_pending(task_id, agent_name, tool_name, tool_input, reason, status, created_at, owner, heartbeat_at, audit)
VALUES ($1,'worker','Bash','{}'::jsonb,$2,$3,$4,$5,$6,$7) RETURNING id`,
		f.taskID, f.reason, f.status, f.createdAt, f.owner, f.heartbeat, f.audit).Scan(&id)
	if err != nil {
		t.Fatalf("造 intercept_pending fixture: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	return id
}

func reapHas(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// reapStaleOwn 把一行改成「他人 owner + 过期心跳」，让回收器能选中它。
func reapStaleOwn(t *testing.T, d *DB, id int64, owner string) {
	t.Helper()
	if _, err := d.Exec(`UPDATE intercept_pending SET owner=$2, heartbeat_at=now()-interval '10 minutes' WHERE id=$1`, id, owner); err != nil {
		t.Fatalf("改 owner/心跳: %v", err)
	}
}

func TestPendingOwnerIdentity(t *testing.T) {
	first := PendingOwner()
	if first == "" {
		t.Fatal("进程身份不得为空")
	}
	if again := PendingOwner(); again != first {
		t.Fatalf("同一进程内身份必须稳定: %q vs %q", first, again)
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	if !strings.HasPrefix(first, host+":") {
		t.Fatalf("身份应以 hostname 开头（%q）: %q", host, first)
	}
	if !strings.Contains(first, fmt.Sprintf(":%d:", os.Getpid())) {
		t.Fatalf("身份应含 pid（%d）: %q", os.Getpid(), first)
	}
	// nonce 段非空：防 PID 复用靠它。
	if tail := first[strings.LastIndex(first, ":")+1:]; tail == "" {
		t.Fatalf("身份应带进程启动 nonce: %q", first)
	}
}

func TestEnsureInterceptReapSchemaIdempotentAndNullable(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	if err := d.EnsureInterceptReapSchema(); err != nil {
		t.Fatalf("首轮应用: %v", err)
	}
	if err := d.EnsureInterceptReapSchema(); err != nil {
		t.Fatalf("重复应用必须幂等: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM information_schema.columns
WHERE table_name='intercept_pending' AND column_name IN ('owner','heartbeat_at') AND is_nullable='YES'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("owner/heartbeat_at 必须存在且可空（旧 archive 恢复会填 NULL），实际 %d", n)
	}
}

func TestCreateInterceptPendingStampsOwnerAndHeartbeat(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	id, err := d.CreateInterceptPending(0, 0, "", "worker", "Read", []byte(`{"path":"x"}`), "需人工确认")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	var owner string
	var heartbeat *time.Time
	if err := d.QueryRow(`SELECT owner, heartbeat_at FROM intercept_pending WHERE id=$1`, id).Scan(&owner, &heartbeat); err != nil {
		t.Fatal(err)
	}
	if owner != PendingOwner() {
		t.Fatalf("pending 行应记本进程 owner: %q != %q", owner, PendingOwner())
	}
	if heartbeat == nil || time.Since(*heartbeat) > time.Minute {
		t.Fatalf("pending 行应带刚写入的心跳: %v", heartbeat)
	}
}

func TestListStalePendingIDsSelection(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	ctx := context.Background()
	owner := PendingOwner()
	now := time.Now()

	freshOther := reapInsertPending(t, d, reapRow{owner: "other-instance:1:fresh", heartbeat: now.Add(-time.Minute), createdAt: now.Add(-time.Hour)})
	staleOther := reapInsertPending(t, d, reapRow{owner: "other-instance:1:stale", heartbeat: now.Add(-10 * time.Minute), createdAt: now.Add(-time.Hour)})
	own := reapInsertPending(t, d, reapRow{owner: owner, heartbeat: now.Add(-10 * time.Minute), createdAt: now.Add(-time.Hour)})
	noOwnerRecent := reapInsertPending(t, d, reapRow{createdAt: now.Add(-time.Hour)})
	noOwnerOld := reapInsertPending(t, d, reapRow{createdAt: now.Add(-25 * time.Hour)})
	decided := reapInsertPending(t, d, reapRow{owner: "other-instance:1:stale", heartbeat: now.Add(-10 * time.Minute), createdAt: now.Add(-time.Hour), status: "allowed"})

	ids, err := d.ListStalePendingIDs(ctx, owner, 500)
	if err != nil {
		t.Fatal(err)
	}
	if reapHas(ids, freshOther) {
		t.Fatal("他人新鲜心跳不得被选（活等待不能被误杀）")
	}
	if !reapHas(ids, staleOther) {
		t.Fatal("他人过期心跳应被选")
	}
	if reapHas(ids, own) {
		t.Fatal("自己 owner 的行永不选（自己的等待只由自己的超时/取消结案）")
	}
	if reapHas(ids, noOwnerRecent) {
		t.Fatal("无 owner/心跳但未满 24h 的行不得被选")
	}
	if !reapHas(ids, noOwnerOld) {
		t.Fatal("无 owner/心跳且超过 24h 的存量行应被选")
	}
	if reapHas(ids, decided) {
		t.Fatal("非 pending 行不得被碰")
	}
}

func TestListStalePendingIDsTerminalOrMissingTask(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	ctx := context.Background()
	owner := PendingOwner()

	task, err := d.CreateTaskWithOptions("reap terminal task", "terminal", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskRef := fmt.Sprint(task.ID)

	// 任务仍在跑（非终态）且心跳新鲜 ⇒ 不选。
	liveRow := reapInsertPending(t, d, reapRow{taskID: taskRef, owner: "other-instance:2:x", heartbeat: time.Now()})
	ids, err := d.ListStalePendingIDs(ctx, owner, 500)
	if err != nil {
		t.Fatal(err)
	}
	if reapHas(ids, liveRow) {
		t.Fatal("非终态任务的活等待不得被选")
	}

	// 任务落终态 ⇒ 即使心跳新鲜也直接回收（零误杀子集）。
	if _, err := d.Exec(`UPDATE tasks SET status='done' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	ownTerminal := reapInsertPending(t, d, reapRow{taskID: taskRef, owner: owner, heartbeat: time.Now()})
	ids, err = d.ListStalePendingIDs(ctx, owner, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !reapHas(ids, liveRow) {
		t.Fatal("终态任务的待审行应被直接回收")
	}
	if reapHas(ids, ownTerminal) {
		t.Fatal("即使是终态任务，自己 owner 的行也不选（owner 排除优先）")
	}

	// 任务行不存在（已删除/归档/从未存在）且 task_id 是十进制串 ⇒ 直接回收。
	orphanRef := fmt.Sprintf("99%d", time.Now().UnixNano()%100000000)
	orphan := reapInsertPending(t, d, reapRow{taskID: orphanRef, owner: "other-instance:2:x", heartbeat: time.Now()})
	// 非数字 task_id 不受零误杀子集影响（心跳新鲜 ⇒ 不选）。
	nonNumeric := reapInsertPending(t, d, reapRow{taskID: "conv-abc", owner: "other-instance:2:x", heartbeat: time.Now()})
	ids, err = d.ListStalePendingIDs(ctx, owner, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !reapHas(ids, orphan) {
		t.Fatal("任务不存在的数字 task_id 行应被直接回收")
	}
	if reapHas(ids, nonNumeric) {
		t.Fatal("非数字 task_id 不得进零误杀子集（心跳新鲜应不选）")
	}
}

func TestListStalePendingIDsLimitBatching(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	ctx := context.Background()
	owner := PendingOwner()
	// 造最旧的三行：ORDER BY created_at ⇒ 分批一定先拿它们。
	oldest := time.Now().Add(-100 * time.Hour)
	var mine []int64
	for i := range 3 {
		mine = append(mine, reapInsertPending(t, d, reapRow{
			owner: "batch-owner", heartbeat: oldest.Add(-time.Minute), createdAt: oldest.Add(time.Duration(i) * time.Second),
		}))
	}
	first, err := d.ListStalePendingIDs(ctx, owner, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || !reapHas(first, mine[0]) || !reapHas(first, mine[1]) {
		t.Fatalf("limit=2 应拿到最旧两行 %v: %v", mine[:2], first)
	}
	if _, err := d.ReapPendingIntercepts(ctx, first); err != nil {
		t.Fatal(err)
	}
	second, err := d.ListStalePendingIDs(ctx, owner, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !reapHas(second, mine[2]) {
		t.Fatalf("剩余行应在下一批: %v", second)
	}
	if reapHas(second, mine[0]) || reapHas(second, mine[1]) {
		t.Fatalf("已回收行不得再出现在下一批: %v", second)
	}
}

func TestReapPendingInterceptsFlipsAndKeepsReason(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	ctx := context.Background()
	const reason = "规则理由：需要确认"
	id, err := d.CreateInterceptPending(0, 0, "reap-flip", "worker", "Bash", []byte(`{"command":"pwd"}`), reason,
		&InterceptAudit{InitialAction: "ask", ExecutionStatus: "not_started", Correlation: "exact"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	reapStaleOwn(t, d, id, "other-instance:3:x")

	reaped, err := d.ReapPendingIntercepts(ctx, []int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 1 {
		t.Fatalf("应恰好翻面一行: %+v", reaped)
	}
	row := reaped[0]
	if row.ID != id || row.TaskID != "reap-flip" || row.Owner != "other-instance:3:x" || row.HeartbeatAt == nil || row.CreatedAt.IsZero() {
		t.Fatalf("翻面行信息不完整: %+v", row)
	}

	detail, err := d.GetInterceptDetail(id)
	if err != nil || detail == nil {
		t.Fatalf("读回详情: %v %+v", err, detail)
	}
	if detail.Status != "timeout" {
		t.Fatalf("回收必须结案为 timeout（绝不置 allowed），实际 %q", detail.Status)
	}
	if detail.DecisionKind != DecisionKindAuto {
		t.Fatalf("回收是自动动作，decision_kind 应为 auto，实际 %q", detail.DecisionKind)
	}
	if detail.Reason != reason {
		t.Fatalf("reason 列（规则原文）不得被改写: %q", detail.Reason)
	}
	if detail.DecidedAt == nil {
		t.Fatal("翻面必须落 decided_at")
	}
	if detail.Audit == nil {
		t.Fatal("原 audit 非空，回收后不得被清空")
	}
	if detail.Audit.EffectiveAction != "deny" || detail.Audit.DecisionReason != PendingReapReason || detail.Audit.ExecutionStatus != "not_executed" {
		t.Fatalf("audit 合并字段不对: %+v", detail.Audit)
	}
	if detail.Audit.InitialAction != "ask" || detail.Audit.Correlation != "exact" {
		t.Fatalf("audit 既有字段不得丢失: %+v", detail.Audit)
	}

	// 幂等：第二轮选不到、也翻不动。
	ids, err := d.ListStalePendingIDs(ctx, PendingOwner(), 500)
	if err != nil {
		t.Fatal(err)
	}
	if reapHas(ids, id) {
		t.Fatal("已回收行不得再被选中")
	}
	again, err := d.ReapPendingIntercepts(ctx, []int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("第二轮不得重复翻面: %+v", again)
	}
}

func TestReapPendingInterceptsNullAuditStaysNull(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	id, err := d.CreateInterceptPending(0, 0, "", "worker", "Read", []byte(`{}`), "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	reapStaleOwn(t, d, id, "other-instance:4:x")
	if _, err := d.ReapPendingIntercepts(context.Background(), []int64{id}); err != nil {
		t.Fatal(err)
	}
	var audit sql.NullString
	var status string
	if err := d.QueryRow(`SELECT status, audit::text FROM intercept_pending WHERE id=$1`, id).Scan(&status, &audit); err != nil {
		t.Fatal(err)
	}
	if status != "timeout" {
		t.Fatalf("status = %q", status)
	}
	if audit.Valid {
		t.Fatalf("audit 为 NULL 时保持 NULL（与 ResolveIntercept 同口径）: %q", audit.String)
	}
}

func TestReapPendingInterceptsConcurrentResolveSingleWinner(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	ctx := context.Background()
	for round := 0; round < 5; round++ {
		id, err := d.CreateInterceptPending(0, 0, "", "worker", "Bash", []byte(`{}`), "r")
		if err != nil {
			t.Fatal(err)
		}
		reapStaleOwn(t, d, id, "other-instance:5:x")
		start := make(chan struct{})
		var wg sync.WaitGroup
		var resolved, reaped int
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			ok, err := d.ResolveIntercept(id, "allowed", "allow", "人工允许执行")
			if err != nil {
				t.Error(err)
			}
			if ok {
				resolved++
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			rows, err := d.ReapPendingIntercepts(ctx, []int64{id})
			if err != nil {
				t.Error(err)
			}
			if len(rows) > 0 {
				reaped++
			}
		}()
		close(start)
		wg.Wait()
		if resolved+reaped != 1 {
			t.Fatalf("round %d: 并发裁决与回收应恰一方成功（人工 %d / 回收 %d）", round, resolved, reaped)
		}
		t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	}
}

func TestHeartbeatOwnPendingInterceptsOnlyOwnOwner(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	ownID, err := d.CreateInterceptPending(0, 0, "", "worker", "Read", []byte(`{}`), "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, ownID) })
	otherID := reapInsertPending(t, d, reapRow{owner: "other-instance:6:x", heartbeat: time.Now().Add(-time.Hour), createdAt: time.Now().Add(-time.Hour)})
	if _, err := d.Exec(`UPDATE intercept_pending SET heartbeat_at=now()-interval '1 hour' WHERE id=$1`, ownID); err != nil {
		t.Fatal(err)
	}
	var otherBefore time.Time
	if err := d.QueryRow(`SELECT heartbeat_at FROM intercept_pending WHERE id=$1`, otherID).Scan(&otherBefore); err != nil {
		t.Fatal(err)
	}

	n, err := d.HeartbeatOwnPendingIntercepts(context.Background(), PendingOwner())
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("应至少续期自己的一行，实际 %d", n)
	}
	var ownAfter time.Time
	if err := d.QueryRow(`SELECT heartbeat_at FROM intercept_pending WHERE id=$1`, ownID).Scan(&ownAfter); err != nil {
		t.Fatal(err)
	}
	if time.Since(ownAfter) > time.Minute {
		t.Fatalf("自己 owner 的心跳应被续到当前: %v", ownAfter)
	}
	var otherAfter time.Time
	if err := d.QueryRow(`SELECT heartbeat_at FROM intercept_pending WHERE id=$1`, otherID).Scan(&otherAfter); err != nil {
		t.Fatal(err)
	}
	if !otherAfter.Equal(otherBefore) {
		t.Fatalf("他人 owner 的心跳不得被本进程改写: %v → %v", otherBefore, otherAfter)
	}
}

// TestRestoreOldArchiveWithoutReapColumns 钉归档兼容性：旧 archive 的行没有
// owner/heartbeat_at 键，恢复（json_populate_recordset 缺键填 NULL）必须成功
// 而不是被 NOT NULL 约束打回。
func TestRestoreOldArchiveWithoutReapColumns(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()

	task, err := d.CreateTaskWithOptions("reap archive compat", "old archive", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	pendingID, err := d.CreateInterceptPending(0, 0, fmt.Sprint(task.ID), "worker", "Bash", []byte(`{"command":"pwd"}`), "需人工确认",
		&InterceptAudit{InitialAction: "ask", ExecutionStatus: "not_started"})
	if err != nil {
		t.Fatal(err)
	}
	archive, err := d.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE task_archives SET state=$2 WHERE id=$1`, archive.ID, Restoring); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, pendingID)
		_, _ = d.Exec(`DELETE FROM task_archives WHERE id=$1`, archive.ID)
		_ = d.DeleteTask(task.ID)
	})

	rows := map[string][]map[string]any{
		"tasks":             queryArchiveJSONRows(t, d, `SELECT json_agg(t)::text FROM tasks t WHERE t.id=$1`, task.ID),
		"explorations":      queryArchiveJSONRows(t, d, `SELECT json_agg(e)::text FROM explorations e WHERE e.id=$1`, task.ExplorationID),
		"intercept_pending": queryArchiveJSONRows(t, d, `SELECT json_agg(ip)::text FROM intercept_pending ip WHERE ip.id=$1`, pendingID),
	}
	// 模拟 PENDING-REAP-1 之前的 archive：行里没有这两个键。
	for _, key := range []string{"owner", "heartbeat_at"} {
		if _, ok := rows["intercept_pending"][0][key]; !ok {
			t.Fatalf("当前行应含 %s（schema 未应用？）", key)
		}
		delete(rows["intercept_pending"][0], key)
	}
	// 恢复按原主键重插：先删掉库内原行。
	if _, err := d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, pendingID); err != nil {
		t.Fatal(err)
	}

	tables := map[string]json.RawMessage{}
	for _, name := range []string{
		"tasks", "explorations", "exploration_nodes", "exploration_edges", "exploration_anchors",
		"task_constraints", "activity", "task_relations", "task_asset_links", "task_llm_profiles",
		"task_scope", "findings", "finding_traffic_bindings", "traffic_evidence_snapshots",
		"llm_records", "llm_usage", "skill_usage", "tool_usage", "intercept_pending",
		"side_question_sessions", "side_question_requests", "assets",
	} {
		tables[name] = json.RawMessage("[]")
	}
	for name, rs := range rows {
		raw, err := json.Marshal(rs)
		if err != nil {
			t.Fatal(err)
		}
		tables[name] = raw
	}
	snapshot := &TaskArchiveSnapshot{
		FormatVersion: TaskArchiveFormatVersion,
		TaskID:        task.ID, ExplorationID: task.ExplorationID,
		Tables: tables, DataCounts: map[string]int64{}, AggregateStats: map[string]any{},
	}
	if _, err := d.RestoreTaskArchive(archive.ID, snapshot, 0); err != nil {
		t.Fatalf("旧 archive（缺 owner/heartbeat_at 键）恢复失败: %v", err)
	}

	var status string
	var owner, heartbeat sql.NullString
	if err := d.QueryRow(`SELECT status, owner, heartbeat_at::text FROM intercept_pending WHERE id=$1`, pendingID).
		Scan(&status, &owner, &heartbeat); err != nil {
		t.Fatalf("恢复后的审批行不存在: %v", err)
	}
	if status != "timeout" {
		t.Fatalf("归档恢复的 pending 行应结案为 timeout，实际 %q", status)
	}
	if owner.Valid || heartbeat.Valid {
		t.Fatalf("旧 archive 缺键应恢复成 NULL（两列必须可空）: owner=%v heartbeat=%v", owner, heartbeat)
	}
}
