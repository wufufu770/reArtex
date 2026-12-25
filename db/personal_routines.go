package db

// PA-DUET-3（0.18.234）Owner 例行巡检（Routines）存取层。
//
// 职责边界：本层只做幂等建表、CRUD 与 (routine, window) 认领的库层去重；
// 动作枚举、窗口计算、确定性草稿模板与调度接线全在 server/personal_routines.go。
// 与 db/personal.go 同款单例 Owner 纪律：owner_id 恒为 0，CHECK 挡住第二组行。
//
// 接线提示（Tier-0，父会话负责）：EnsurePersonalRoutinesSchema 需在 db/db.go
// 启动段点名，personalRoutinesSchemaReady 需在 db/role.go markRuntimeSchemasReady
// 登记（由 db/schema_ready_test.go 的两条不变量机器核对）。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

//go:embed schema_personal_routines.sql
var personalRoutinesSchemaSQL string

// personalRoutinesSchemaReady 按 *sql.DB 记 schema 应用状态（与 personalSchemaReady 同款）。
var personalRoutinesSchemaReady sync.Map

// EnsurePersonalRoutinesSchema 应用 routines DDL（幂等，重复启动不报错）。
func (d *DB) EnsurePersonalRoutinesSchema() error {
	if _, ok := personalRoutinesSchemaReady.Load(d.DB); ok {
		return nil
	}
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	if _, err := d.Exec(personalRoutinesSchemaSQL); err != nil {
		return fmt.Errorf("应用 personal routines schema 失败: %w", err)
	}
	personalRoutinesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensurePersonalRoutinesSchema() error { return d.EnsurePersonalRoutinesSchema() }

// PersonalRoutine 是一条 Owner 例行巡检配置。
type PersonalRoutine struct {
	ID            int64     `json:"id"`
	OwnerID       int64     `json:"owner_id"`
	Name          string    `json:"name"`
	Action        string    `json:"action"`
	IntervalHours int64     `json:"interval_hours"`
	Enabled       bool      `json:"enabled"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

const personalRoutineCols = `id, owner_id, name, action, interval_hours, enabled, created_at, updated_at`

func scanPersonalRoutine(row rowScanner) (*PersonalRoutine, error) {
	var r PersonalRoutine
	if err := row.Scan(&r.ID, &r.OwnerID, &r.Name, &r.Action, &r.IntervalHours,
		&r.Enabled, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
	}
	return &r, nil
}

// PersonalRoutineRun 是一次 (routine, window) 的幂等落账与待审草稿。
type PersonalRoutineRun struct {
	ID        int64           `json:"id"`
	RoutineID int64           `json:"routine_id"`
	WindowKey string          `json:"window_key"`
	Action    string          `json:"action"`
	Draft     json.RawMessage `json:"draft"`
	CreatedAt time.Time       `json:"created_at"`
}

// CreatePersonalRoutine 新建一条例行巡检配置（owner_id 恒为 0）。
func (d *DB) CreatePersonalRoutine(name, action string, intervalHours int64, enabled bool) (*PersonalRoutine, error) {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return nil, err
	}
	if name == "" || action == "" || intervalHours < 1 || intervalHours > 168 {
		return nil, fmt.Errorf("例行巡检参数非法")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO personal_routines (owner_id, name, action, interval_hours, enabled)
		VALUES (0, $1, $2, $3, $4) RETURNING id`, name, action, intervalHours, enabled).Scan(&id); err != nil {
		return nil, fmt.Errorf("例行巡检创建失败: %w", err)
	}
	return d.GetPersonalRoutine(id)
}

// GetPersonalRoutine 按 id 取巡检配置；不存在返回 (nil, nil)。
func (d *DB) GetPersonalRoutine(id int64) (*PersonalRoutine, error) {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return nil, err
	}
	r, err := scanPersonalRoutine(d.QueryRow(`SELECT `+personalRoutineCols+`
		FROM personal_routines WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// ListPersonalRoutines 列全部巡检配置（id 升序，确定性顺序）。
func (d *DB) ListPersonalRoutines() ([]*PersonalRoutine, error) {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT ` + personalRoutineCols + ` FROM personal_routines ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalRoutine{}
	for rows.Next() {
		r, err := scanPersonalRoutine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetPersonalRoutineConfig 更新名称/动作/间隔（枚举与 CHECK 双重把关）。
func (d *DB) SetPersonalRoutineConfig(id int64, name, action string, intervalHours int64) error {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`UPDATE personal_routines
		SET name=$2, action=$3, interval_hours=$4, updated_at=now() WHERE id=$1`,
		id, name, action, intervalHours)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("例行巡检不存在")
	}
	return nil
}

// SetPersonalRoutineEnabled 启停一条巡检（暂停/恢复即时生效——调度器只读 enabled 行）。
func (d *DB) SetPersonalRoutineEnabled(id int64, enabled bool) error {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`UPDATE personal_routines SET enabled=$2, updated_at=now() WHERE id=$1`, id, enabled)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("例行巡检不存在")
	}
	return nil
}

// DeletePersonalRoutine 删除巡检配置（run 行随外键级联清理）。
func (d *DB) DeletePersonalRoutine(id int64) error {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`DELETE FROM personal_routines WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("例行巡检不存在")
	}
	return nil
}

// ClaimPersonalRoutineRun 按 (routine, window) 原子认领一次巡检落账；
// 返回 claimed=false 表示该窗口已落过（幂等），或认领瞬间巡检已被暂停/删除。
// draft 为确定性待审草稿 JSON，不写入任何任务/委派状态。
func (d *DB) ClaimPersonalRoutineRun(routineID int64, windowKey, action string, draft any) (bool, error) {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return false, err
	}
	blob, err := json.Marshal(draft)
	if err != nil {
		return false, err
	}
	res, err := d.Exec(`INSERT INTO personal_routine_runs (routine_id, window_key, action, draft)
		SELECT $1, $2, $3, $4::jsonb
		WHERE EXISTS (SELECT 1 FROM personal_routines WHERE id=$1 AND enabled)
		ON CONFLICT (routine_id, window_key) DO NOTHING`, routineID, windowKey, action, string(blob))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListPersonalRoutineRuns 列最近落账（只读诊断面，不暴露原文提示词）。
func (d *DB) ListPersonalRoutineRuns(routineID int64, limit int) ([]*PersonalRoutineRun, error) {
	if err := d.ensurePersonalRoutinesSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := d.Query(`SELECT id, routine_id, window_key, action, draft, created_at
		FROM personal_routine_runs WHERE routine_id=$1 ORDER BY id DESC LIMIT $2`, routineID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalRoutineRun{}
	for rows.Next() {
		var r PersonalRoutineRun
		if err := rows.Scan(&r.ID, &r.RoutineID, &r.WindowKey, &r.Action, &r.Draft, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}
