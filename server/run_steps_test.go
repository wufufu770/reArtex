package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

// D 组 2C：DB 原生幂等步骤账（run_steps）的库层原语与自愈 requeue 首条接线。
// 用例共享 server 包派生库 ⇒ 每条用例用独立 workflow_id 前缀隔离。

func runStepsTestDB(t *testing.T) *db.DB {
	t.Helper()
	s, pg := taskHallTestServer(t)
	_ = s
	if err := pg.EnsureRunStepsSchema(); err != nil {
		t.Fatalf("EnsureRunStepsSchema: %v", err)
	}
	return pg
}

func runStepsBegin(t *testing.T, pg *db.DB) (*sql.Tx, context.Context) {
	t.Helper()
	ctx := context.Background()
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	return tx, ctx
}

// runStepsJSONEqual 比对 JSONB 语义（PG 会重排键序与空白，不能逐字节比对）。
func runStepsJSONEqual(a, b json.RawMessage) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func runStepsStatusInTx(ctx context.Context, tx *sql.Tx, wf, key string) (string, json.RawMessage, error) {
	var status string
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT status, result FROM run_steps WHERE workflow_id=$1 AND step_key=$2`,
		wf, key).Scan(&status, &raw); err != nil {
		return "", nil, err
	}
	return status, json.RawMessage(raw), nil
}

// TestRunStepsClaimIdempotent：同 key 幂等认领 + 完成后复用 result；
// 只读 RunStepStatus 可查状态与结果，且台账不进审计链。
func TestRunStepsClaimIdempotent(t *testing.T) {
	pg := runStepsTestDB(t)
	const wf = "wf-run-steps-idem"
	const key = "step:step-1"
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	tx, ctx := runStepsBegin(t, pg)
	claimed, existing, err := db.ClaimRunStepTx(ctx, tx, wf, key, hash)
	if err != nil || !claimed || len(existing) != 0 {
		t.Fatalf("首次认领应成功，实际 claimed=%v existing=%s err=%v", claimed, existing, err)
	}
	if status, res, err := runStepsStatusInTx(ctx, tx, wf, key); err != nil || status != "claimed" || len(res) != 0 {
		t.Fatalf("事务内状态应为 claimed，实际 %s/%s err=%v", status, res, err)
	}
	result := json.RawMessage(`{"enqueued":true,"round":1}`)
	if err := db.CompleteRunStepTx(ctx, tx, wf, key, result); err != nil {
		t.Fatalf("完成步骤: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交: %v", err)
	}
	if status, res, err := pg.RunStepStatus(ctx, wf, key); err != nil || status != "completed" || !runStepsJSONEqual(res, result) {
		t.Fatalf("提交后应 completed 且留下结果，实际 %s/%s err=%v", status, res, err)
	}

	// 同 key 重复认领：claimed=false，返回既有 result（不重放业务）。
	tx2, ctx2 := runStepsBegin(t, pg)
	claimed, existing, err = db.ClaimRunStepTx(ctx2, tx2, wf, key, hash)
	if err != nil || claimed || !runStepsJSONEqual(existing, result) {
		t.Fatalf("重复认领应跳过并留结果，实际 claimed=%v existing=%s err=%v", claimed, existing, err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("提交重复认领事务: %v", err)
	}

	// 不存在的步骤只读返回空。
	if status, res, err := pg.RunStepStatus(ctx2, wf, "step:missing"); err != nil || status != "" || res != nil {
		t.Fatalf("不存在步骤应返回空，实际 %s/%s err=%v", status, res, err)
	}
	// 台账不进审计链。
	var audits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE payload::text LIKE '%wf-run-steps-idem%'`).Scan(&audits); err != nil {
		t.Fatalf("查审计链: %v", err)
	}
	if audits != 0 {
		t.Fatalf("run_steps 台账不得进审计链，实际命中 %d 条", audits)
	}
}

// TestRunStepsPayloadConflict：同 key 不同 payload_hash 明确冲突，防静默复用。
func TestRunStepsPayloadConflict(t *testing.T) {
	pg := runStepsTestDB(t)
	const wf = "wf-run-steps-conflict"
	const key = "step:payload-sensitive"
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)

	tx, ctx := runStepsBegin(t, pg)
	claimed, _, err := db.ClaimRunStepTx(ctx, tx, wf, key, hashA)
	if err != nil || !claimed {
		t.Fatalf("首次认领失败: claimed=%v err=%v", claimed, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx2, ctx2 := runStepsBegin(t, pg)
	claimed, _, err = db.ClaimRunStepTx(ctx2, tx2, wf, key, hashB)
	if !errors.Is(err, db.ErrRunStepPayloadConflict) || claimed {
		t.Fatalf("同 key 不同 hash 应返回明确冲突错误，实际 claimed=%v err=%v", claimed, err)
	}
	_ = tx2.Rollback()

	status, _, err := pg.RunStepStatus(ctx2, wf, key)
	if err != nil || status != "claimed" {
		t.Fatalf("冲突不得改写原台账，实际 status=%s err=%v", status, err)
	}
}

// TestRunStepsTxRollbackNoLedger：事务回滚后认领与完成都不落账；
// ReleaseRunStepTx 仅释放未完成的认领，不抹掉已完成结果。
func TestRunStepsTxRollbackNoLedger(t *testing.T) {
	pg := runStepsTestDB(t)
	const wf = "wf-run-steps-rollback"
	const key = "step:rolled-back"
	hash := strings.Repeat("c", 64)
	ctx := context.Background()

	tx, _ := runStepsBegin(t, pg)
	if claimed, _, err := db.ClaimRunStepTx(ctx, tx, wf, key, hash); err != nil || !claimed {
		t.Fatalf("认领失败: %v", err)
	}
	if err := db.CompleteRunStepTx(ctx, tx, wf, key, json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatalf("完成失败: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if status, res, err := pg.RunStepStatus(ctx, wf, key); err != nil || status != "" || res != nil {
		t.Fatalf("事务回滚后不得落账，实际 %s/%s err=%v", status, res, err)
	}

	// 认领后补偿释放（业务未入队）：行消失，可再次认领。
	tx2, ctx2 := runStepsBegin(t, pg)
	if claimed, _, err := db.ClaimRunStepTx(ctx2, tx2, wf, key, hash); err != nil || !claimed {
		t.Fatalf("再次认领失败: %v", err)
	}
	if released, err := db.ReleaseRunStepTx(ctx2, tx2, wf, key); err != nil || !released {
		t.Fatalf("释放认领失败: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	if status, _, err := pg.RunStepStatus(ctx2, wf, key); err != nil || status != "" {
		t.Fatalf("释放后应无台账行，实际 %s err=%v", status, err)
	}

	tx3, ctx3 := runStepsBegin(t, pg)
	if claimed, _, err := db.ClaimRunStepTx(ctx3, tx3, wf, key, hash); err != nil || !claimed {
		t.Fatalf("释放后应可重新认领，实际 claimed=%v err=%v", claimed, err)
	}
	if err := tx3.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestRunStepsSelfHealRequeueDedupe：自愈 requeue 用 run_steps 旁挂去重——
// 同一次结算的重复回调命中同 key 直接跳过、不重复入队且保留既有 result；
// 而新一轮真实 429（RATE_LIMITED 不计 retries，但 content_version 结算纪元递增）
// 必须获得新的 step_key 并继续 requeue，不得被打死为 blocked。
func TestRunStepsSelfHealRequeueDedupe(t *testing.T) {
	s, pg, task, ps, _ := newSelfHealTest(t, "幂等 requeue")
	intent, intentID := selfHealIntent(t, task, ps, "限流幂等意图", 2)
	rateLimitErr := errors.New("provider error: status 429 too many requests")
	reason := string(newFailure(agent.ErrRateLimited, true).Kind)

	if err := transitionIntentState(task.Store, intentID, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, intentID, "running", "blocked"); err != nil {
		t.Fatal(err)
	}
	epoch1, err := task.Store.IntentContentVersion(intentID)
	if err != nil {
		t.Fatal(err)
	}
	wfID, stepKey1, _ := selfHealRunStepIdentity(task, intent, reason, 0, epoch1)
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonModelError, rateLimitErr)
	if st, err := task.Store.IntentState(intentID); err != nil || st != "open" {
		t.Fatalf("首次应 requeue 回 open，实际 %s err=%v", st, err)
	}
	status, firstResult, err := pg.RunStepStatus(context.Background(), wfID, stepKey1)
	if err != nil || status != "completed" {
		t.Fatalf("首次 requeue 应落账 completed（key=%s），实际 %s/%s err=%v", stepKey1, status, firstResult, err)
	}
	var firstPayload map[string]any
	if err := json.Unmarshal(firstResult, &firstPayload); err != nil || firstPayload["state"] != "open" {
		t.Fatalf("首次 requeue 结果应含 state=open，实际 %s err=%v", firstResult, err)
	}

	// 同一次结算的重复回调（未发生新的状态迁移，content_version 不变）→ 幂等跳过。
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonModelError, rateLimitErr)
	if st, err := task.Store.IntentState(intentID); err != nil || st != "open" {
		t.Fatalf("重复结算回调应幂等跳过（维持 open），实际 %s err=%v", st, err)
	}
	status, secondResult, err := pg.RunStepStatus(context.Background(), wfID, stepKey1)
	if err != nil || status != "completed" || !runStepsJSONEqual(secondResult, firstResult) {
		t.Fatalf("重复结算应保留既有结果，实际 %s/%s err=%v", status, secondResult, err)
	}
	var rows int
	if err := pg.QueryRow(`SELECT count(*) FROM run_steps WHERE workflow_id=$1`, wfID).Scan(&rows); err != nil {
		t.Fatalf("查 run_steps: %v", err)
	}
	if rows != 1 {
		t.Fatalf("同一结算应只有一条台账行，实际 %d", rows)
	}

	// 新一轮真实 429 结算（open→running→blocked 使结算纪元递增，retries_used 仍为 0）
	// 必须可再次 requeue，不能被上一轮 completed 行打死。
	if err := transitionIntentState(task.Store, intentID, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, intentID, "running", "blocked"); err != nil {
		t.Fatal(err)
	}
	epoch2, err := task.Store.IntentContentVersion(intentID)
	if err != nil {
		t.Fatal(err)
	}
	if epoch2 <= epoch1 {
		t.Fatalf("新一轮结算纪元必须严格递增: epoch1=%d epoch2=%d", epoch1, epoch2)
	}
	_, stepKey2, _ := selfHealRunStepIdentity(task, intent, reason, 0, epoch2)
	if stepKey2 == stepKey1 {
		t.Fatalf("新一轮结算不得复用幂等键: %s", stepKey2)
	}
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonModelError, rateLimitErr)
	if st, err := task.Store.IntentState(intentID); err != nil || st != "open" {
		t.Fatalf("二次真实 429 应继续 requeue 回 open，实际 %s err=%v", st, err)
	}
	status, _, err = pg.RunStepStatus(context.Background(), wfID, stepKey2)
	if err != nil || status != "completed" {
		t.Fatalf("二次 requeue 应落账 completed（key=%s），实际 %s err=%v", stepKey2, status, err)
	}
	used, _, err := planRetryBudget(ps, intentID)
	if err != nil || used != 0 {
		t.Fatalf("限流 requeue 与跳过均不计 retries，实际 %d err=%v", used, err)
	}
}
