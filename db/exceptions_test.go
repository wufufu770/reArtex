package db

// 异常登记测试（D-12-W1，0.15.150）。卡面五组：五类立案 / 第六类拒绝立案 /
// llm-proposal 不直接 open / Resolve 落全字段 / 处置审计恰好一条。PG 用例：
// 无库自动跳过（仓库通用模式）。审计计数按 payload::jsonb->>'exception_id'
// 过滤（D-03-W3 教训：不按 payload 全文 like 数）。

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func newExceptionsTest(t *testing.T) (*DB, int64) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureExceptionsSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	// 幂等：连续应用第二次不报错。
	if err := d.EnsureExceptionsSchema(); err != nil {
		t.Fatalf("schema 第二次应用应幂等: %v", err)
	}
	expID, err := d.CreateExploration("异常登记测试", "五类白名单状态机")
	if err != nil {
		t.Fatalf("建探索: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exploration(expID).StopNonTerminalIntents("test-cleanup") })
	return d, expID
}

// 卡面组①：六类白名单逐一立案（AUTO-30 拓第六类 delete_action），初始 open，
// payload 原样往返。
func TestExceptionsRaiseAllKinds(t *testing.T) {
	d, expID := newExceptionsTest(t)
	kinds := []string{
		ExceptionEnvFailure, ExceptionEvidenceConflict, ExceptionBudgetExhausted,
		ExceptionGoalChanged, ExceptionCannotJudgeSafely, ExceptionDeleteAction,
	}
	for i, kind := range kinds {
		payload, _ := json.Marshal(map[string]any{"note": kind, "seq": i})
		id, err := d.RaiseException(expID, kind, payload, "human")
		if err != nil {
			t.Fatalf("立案 %s: %v", kind, err)
		}
		if id <= 0 {
			t.Fatalf("立案 %s 应返回正 id，实际 %d", kind, id)
		}
		e, err := d.ExceptionByID(id)
		if err != nil || e == nil {
			t.Fatalf("读回 %s: %+v err=%v", kind, e, err)
		}
		if e.TaskID != expID || e.Kind != kind || e.Status != ExceptionStatusOpen {
			t.Fatalf("%s 落库字段不符: %+v", kind, e)
		}
		if e.RaisedBy != "human" || e.ResolvedAt.Valid {
			t.Fatalf("%s 来源/处置时间不符: %+v", kind, e)
		}
		var got map[string]any
		if err := json.Unmarshal(e.Payload, &got); err != nil || got["note"] != kind {
			t.Fatalf("%s payload 应原样往返: %s err=%v", kind, e.Payload, err)
		}
		// open 口径可读出。
		open, err := d.OpenByTask(expID)
		if err != nil {
			t.Fatalf("OpenByTask: %v", err)
		}
		found := false
		for _, o := range open {
			if o.ID == id {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s 立案后应在 open 列表", kind)
		}
	}
}

// 卡面组②：第六类拒绝立案——显式报错、不落库、不静默。
func TestExceptionsRaiseRejectsUnknownKind(t *testing.T) {
	d, expID := newExceptionsTest(t)
	for _, kind := range []string{"scope_expansion", "", "ENV_FAILURE", "env_failure "} {
		if _, err := d.RaiseException(expID, kind, nil, "human"); err == nil {
			t.Fatalf("白名单外 kind %q 必须报错", kind)
		} else if !strings.Contains(err.Error(), "拒绝立案") {
			t.Fatalf("报错应明示拒绝立案，实际 %v", err)
		}
	}
	// 表里没有第六类的行（不静默改写成白名单内值）。
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM exceptions WHERE task_id=$1`, expID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("拒绝立案不得落库，实际 %d 行", n)
	}
	// 参数面：task_id 非法 / raised_by 空 / payload 非 JSON 同样拒绝。
	if _, err := d.RaiseException(0, ExceptionEnvFailure, nil, "human"); err == nil {
		t.Fatal("task_id=0 应报错")
	}
	if _, err := d.RaiseException(expID, ExceptionEnvFailure, nil, ""); err == nil {
		t.Fatal("raised_by 空应报错")
	}
	if _, err := d.RaiseException(expID, ExceptionEnvFailure, json.RawMessage(`{bad`), "human"); err == nil {
		t.Fatal("payload 非法 JSON 应报错")
	}
}

// 卡面组③：llm-proposal 立案初始 pending_review（不是 open），OpenByTask 不计。
func TestExceptionsLLMProposalPendingReview(t *testing.T) {
	d, expID := newExceptionsTest(t)
	id, err := d.RaiseException(expID, ExceptionCannotJudgeSafely, nil, RaiseByLLMProposal)
	if err != nil {
		t.Fatalf("llm-proposal 立案: %v", err)
	}
	e, err := d.ExceptionByID(id)
	if err != nil || e == nil {
		t.Fatalf("读回: %+v err=%v", e, err)
	}
	if e.Status != ExceptionStatusPendingReview {
		t.Fatalf("llm-proposal 应初始 pending_review，实际 %q", e.Status)
	}
	// pending_review 不进 open 角标口径（未复核不打扰人）。
	open, err := d.OpenByTask(expID)
	if err != nil {
		t.Fatalf("OpenByTask: %v", err)
	}
	if len(open) != 0 {
		t.Fatalf("pending_review 不得进 open 列表，实际 %d 条", len(open))
	}
	// 同 kind 的人工立案仍是 open——形态只由来源决定。
	id2, err := d.RaiseException(expID, ExceptionCannotJudgeSafely, nil, "human")
	if err != nil {
		t.Fatalf("人工立案: %v", err)
	}
	if e2, _ := d.ExceptionByID(id2); e2.Status != ExceptionStatusOpen {
		t.Fatalf("人工立案应初始 open，实际 %q", e2.Status)
	}
}

// 卡面组④：Resolve 落全字段（resolution/resolved_by/resolved_at + status）；
// 不存在或已终态报错（处置不可重复）。
func TestExceptionsResolveWritesAllFields(t *testing.T) {
	d, expID := newExceptionsTest(t)
	id, err := d.RaiseException(expID, ExceptionBudgetExhausted, nil, "supervisor")
	if err != nil {
		t.Fatalf("立案: %v", err)
	}
	// pending_review 也可被处置（复核即处置通道，D-01-W2 用）。
	pid, err := d.RaiseException(expID, ExceptionEvidenceConflict, nil, RaiseByLLMProposal)
	if err != nil {
		t.Fatalf("llm-proposal 立案: %v", err)
	}
	for _, rid := range []int64{id, pid} {
		if err := d.ResolveException(rid, "暂停任务换模型", "alice"); err != nil {
			t.Fatalf("处置 #%d: %v", rid, err)
		}
		e, err := d.ExceptionByID(rid)
		if err != nil || e == nil {
			t.Fatalf("读回 #%d: %+v err=%v", rid, e, err)
		}
		if e.Status != ExceptionStatusResolved {
			t.Fatalf("#%d 处置后应 resolved，实际 %q", rid, e.Status)
		}
		if e.Resolution != "暂停任务换模型" || e.ResolvedBy != "alice" || !e.ResolvedAt.Valid {
			t.Fatalf("#%d 处置三件套未落全: %+v", rid, e)
		}
		// 处置后不在 open 列表。
		open, _ := d.OpenByTask(expID)
		for _, o := range open {
			if o.ID == rid {
				t.Fatalf("#%d 处置后不得仍在 open 列表", rid)
			}
		}
	}
	// 二次处置报错；resolved_by 空报错；不存在的 id 报错。
	if err := d.ResolveException(id, "再来一次", "bob"); err == nil {
		t.Fatal("二次处置必须报错")
	}
	if err := d.ResolveException(id, "", ""); err == nil {
		t.Fatal("resolved_by 空应报错（即便已是终态，参数校验在前）")
	}
	if err := d.ResolveException(999999, "x", "bob"); err == nil {
		t.Fatal("不存在的 id 应报错")
	}
}

// 卡面组⑤：处置落审计恰好一条（action=exception.resolved，按 payload 的
// exception_id 过滤；Actor=resolvedBy，payload 带 task_id/kind）。
func TestExceptionsResolveAuditTrail(t *testing.T) {
	d, expID := newExceptionsTest(t)
	id, err := d.RaiseException(expID, ExceptionGoalChanged, nil, "human")
	if err != nil {
		t.Fatalf("立案: %v", err)
	}
	if err := d.ResolveException(id, "按新目标继续", "carol"); err != nil {
		t.Fatalf("处置: %v", err)
	}
	var n int
	var actor, kind string
	var taskID int64
	err = d.QueryRow(
		`SELECT count(*), max(actor), max(payload::jsonb->>'kind'), max((payload::jsonb->>'task_id')::bigint)
		  FROM audit_events
		  WHERE action='exception.resolved' AND payload::jsonb->>'exception_id'=$1`,
		strconv.FormatInt(id, 10),
	).Scan(&n, &actor, &kind, &taskID)
	if err != nil {
		t.Fatalf("审计计数: %v", err)
	}
	if n != 1 {
		t.Fatalf("处置应审计恰好一条，实际 %d 条", n)
	}
	if actor != "carol" {
		t.Fatalf("审计 Actor 应是 resolved_by，实际 %q", actor)
	}
	if kind != ExceptionGoalChanged || taskID != expID {
		t.Fatalf("审计 payload 应带 kind/task_id，实际 kind=%q task_id=%d", kind, taskID)
	}
	// 立案本身不落审计（卡面口径「审计一条」挂在处置上）：同 exception_id 无
	// 其他 action 的审计行。
	var other int
	if err := d.QueryRow(
		`SELECT count(*) FROM audit_events
		  WHERE payload::jsonb->>'exception_id'=$1 AND action<>'exception.resolved'`,
		strconv.FormatInt(id, 10),
	).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if other != 0 {
		t.Fatalf("立案不应落审计，实际 %d 条其他 action", other)
	}
}

// 辅助：异常任务（无任何异常）的 OpenByTask 返回空切片而非 nil。
func TestExceptionsOpenByTaskEmptySlice(t *testing.T) {
	d, expID := newExceptionsTest(t)
	open, err := d.OpenByTask(expID)
	if err != nil {
		t.Fatalf("OpenByTask: %v", err)
	}
	if open == nil || len(open) != 0 {
		t.Fatalf("无异常应返回空切片，实际 %+v", open)
	}
}
