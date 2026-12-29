package db

// J-01（0.15.219）持久 Owner 上下文——五张表的访问层。职责边界：本层是纯
// 存取（建表幂等 + CRUD + 状态机由 CHECK 约束兜底）；偏好白名单、凭据拦截、
// 四级合并优先级在 server/personal_memory.go（业务规则不进存储层）。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// rowScanner 统一 *sql.Row 与 *sql.Rows 的 Scan 入口（与 context_snapshot.go
// 同一口径——单行走 QueryRow，列表走 rows.Next）。
type rowScanner interface{ Scan(dest ...any) error }

// personalSchemaSQL 是五张表的 DDL（db/schema_personal.sql，幂等）。
//
//go:embed schema_personal.sql
var personalSchemaSQL string

// personalSchemaReady 按 *sql.DB 记 schema 应用状态（与 EnsureVetoSchema 同款缓存）。
var personalSchemaReady sync.Map

// EnsurePersonalSchema 应用持久 Owner 上下文 DDL（幂等，重复启动不报错）。
func (d *DB) EnsurePersonalSchema() error {
	if _, ok := personalSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(personalSchemaSQL); err != nil {
		return fmt.Errorf("应用 personal schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	personalSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensurePersonalSchema() error { return d.EnsurePersonalSchema() }

// PersonalProject 是一个渗透测试项目（Owner 上下文的顶层容器）。
type PersonalProject struct {
	ID          int64     `json:"id"`
	CompanyID   *int64    `json:"company_id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CreatePersonalProject 建一个渗透测试项目。
func (d *DB) CreatePersonalProject(name, description string, companyID *int64) (int64, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return 0, err
	}
	if name == "" {
		return 0, fmt.Errorf("项目名必填")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO personal_projects (company_id, name, description)
		VALUES ($1, $2, $3) RETURNING id`, companyID, name, description).Scan(&id); err != nil {
		return 0, fmt.Errorf("项目创建失败: %w", err)
	}
	return id, nil
}

const personalProjectCols = `id, company_id, name, description, status, created_at, updated_at`

func scanPersonalProject(row rowScanner) (*PersonalProject, error) {
	var p PersonalProject
	if err := row.Scan(&p.ID, &p.CompanyID, &p.Name, &p.Description, &p.Status, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetPersonalProject 按 id 取项目。
func (d *DB) GetPersonalProject(id int64) (*PersonalProject, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	p, err := scanPersonalProject(d.QueryRow(`SELECT `+personalProjectCols+`
		FROM personal_projects WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// ListPersonalProjects 列项目（status 非空时过滤；按 updated_at 降序）。
func (d *DB) ListPersonalProjects(status string) ([]*PersonalProject, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	q := `SELECT ` + personalProjectCols + ` FROM personal_projects`
	args := []any{}
	if status != "" {
		q += ` WHERE status=$1`
		args = append(args, status)
	}
	q += ` ORDER BY updated_at DESC`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalProject{}
	for rows.Next() {
		p, err := scanPersonalProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetPersonalProjectStatus 更新项目状态（非法值由 CHECK 拒绝）。
func (d *DB) SetPersonalProjectStatus(id int64, status string) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE personal_projects SET status=$2, updated_at=now() WHERE id=$1`, id, status)
	return err
}

// SetPersonalProjectDetail 更新项目的名称与描述（人工编辑通道，J-02 PATCH 端点）。
func (d *DB) SetPersonalProjectDetail(id int64, name, description string) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`UPDATE personal_projects SET name=$2, description=$3, updated_at=now() WHERE id=$1`, id, name, description)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取更新项目详情结果失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("项目不存在")
	}
	return nil
}

// PersonalObjective 是项目内的一个目标（criterion = 可验证判定标准）。
type PersonalObjective struct {
	ID        int64     `json:"id"`
	ProjectID int64     `json:"project_id"`
	Title     string    `json:"title"`
	Criterion string    `json:"criterion"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateObjective 建目标（criterion 允许空，但推荐填——C-05 goal_met 口径）。
func (d *DB) CreateObjective(projectID int64, title, criterion string) (int64, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return 0, err
	}
	if title == "" {
		return 0, fmt.Errorf("目标标题必填")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO objectives (project_id, title, criterion)
		VALUES ($1, $2, $3) RETURNING id`, projectID, title, criterion).Scan(&id); err != nil {
		return 0, fmt.Errorf("目标创建失败: %w", err)
	}
	return id, nil
}

// ListObjectives 列项目目标。
func (d *DB) ListObjectives(projectID int64) ([]*PersonalObjective, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, project_id, title, criterion, status, created_at, updated_at
		FROM objectives WHERE project_id=$1 ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalObjective{}
	for rows.Next() {
		var o PersonalObjective
		if err := rows.Scan(&o.ID, &o.ProjectID, &o.Title, &o.Criterion, &o.Status, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &o)
	}
	return out, rows.Err()
}

// SetObjectiveStatus 更新目标状态（非法值由 CHECK 拒绝）。
func (d *DB) SetObjectiveStatus(id int64, status string) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE objectives SET status=$2, updated_at=now() WHERE id=$1`, id, status)
	return err
}

// GetObjective 按 id 取目标（不存在返回 nil, nil）。
func (d *DB) GetObjective(id int64) (*PersonalObjective, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	var o PersonalObjective
	err := d.QueryRow(`SELECT id, project_id, title, criterion, status, created_at, updated_at
		FROM objectives WHERE id=$1`, id).Scan(&o.ID, &o.ProjectID, &o.Title, &o.Criterion, &o.Status, &o.CreatedAt, &o.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// SetObjectiveDetail 更新目标的标题与判定标准（人工编辑通道，J-02 PATCH 端点）。
func (d *DB) SetObjectiveDetail(id int64, title, criterion string) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`UPDATE objectives SET title=$2, criterion=$3, updated_at=now() WHERE id=$1`, id, title, criterion)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取更新目标详情结果失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("目标不存在")
	}
	return nil
}

// ListObjectivesByTask 按任务取相关目标（任务 → 委派 → 项目 → 目标链路，
// J-02 任务详情页 goals 区块联动用；task_id 不带外键，链路读是唯一锚）。
func (d *DB) ListObjectivesByTask(taskID int64) ([]*PersonalObjective, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT o.id, o.project_id, o.title, o.criterion, o.status, o.created_at, o.updated_at
		FROM objectives o
		WHERE o.project_id IN (SELECT project_id FROM delegations WHERE task_id=$1 AND project_id IS NOT NULL)
		ORDER BY o.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalObjective{}
	for rows.Next() {
		var o PersonalObjective
		if err := rows.Scan(&o.ID, &o.ProjectID, &o.Title, &o.Criterion, &o.Status, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &o)
	}
	return out, rows.Err()
}

// Delegation 是一次委派记录（project ↔ task 的桥；J-03 扩展监控面）。
type Delegation struct {
	ID        int64           `json:"id"`
	ProjectID *int64          `json:"project_id"`
	TaskID    *int64          `json:"task_id"`
	State     string          `json:"state"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// CreateDelegation 建委派记录（projectID/taskID 均可空）。
func (d *DB) CreateDelegation(projectID, taskID *int64, payload json.RawMessage) (int64, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return 0, err
	}
	if payload == nil {
		payload = json.RawMessage("{}")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO delegations (project_id, task_id, payload)
		VALUES ($1, $2, $3) RETURNING id`, projectID, taskID, []byte(payload)).Scan(&id); err != nil {
		return 0, fmt.Errorf("委派创建失败: %w", err)
	}
	return id, nil
}

const delegationCols = `id, project_id, task_id, state, payload, created_at, updated_at`

func scanDelegation(row rowScanner) (*Delegation, error) {
	var g Delegation
	if err := row.Scan(&g.ID, &g.ProjectID, &g.TaskID, &g.State, &g.Payload, &g.CreatedAt, &g.UpdatedAt); err != nil {
		return nil, err
	}
	return &g, nil
}

// GetDelegation 按 id 取。
func (d *DB) GetDelegation(id int64) (*Delegation, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	g, err := scanDelegation(d.QueryRow(`SELECT `+delegationCols+` FROM delegations WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return g, err
}

// DelegationByTask 取任务最近的委派（一个任务可能被多次委派，取最新）。
func (d *DB) DelegationByTask(taskID int64) (*Delegation, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	g, err := scanDelegation(d.QueryRow(`SELECT `+delegationCols+`
		FROM delegations WHERE task_id=$1 ORDER BY id DESC LIMIT 1`, taskID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return g, err
}

// SetDelegationState 更新委派状态（非法值由 CHECK 拒绝）。
func (d *DB) SetDelegationState(id int64, state string) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE delegations SET state=$2, updated_at=now() WHERE id=$1`, id, state)
	return err
}

// ListDelegations 列项目委派（projectID≤0 = 全部）。
func (d *DB) ListDelegations(projectID int64) ([]*Delegation, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	q := `SELECT ` + delegationCols + ` FROM delegations`
	args := []any{}
	if projectID > 0 {
		q += ` WHERE project_id=$1`
		args = append(args, projectID)
	}
	q += ` ORDER BY id DESC`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Delegation{}
	for rows.Next() {
		g, err := scanDelegation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Preference 是一行 Owner 偏好（owner_id 恒 0；四级作用域 + scope_ref）。
type Preference struct {
	Scope     string    `json:"scope"`
	ScopeRef  int64     `json:"scope_ref"`
	PrefKey   string    `json:"pref_key"`
	PrefValue string    `json:"pref_value"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SetPreference 落一行偏好（UPSERT：四级同键覆盖）。白名单/凭据拦截在上层。
func (d *DB) SetPreference(scope string, scopeRef int64, key, value string) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	if key == "" {
		return fmt.Errorf("pref_key 必填")
	}
	_, err := d.Exec(`INSERT INTO preferences (owner_id, scope, scope_ref, pref_key, pref_value)
		VALUES (0, $1, $2, $3, $4)
		ON CONFLICT (owner_id, scope, scope_ref, pref_key)
		DO UPDATE SET pref_value=EXCLUDED.pref_value, updated_at=now()`,
		scope, scopeRef, key, value)
	return err
}

// ListPreferences 列某作用域的全部偏好。
func (d *DB) ListPreferences(scope string, scopeRef int64) ([]*Preference, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT scope, scope_ref, pref_key, pref_value, updated_at
		FROM preferences WHERE owner_id=0 AND scope=$1 AND scope_ref=$2 ORDER BY pref_key`,
		scope, scopeRef)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Preference{}
	for rows.Next() {
		var p Preference
		if err := rows.Scan(&p.Scope, &p.ScopeRef, &p.PrefKey, &p.PrefValue, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// PersonalEvent 是事件流的事实记录（J-04 提醒消费）。
type PersonalEvent struct {
	ID        int64           `json:"id"`
	EventType string          `json:"event_type"`
	ProjectID *int64          `json:"project_id"`
	TaskID    *int64          `json:"task_id"`
	Payload   json.RawMessage `json:"payload"`
	Handled   bool            `json:"handled"`
	CreatedAt time.Time       `json:"created_at"`
}

// RecordPersonalEvent 落一条事件事实。
func (d *DB) RecordPersonalEvent(eventType string, projectID, taskID *int64, payload json.RawMessage) (int64, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return 0, err
	}
	if eventType == "" {
		return 0, fmt.Errorf("event_type 必填")
	}
	if payload == nil {
		payload = json.RawMessage("{}")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO events (event_type, project_id, task_id, payload)
		VALUES ($1, $2, $3, $4) RETURNING id`, eventType, projectID, taskID, []byte(payload)).Scan(&id); err != nil {
		return 0, fmt.Errorf("事件落库失败: %w", err)
	}
	return id, nil
}

// ListUnhandledEvents 列未处理事件（created_at 降序，limit 兜底）。
func (d *DB) ListUnhandledEvents(limit int) ([]*PersonalEvent, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.Query(`SELECT id, event_type, project_id, task_id, payload, handled, created_at
		FROM events WHERE NOT handled ORDER BY created_at DESC, id DESC LIMIT ` + fmt.Sprintf("%d", limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalEvent{}
	for rows.Next() {
		var e PersonalEvent
		if err := rows.Scan(&e.ID, &e.EventType, &e.ProjectID, &e.TaskID, &e.Payload, &e.Handled, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// MarkEventHandled 标记事件已处理。
func (d *DB) MarkEventHandled(id int64) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE events SET handled=true WHERE id=$1`, id)
	return err
}

// DeletePersonalProject 删除项目（objectives 级联删、delegations.project_id 置空——
// 委派是事实记录不随项目蒸发）。项目不存在返回错误。
func (d *DB) DeletePersonalProject(id int64) error {
	if err := d.ensurePersonalSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`DELETE FROM personal_projects WHERE id=$1`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取删除项目结果失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("项目不存在")
	}
	return nil
}

// ListAllPreferences 列全部偏好行（GET /api/personal/preferences 全量读面）。
func (d *DB) ListAllPreferences() ([]*Preference, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT scope, scope_ref, pref_key, pref_value, updated_at
		FROM preferences WHERE owner_id=0 ORDER BY scope, scope_ref, pref_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Preference{}
	for rows.Next() {
		var p Preference
		if err := rows.Scan(&p.Scope, &p.ScopeRef, &p.PrefKey, &p.PrefValue, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// PersonalEventQuery 是事件读面的可选过滤（零值 = 不过滤）。
type PersonalEventQuery struct {
	ProjectID     int64
	TaskID        int64
	UnhandledOnly bool
	Limit         int // ≤0 或 >200 归一 50
}

// ListPersonalEvents 按过滤条件读事件流（委派时间线 / 事件页 / 提醒共用一个读面）。
func (d *DB) ListPersonalEvents(q PersonalEventQuery) ([]*PersonalEvent, error) {
	if err := d.ensurePersonalSchema(); err != nil {
		return nil, err
	}
	where := []string{"true"}
	args := []any{}
	if q.ProjectID > 0 {
		args = append(args, q.ProjectID)
		where = append(where, fmt.Sprintf("project_id=$%d", len(args)))
	}
	if q.TaskID > 0 {
		args = append(args, q.TaskID)
		where = append(where, fmt.Sprintf("task_id=$%d", len(args)))
	}
	if q.UnhandledOnly {
		where = append(where, "NOT handled")
	}
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	args = append(args, limit)
	rows, err := d.Query(`SELECT id, event_type, project_id, task_id, payload, handled, created_at
		FROM events WHERE `+strings.Join(where, " AND ")+`
		ORDER BY created_at DESC, id DESC LIMIT `+fmt.Sprintf("$%d", len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PersonalEvent{}
	for rows.Next() {
		var e PersonalEvent
		if err := rows.Scan(&e.ID, &e.EventType, &e.ProjectID, &e.TaskID, &e.Payload, &e.Handled, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}
