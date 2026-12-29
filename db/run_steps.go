package db

// D 组 2C：DB 原生幂等步骤账（run_steps）存取层。
//
// 分阶段加法的第一阶段：只新增独立表 + 事务内认领/完成/只读状态原语，
// 不重写主执行引擎、不动 SoD 与审计链。后续灰度扩展只需在更多「可安全幂等
// 重放的业务步骤」上调用 ClaimRunStepTx / CompleteRunStepTx。
//
// 接线（Tier-0，本单元内同步完成）：EnsureRunStepsSchema 在 db/db.go 的 Open
// 启动段点名，runStepsSchemaReady 在 db/role.go markRuntimeSchemasReady 登记
//（db/schema_ready_test.go 的两条不变量机器核对）。

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

//go:embed schema_run_steps.sql
var runStepsSchemaSQL string

// runStepsSchemaReady 按 *sql.DB 记 run_steps schema 已应用（与其余层同款 memo）。
var runStepsSchemaReady sync.Map

var (
	// ErrRunStepPayloadConflict 表示同 (workflow_id, step_key) 已被不同 payload_hash 认领，
	// 明确拒绝静默复用已有 result。
	ErrRunStepPayloadConflict = errors.New("run step payload conflict")
	// ErrRunStepNotFound 表示待完成/释放的台账行不存在。
	ErrRunStepNotFound = errors.New("run step not found")
)

// EnsureRunStepsSchema 幂等应用 run_steps DDL（CREATE TABLE IF NOT EXISTS）。
func (d *DB) EnsureRunStepsSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := runStepsSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(runStepsSchemaSQL); err != nil {
		return fmt.Errorf("应用 run steps schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	runStepsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensureRunStepsSchema() error { return d.EnsureRunStepsSchema() }

// ClaimRunStepTx 在调用方事务内用 INSERT ... ON CONFLICT DO NOTHING RETURNING
// 原子认领一条 (workflow_id, step_key) 业务步骤。
//
//   - claimed=true：本事务赢得认领；事务提交后生效，回滚则不落账；
//   - claimed=false 且 err=nil：同 key 已存在且 payload_hash 一致，existingResult
//     为已落结果（尚未完成时可能为 nil），调用方应跳过执行并复用结果；
//   - err=ErrRunStepPayloadConflict：同 key 已存在但 payload_hash 不同，明确冲突，
//     绝不把不同入参的步骤结果静默复用。
//
// 仅用于可安全幂等重放的业务步骤：不存一次性 SoD 凭证、不进审计链。
func ClaimRunStepTx(ctx context.Context, tx *sql.Tx, workflowID, stepKey, payloadHash string) (claimed bool, existingResult json.RawMessage, err error) {
	if tx == nil {
		return false, nil, errors.New("run steps 认领需要事务")
	}
	if workflowID == "" || stepKey == "" || payloadHash == "" {
		return false, nil, errors.New("run steps 认领参数（workflow_id/step_key/payload_hash）不能为空")
	}
	var status string
	err = tx.QueryRowContext(ctx, `INSERT INTO run_steps (workflow_id, step_key, payload_hash, status)
		VALUES ($1, $2, $3, 'claimed')
		ON CONFLICT (workflow_id, step_key) DO NOTHING
		RETURNING status`, workflowID, stepKey, payloadHash).Scan(&status)
	if err == nil {
		return true, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, nil, fmt.Errorf("认领 run step 失败: %w", err)
	}
	var storedHash string
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT payload_hash, result FROM run_steps
		WHERE workflow_id=$1 AND step_key=$2`, workflowID, stepKey).Scan(&storedHash, &raw); err != nil {
		return false, nil, fmt.Errorf("读取已认领 run step 失败: %w", err)
	}
	if storedHash != payloadHash {
		return false, nil, fmt.Errorf("%w: (%s, %s) 已有 hash=%s，本次 hash=%s",
			ErrRunStepPayloadConflict, workflowID, stepKey, storedHash, payloadHash)
	}
	return false, json.RawMessage(raw), nil
}

// CompleteRunStepTx 在调用方事务内把已认领步骤置 completed 并落 result。
// result 为空时保留原 result（可为 NULL）；行不存在返回 ErrRunStepNotFound。
func CompleteRunStepTx(ctx context.Context, tx *sql.Tx, workflowID, stepKey string, result json.RawMessage) error {
	if tx == nil {
		return errors.New("完成 run step 需要事务")
	}
	if workflowID == "" || stepKey == "" {
		return errors.New("run steps 完成参数（workflow_id/step_key）不能为空")
	}
	var payload *string
	if len(result) > 0 {
		s := string(result)
		payload = &s
	}
	res, err := tx.ExecContext(ctx, `UPDATE run_steps
		SET status='completed', result=COALESCE($3::text::jsonb, result), updated_at=now()
		WHERE workflow_id=$1 AND step_key=$2`, workflowID, stepKey, payload)
	if err != nil {
		return fmt.Errorf("完成 run step 失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("完成 run step 影响行数读取失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: (%s, %s)", ErrRunStepNotFound, workflowID, stepKey)
	}
	return nil
}

// ReleaseRunStepTx 在调用方事务内补偿释放「已认领但未完成」的步骤（可回滚语义）：
// 仅删 status='claimed' 的行，绝不抹掉已 completed 的结果。
func ReleaseRunStepTx(ctx context.Context, tx *sql.Tx, workflowID, stepKey string) (bool, error) {
	if tx == nil {
		return false, errors.New("释放 run step 需要事务")
	}
	if workflowID == "" || stepKey == "" {
		return false, errors.New("run steps 释放参数（workflow_id/step_key）不能为空")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM run_steps
		WHERE workflow_id=$1 AND step_key=$2 AND status='claimed'`, workflowID, stepKey)
	if err != nil {
		return false, fmt.Errorf("释放 run step 失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("释放 run step 影响行数读取失败: %w", err)
	}
	return n == 1, nil
}

// RunStepStatus 只读查询某步骤的状态与已落结果；不存在返回 ("", nil, nil)。
func (d *DB) RunStepStatus(ctx context.Context, workflowID, stepKey string) (status string, result json.RawMessage, err error) {
	if d == nil || d.DB == nil {
		return "", nil, errors.New("数据库未装配")
	}
	if err := d.ensureRunStepsSchema(); err != nil {
		return "", nil, err
	}
	var raw []byte
	err = d.QueryRowContext(ctx, `SELECT status, result FROM run_steps
		WHERE workflow_id=$1 AND step_key=$2`, workflowID, stepKey).Scan(&status, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("读取 run step 状态失败: %w", err)
	}
	return status, json.RawMessage(raw), nil
}
