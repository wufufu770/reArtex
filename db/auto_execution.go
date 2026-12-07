package db

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

//go:embed schema_auto_execution.sql
var autoExecutionSchemaSQL string

// autoExecutionSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var autoExecutionSchemaReady sync.Map

// 判定来源两值（AUTO-05 落列）：difficulty_mode 与 execution_depth_mode
// 共用一套。auto=AUTO 判定可写；manual=用户锁定，AUTO 判定不得改写
// （AUTO-03 第 6 步纪律，ApplyTaskAutoDecision 的 CASE 保护兑现它）。
const (
	TaskAutoModeAuto   = "auto"
	TaskAutoModeManual = "manual"
)

// resolved_topology 两值（运行期解析结果）。execution_topology=auto 时由
// 拓扑路由（AUTO-20/43）解析，落点只能是这两值之一。
const (
	TaskResolvedTopologySingle    = "single"
	TaskResolvedTopologyDelegated = "delegated"
)

// ValidTaskAutoMode 报告 s 是否为判定来源两值。大小写敏感，不接受空串
// （列 NOT NULL DEFAULT，无「未设置」态）。
func ValidTaskAutoMode(s string) bool {
	switch s {
	case TaskAutoModeAuto, TaskAutoModeManual:
		return true
	}
	return false
}

// ValidTaskResolvedTopology 报告 s 是否为解析结果两值。空串不是合法值。
func ValidTaskResolvedTopology(s string) bool {
	switch s {
	case TaskResolvedTopologySingle, TaskResolvedTopologyDelegated:
		return true
	}
	return false
}

// EnsureAutoExecutionSchema 幂等补上 tasks 的 AUTO 执行档九列 + 五约束 +
// 拓扑索引。存量任务 difficulty_mode/execution_depth_mode 首次落列标
// manual（升级不自动改写历史判定），列默认随即翻 auto 供新任务走 AUTO
// 判定——语义见 schema_auto_execution.sql 头注。启动期用迁移连接调用；
// 运行期连接被标成就位后不再执行 DDL。
func (d *DB) EnsureAutoExecutionSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := autoExecutionSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(autoExecutionSchemaSQL); err != nil {
		return fmt.Errorf("应用 AUTO 执行档 schema 失败: %w", err)
	}
	autoExecutionSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ApplyTaskAutoDecision 把一份判定落到任务行并返回更新后的任务。
//
// 单条 UPDATE 同版本写 difficulty(+reason)/execution_depth/execution_topology/
// resolved_topology/auto_confidence/auto_reason/auto_fallback/auto_decided_at
// ——卡面「同一版本更新」纪律，不留半新半旧的中间态。
//
// manual 锁定不被改写（AUTO-03 第 6 步）：difficulty 受 difficulty_mode=
// manual 保护，execution_depth 受 execution_depth_mode 同款保护；判定即使
// 来自规则回退也越不过用户锁定。拓扑建议为 auto 时 resolved_topology 维持
// 原值（解析属拓扑路由 AUTO-20/43），single/delegated 直写。
//
// 任务不存在/已删除返回 (nil, nil)；判定非法先于 SQL 拒绝，行保持原值。
func (d *DB) ApplyTaskAutoDecision(taskID int64, dec AutoDecision) (*Task, error) {
	if taskID <= 0 {
		return nil, fmt.Errorf("task id 必须为正")
	}
	if err := ValidAutoDecision(dec); err != nil {
		return nil, err
	}
	if err := d.EnsureAutoExecutionSchema(); err != nil {
		return nil, err
	}
	reason, err := json.Marshal(map[string]string{"rationale": dec.Rationale})
	if err != nil {
		return nil, err
	}
	task, err := scanTask(d.QueryRow(`UPDATE tasks SET
	difficulty = CASE WHEN difficulty_mode=$2 THEN difficulty ELSE $3 END,
	difficulty_reason = CASE WHEN difficulty_mode=$2 THEN difficulty_reason ELSE $4 END,
	execution_depth = CASE WHEN execution_depth_mode=$2 THEN execution_depth ELSE $5 END,
	execution_topology = $6,
	resolved_topology = CASE
		WHEN $6=$7 THEN $7
		WHEN $6=$8 THEN $8
		ELSE resolved_topology END,
	auto_confidence = $9,
	auto_reason = $10::jsonb,
	auto_fallback = $11,
	auto_decided_at = now()
WHERE id=$1 AND deleted_at IS NULL
RETURNING `+taskCols,
		taskID, TaskAutoModeManual, dec.Difficulty, dec.Rationale, dec.ExecutionDepth,
		dec.ExecutionTopology, TaskResolvedTopologySingle, TaskResolvedTopologyDelegated,
		dec.Confidence, string(reason), dec.Fallback))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return task, nil
}
