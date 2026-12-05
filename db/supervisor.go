package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	_ "embed"
)

//go:embed schema_supervisor.sql
var supervisorSchemaSQL string

// supervisorSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var supervisorSchemaReady sync.Map

// ErrSupervisorNotFound 表示任务不存在或已删除，监督器没有可锁的行。
var ErrSupervisorNotFound = errors.New("监督器：任务不存在")

// SupervisorHistRow 是一条迁移历史。Task 侧的 id 是 explorations.id（卡面的 task_id）。
type SupervisorHistRow struct {
	ExplorationID int64
	From          string
	To            string
	Event         string
	Actor         string
	Reason        string
	At            time.Time
}

// EnsureSupervisorSchema 幂等补上监督器列和历史表。
// 启动期用迁移连接调用；运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
func (d *DB) EnsureSupervisorSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := supervisorSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(supervisorSchemaSQL); err != nil {
		return fmt.Errorf("应用监督器 schema 失败: %w", err)
	}
	supervisorSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// SupervisorSnapshot 读任务当前监督器状态和进入时间。
func (d *DB) SupervisorSnapshot(ctx context.Context, taskID int64) (state string, entered time.Time, err error) {
	if err := d.EnsureSupervisorSchema(); err != nil {
		return "", time.Time{}, err
	}
	err = d.QueryRowContext(ctx, `
SELECT e.supervisor_state, e.supervisor_entered_at
  FROM tasks t
  JOIN explorations e ON e.id = t.exploration_id
 WHERE t.id = $1 AND t.deleted_at IS NULL`, taskID).Scan(&state, &entered)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, ErrSupervisorNotFound
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return state, entered, nil
}

// ListSupervisorHistory 按发生顺序返回这个任务的迁移。
// 历史行的 task_id 是探索 id，这里用 tasks.id 去连。
func (d *DB) ListSupervisorHistory(ctx context.Context, taskID int64) ([]SupervisorHistRow, error) {
	if err := d.EnsureSupervisorSchema(); err != nil {
		return nil, err
	}
	var exists bool
	if err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, taskID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrSupervisorNotFound
	}
	rows, err := d.QueryContext(ctx, `
SELECT h.task_id, h.from_state, h.to_state, h.event_kind, h.actor, h.reason, h.created_at
  FROM supervisor_history h
  JOIN tasks t ON t.exploration_id = h.task_id
 WHERE t.id = $1 AND t.deleted_at IS NULL
 ORDER BY h.created_at, h.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SupervisorHistRow
	for rows.Next() {
		var row SupervisorHistRow
		if err := rows.Scan(&row.ExplorationID, &row.From, &row.To, &row.Event, &row.Actor, &row.Reason, &row.At); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// MutateSupervisor 在探索行锁里裁决并提交一次迁移。
// decide 必须是纯函数：它跑在持有 FOR UPDATE 的事务里，不能再去查库。
// apply=false 或目标等于当前状态时不写历史，状态不变。
// 返回的 from 是锁内读到的当前状态。applied 表示确实写了一行历史。
func (d *DB) MutateSupervisor(ctx context.Context, taskID int64, decide func(current string) (to, eventKind, actor, reason string, apply bool)) (from, to string, applied bool, err error) {
	if err := d.EnsureSupervisorSchema(); err != nil {
		return "", "", false, err
	}
	if decide == nil {
		return "", "", false, errors.New("监督器缺少裁决函数")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return "", "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	var expID int64
	err = tx.QueryRowContext(ctx, `
SELECT e.id, e.supervisor_state
  FROM tasks t
  JOIN explorations e ON e.id = t.exploration_id
 WHERE t.id = $1 AND t.deleted_at IS NULL
 FOR UPDATE OF e`, taskID).Scan(&expID, &from)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, ErrSupervisorNotFound
	}
	if err != nil {
		return "", "", false, err
	}
	next, eventKind, actor, reason, apply := decide(from)
	if !apply || next == from {
		return from, from, false, nil
	}
	if actor == "" {
		actor = "system"
	}
	if _, err = tx.ExecContext(ctx, `
UPDATE explorations
   SET supervisor_state = $2,
       supervisor_entered_at = now()
 WHERE id = $1`, expID, next); err != nil {
		return from, from, false, err
	}
	if _, err = tx.ExecContext(ctx, `
INSERT INTO supervisor_history (task_id, from_state, to_state, event_kind, actor, reason)
VALUES ($1,$2,$3,$4,$5,$6)`, expID, from, next, eventKind, actor, reason); err != nil {
		return from, from, false, err
	}
	if err = tx.Commit(); err != nil {
		return from, from, false, err
	}
	return from, next, true, nil
}

// SupervisorClock 是一条已打开监督器、且还没到终态或暂停的任务时钟。
type SupervisorClock struct {
	TaskID  int64
	State   string
	Entered time.Time
}

// ListSupervisorClocks 列出需要检查 max_stay 的任务。
// 没打开开关的任务不在结果里，扫描不会碰它们。
func (d *DB) ListSupervisorClocks(ctx context.Context) ([]SupervisorClock, error) {
	if err := d.EnsureSupervisorSchema(); err != nil {
		return nil, err
	}
	rows, err := d.QueryContext(ctx, `
SELECT t.id, e.supervisor_state, e.supervisor_entered_at
  FROM tasks t
  JOIN explorations e ON e.id = t.exploration_id
 WHERE t.supervisor_enabled
   AND t.deleted_at IS NULL
   AND e.supervisor_state NOT IN ('DONE','FAILED','ABORTED','PAUSED')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SupervisorClock
	for rows.Next() {
		var row SupervisorClock
		if err := rows.Scan(&row.TaskID, &row.State, &row.Entered); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// TaskSupervisorEnabled 报告这个任务有没有打开监督器。
// 读失败由调用方决定；本函数不把错误折成 false。
func (d *DB) TaskSupervisorEnabled(ctx context.Context, taskID int64) (bool, error) {
	if err := d.EnsureSupervisorSchema(); err != nil {
		return false, err
	}
	var on bool
	err := d.QueryRowContext(ctx, `
SELECT supervisor_enabled FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrSupervisorNotFound
	}
	return on, err
}

// SetTaskSupervisorEnabled 打开或关闭监督器。默认是关闭。
// 从关闭拨到打开、且状态仍是 PREPARING 时，把进入时间拨到现在，
// 避免存量行的迁移时刻一打开就算超时。
func (d *DB) SetTaskSupervisorEnabled(ctx context.Context, taskID int64, on bool) error {
	if err := d.EnsureSupervisorSchema(); err != nil {
		return err
	}
	res, err := d.ExecContext(ctx, `
UPDATE tasks SET supervisor_enabled=$2 WHERE id=$1 AND deleted_at IS NULL`, taskID, on)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrSupervisorNotFound
	}
	if !on {
		return nil
	}
	_, err = d.ExecContext(ctx, `
UPDATE explorations e
   SET supervisor_entered_at = now()
  FROM tasks t
 WHERE t.id = $1 AND t.deleted_at IS NULL
   AND e.id = t.exploration_id
   AND e.supervisor_state = 'PREPARING'`, taskID)
	return err
}
