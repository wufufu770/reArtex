package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "embed"
)

//go:embed schema_plan_dag.sql
var planDagSchemaSQL string

// planDagSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var planDagSchemaReady sync.Map

const (
	// PlanKindStep 是普通步骤。PlanKindMilestone 是里程碑，不另造意图。
	PlanKindStep      = "step"
	PlanKindMilestone = "milestone"

	PlanStatusPending    = "pending"
	PlanStatusInProgress = "in_progress"
	PlanStatusCompleted  = "completed"
	PlanStatusFailed     = "failed"
	PlanStatusSkipped    = "skipped"

	// PlanRelDependsOn 表示 to 要等 from 完成。方向是前置 → 后续。
	// derived_from / yields 与探索图的 RelDerivedFrom / RelYields 同字面量，
	// 只记血缘，不参与就绪判定。
	PlanRelDependsOn = "depends_on"

	planDefaultMaxRetries = 2
)

// ErrPlanVersionConflict 表示这次状态写用了过期版本。
// 调用方应重读再算。禁止用没有版本条件的写入盖掉别人。
var ErrPlanVersionConflict = errors.New("计划版本冲突")

// ErrPlanNodeNotFound 表示这条探索下没有这个计划节点，
// 或者要挂的探索节点不属于这条探索。两种情况同一句，
// 避免拿错误文案探测别的探索里有没有这个节点。
var ErrPlanNodeNotFound = errors.New("计划节点不存在")

// ErrPlanExplorationNotFound 表示探索行不存在。
var ErrPlanExplorationNotFound = errors.New("探索不存在")

// PlanNode 是 plan_nodes 的一行。NodeID 是 exploration_nodes.id，不是本表 id。
type PlanNode struct {
	ID            int64
	ExplorationID int64
	NodeID        int64
	Kind          string
	Status        string
	Priority      int
	BudgetTokens  int
	MaxRetries    int
	RetriesUsed   int
	Version       int
	CheckpointID  sql.NullInt64
	Payload       json.RawMessage
}

// PlanEdge 是一条规划边。FromNode / ToNode 是 plan_nodes.id。
type PlanEdge struct {
	ID            int64
	ExplorationID int64
	FromNode      int64
	ToNode        int64
	Rel           string
}

// PlanCheckpoint 是一轮规划结束时留下的快照。快照不是状态权威。
type PlanCheckpoint struct {
	ID            int64
	ExplorationID int64
	RoundNo       int64
	Snapshot      json.RawMessage
	CreatedAt     time.Time
}

// PlanStore 读写计划 DAG。不含模型调用。
// 连接池与 ExplorationStore 相同，由 *DB.PlanDAG 按需取出，不在 Open 里另开池。
type PlanStore struct{ db *sql.DB }

// PlanDAG 返回绑在当前连接池上的计划存储。
func (d *DB) PlanDAG() *PlanStore {
	if d == nil {
		return &PlanStore{}
	}
	return &PlanStore{db: d.DB}
}

// EnsurePlanDagSchema 幂等建计划 DAG 三表。
// 启动期用迁移连接调用；运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
func (d *DB) EnsurePlanDagSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	return ensurePlanDagSchema(context.Background(), d.DB)
}

func ensurePlanDagSchema(ctx context.Context, sqlDB *sql.DB) error {
	if sqlDB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := planDagSchemaReady.Load(sqlDB); ok {
		return nil
	}
	if _, err := sqlDB.ExecContext(ctx, planDagSchemaSQL); err != nil {
		return fmt.Errorf("应用计划 DAG schema 失败: %w", err)
	}
	planDagSchemaReady.Store(sqlDB, struct{}{})
	return nil
}

func (s *PlanStore) ensure(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("数据库未装配")
	}
	return ensurePlanDagSchema(ctx, s.db)
}

// LoadPlan 按可重复读拿一份节点、边和版本。
// version 是节点版本的最大值；没有节点时为 0。状态写入以每个节点自己的 Version 为准。
func (s *PlanStore) LoadPlan(ctx context.Context, expID int64) ([]*PlanNode, []*PlanEdge, int, error) {
	if err := s.ensure(ctx); err != nil {
		return nil, nil, 0, err
	}
	if expID <= 0 {
		return nil, nil, 0, ErrPlanExplorationNotFound
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireExplorationTx(ctx, tx, expID); err != nil {
		return nil, nil, 0, err
	}
	nodeRows, err := tx.QueryContext(ctx, `
SELECT id, exploration_id, node_id, kind, status, priority, budget_tokens,
       max_retries, retries_used, version, checkpoint_id, payload
  FROM plan_nodes
 WHERE exploration_id = $1
 ORDER BY priority DESC, id ASC`, expID)
	if err != nil {
		return nil, nil, 0, err
	}
	nodes, err := scanPlanNodes(nodeRows)
	if err != nil {
		return nil, nil, 0, err
	}
	edgeRows, err := tx.QueryContext(ctx, `
SELECT id, exploration_id, from_node, to_node, rel
  FROM plan_edges
 WHERE exploration_id = $1
 ORDER BY id ASC`, expID)
	if err != nil {
		return nil, nil, 0, err
	}
	edges, err := scanPlanEdges(edgeRows)
	if err != nil {
		return nil, nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, 0, err
	}
	version := 0
	for _, n := range nodes {
		if n.Version > version {
			version = n.Version
		}
	}
	return nodes, edges, version, nil
}

// UpsertNode 插入或更新规划元数据。
// 已有行不改 status、version、retries_used、checkpoint_id。
// 状态只能走 SetNodeStatus，避免没有版本条件的写入盖掉别人。
// 返回后 n 的 ID / Status / Version 等字段是库里的值。
func (s *PlanStore) UpsertNode(ctx context.Context, n *PlanNode) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if n == nil || n.ExplorationID <= 0 || n.NodeID <= 0 {
		return ErrPlanNodeNotFound
	}
	if n.Kind == "" {
		n.Kind = PlanKindStep
	}
	if !validPlanKind(n.Kind) {
		return errors.New("计划节点种类非法")
	}
	if n.Status == "" {
		n.Status = PlanStatusPending
	}
	if !validPlanStatus(n.Status) {
		return errors.New("计划节点状态非法")
	}
	if n.BudgetTokens < 0 {
		return errors.New("节点预算不能为负")
	}
	if n.MaxRetries <= 0 {
		n.MaxRetries = planDefaultMaxRetries
	}
	payload, err := normalizePlanPayload(n.Payload)
	if err != nil {
		return err
	}
	err = s.db.QueryRowContext(ctx, `
INSERT INTO plan_nodes (
    exploration_id, node_id, kind, status, priority,
    budget_tokens, max_retries, payload
)
SELECT $1, en.id, $3, $4, $5, $6, $7, $8::jsonb
  FROM exploration_nodes en
 WHERE en.id = $2 AND en.exploration_id = $1
ON CONFLICT (exploration_id, node_id) DO UPDATE SET
    kind = EXCLUDED.kind,
    priority = EXCLUDED.priority,
    budget_tokens = EXCLUDED.budget_tokens,
    max_retries = EXCLUDED.max_retries,
    payload = EXCLUDED.payload
RETURNING id, kind, status, priority, budget_tokens, max_retries, retries_used, version, checkpoint_id, payload`,
		n.ExplorationID, n.NodeID, n.Kind, n.Status, n.Priority, n.BudgetTokens, n.MaxRetries, payload,
	).Scan(&n.ID, &n.Kind, &n.Status, &n.Priority, &n.BudgetTokens, &n.MaxRetries, &n.RetriesUsed, &n.Version, &n.CheckpointID, &n.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPlanNodeNotFound
	}
	if err != nil {
		return fmt.Errorf("写入计划节点: %w", err)
	}
	return nil
}

// SetNodeStatus 用期望版本更新状态。0 行且节点在时返回 ErrPlanVersionConflict。
// nodeID 是 exploration_nodes.id。
func (s *PlanStore) SetNodeStatus(ctx context.Context, expID, nodeID int64, status string, expectVersion int) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if expID <= 0 || nodeID <= 0 {
		return ErrPlanNodeNotFound
	}
	if !validPlanStatus(status) {
		return errors.New("计划节点状态非法")
	}
	if expectVersion < 1 {
		return ErrPlanVersionConflict
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE plan_nodes
   SET status = $1,
       version = version + 1
 WHERE exploration_id = $2 AND node_id = $3 AND version = $4`,
		status, expID, nodeID, expectVersion)
	if err != nil {
		return fmt.Errorf("更新计划节点状态: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	var cur int
	err = s.db.QueryRowContext(ctx, `
SELECT version FROM plan_nodes WHERE exploration_id = $1 AND node_id = $2`, expID, nodeID).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPlanNodeNotFound
	}
	if err != nil {
		return err
	}
	return ErrPlanVersionConflict
}

// ReadyNodes 返回依赖已满足的 pending 节点，按 priority DESC, id ASC。
// 只有 depends_on 算调度依赖。from 必须是 completed 或 skipped，to 才就绪。
// limit <= 0 表示不截断。
func (s *PlanStore) ReadyNodes(ctx context.Context, expID int64, limit int) ([]*PlanNode, error) {
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	if expID <= 0 {
		return nil, ErrPlanExplorationNotFound
	}
	if limit < 0 {
		return nil, errors.New("就绪节点条数不能为负")
	}
	if err := s.requireExploration(ctx, expID); err != nil {
		return nil, err
	}
	lim := sql.NullInt64{}
	if limit > 0 {
		lim = sql.NullInt64{Int64: int64(limit), Valid: true}
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT pn.id, pn.exploration_id, pn.node_id, pn.kind, pn.status, pn.priority,
       pn.budget_tokens, pn.max_retries, pn.retries_used, pn.version,
       pn.checkpoint_id, pn.payload
  FROM plan_nodes pn
 WHERE pn.exploration_id = $1
   AND pn.status = 'pending'
   AND NOT EXISTS (
        SELECT 1
          FROM plan_edges e
          JOIN plan_nodes dep
            ON dep.id = e.from_node
           AND dep.exploration_id = e.exploration_id
         WHERE e.exploration_id = pn.exploration_id
           AND e.to_node = pn.id
           AND e.rel = 'depends_on'
           AND dep.status NOT IN ('completed', 'skipped')
   )
 ORDER BY pn.priority DESC, pn.id ASC
 LIMIT $2`, expID, lim)
	if err != nil {
		return nil, err
	}
	return scanPlanNodes(rows)
}

// UpsertEdge 记下一条边。重复插入同一条边保持原行。
// FromNode / ToNode 必须是同一条探索里的 plan_nodes.id。
func (s *PlanStore) UpsertEdge(ctx context.Context, e *PlanEdge) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if e == nil || e.ExplorationID <= 0 || e.FromNode <= 0 || e.ToNode <= 0 {
		return errors.New("计划边缺少端点")
	}
	if e.FromNode == e.ToNode {
		return errors.New("计划边不能指向自己")
	}
	if e.Rel == "" {
		e.Rel = PlanRelDependsOn
	}
	if !validPlanRel(e.Rel) {
		return errors.New("计划边关系非法")
	}
	err := s.db.QueryRowContext(ctx, `
INSERT INTO plan_edges (exploration_id, from_node, to_node, rel)
VALUES ($1, $2, $3, $4)
ON CONFLICT (exploration_id, from_node, to_node, rel) DO UPDATE
    SET rel = EXCLUDED.rel
RETURNING id`, e.ExplorationID, e.FromNode, e.ToNode, e.Rel).Scan(&e.ID)
	if err != nil {
		return fmt.Errorf("写入计划边: %w", err)
	}
	return nil
}

// WriteCheckpoint 追加一份快照，不改节点状态。
func (s *PlanStore) WriteCheckpoint(ctx context.Context, expID, roundNo int64, snapshot json.RawMessage) (int64, error) {
	if err := s.ensure(ctx); err != nil {
		return 0, err
	}
	if err := s.requireExploration(ctx, expID); err != nil {
		return 0, err
	}
	if roundNo < 0 {
		return 0, errors.New("轮次不能为负")
	}
	payload, err := normalizePlanPayload(snapshot)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRowContext(ctx, `
INSERT INTO plan_checkpoints (exploration_id, round_no, snapshot)
VALUES ($1, $2, $3::jsonb)
RETURNING id`, expID, roundNo, payload).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("写入计划检查点: %w", err)
	}
	return id, nil
}

// LatestCheckpoint 返回轮次最新的一份。同一轮次里 id 更大的那份优先。
// 探索存在但还没有检查点时返回 nil, nil。
func (s *PlanStore) LatestCheckpoint(ctx context.Context, expID int64) (*PlanCheckpoint, error) {
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	if err := s.requireExploration(ctx, expID); err != nil {
		return nil, err
	}
	var cp PlanCheckpoint
	err := s.db.QueryRowContext(ctx, `
SELECT id, exploration_id, round_no, snapshot, created_at
  FROM plan_checkpoints
 WHERE exploration_id = $1
 ORDER BY round_no DESC, id DESC
 LIMIT 1`, expID).Scan(&cp.ID, &cp.ExplorationID, &cp.RoundNo, &cp.Snapshot, &cp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// RebuildAfterRestart 按探索节点的真实状态重算计划节点。
// 先读最新检查点，确认这份快照还在；快照里的 status 不写回。
// 没有检查点也重算：第一次检查点写出之前崩溃，已结算的意图也不能再派一次。
// 不插入、不删除探索节点，意图条数不变。
//
// 没有租约列（D-05 还没做）。in_progress 一律视为无租约，置回 pending。
// 终态意图按真实 state 覆盖这个结果。本函数只应在进程起来之后调用，
// 不要塞进每一轮规划：活着的 in_progress 也会被打回 pending。
func (s *PlanStore) RebuildAfterRestart(ctx context.Context, expID int64) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if expID <= 0 {
		return ErrPlanExplorationNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireExplorationTx(ctx, tx, expID); err != nil {
		return err
	}
	var snap []byte
	err = tx.QueryRowContext(ctx, `
SELECT snapshot
  FROM plan_checkpoints
 WHERE exploration_id = $1
 ORDER BY round_no DESC, id DESC
 LIMIT 1`, expID).Scan(&snap)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && !json.Valid(snap) {
		return errors.New("计划检查点快照不是合法 JSON")
	}
	rows, err := tx.QueryContext(ctx, `
SELECT pn.id, pn.status, pn.version, en.kind, en.state
  FROM plan_nodes pn
  JOIN exploration_nodes en
    ON en.id = pn.node_id AND en.exploration_id = pn.exploration_id
 WHERE pn.exploration_id = $1
 ORDER BY pn.id
   FOR UPDATE OF pn`, expID)
	if err != nil {
		return err
	}
	type row struct {
		id      int64
		status  string
		version int
		kind    string
		state   string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.status, &r.version, &r.kind, &r.state); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range pending {
		next := planStatusAfterRestart(r.kind, r.state, r.status)
		if next == r.status {
			continue
		}
		res, err := tx.ExecContext(ctx, `
UPDATE plan_nodes
   SET status = $1,
       version = version + 1
 WHERE id = $2 AND version = $3`, next, r.id, r.version)
		if err != nil {
			return fmt.Errorf("恢复计划节点 %d: %w", r.id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("恢复计划节点 %d 时版本变了", r.id)
		}
	}
	return tx.Commit()
}

func (s *PlanStore) requireExploration(ctx context.Context, expID int64) error {
	if expID <= 0 {
		return ErrPlanExplorationNotFound
	}
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM explorations WHERE id = $1`, expID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPlanExplorationNotFound
	}
	return err
}

func requireExplorationTx(ctx context.Context, tx *sql.Tx, expID int64) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM explorations WHERE id = $1`, expID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPlanExplorationNotFound
	}
	return err
}

// planStatusAfterRestart 把探索节点的真实状态折成计划状态。
// 终态优先。其余只把 in_progress 打回 pending。completed / failed / skipped / pending 保持不动。
func planStatusAfterRestart(kind, state, current string) string {
	switch kind {
	case KindIntent:
		switch state {
		case "done":
			return PlanStatusCompleted
		case "blocked", "exhausted", "stopped":
			return PlanStatusFailed
		case StateIntentDeleted:
			return PlanStatusSkipped
		}
	case KindGoal:
		switch state {
		case "met":
			return PlanStatusCompleted
		case "abandoned":
			return PlanStatusSkipped
		}
	}
	if current == PlanStatusInProgress {
		return PlanStatusPending
	}
	return current
}

func validPlanKind(kind string) bool {
	return kind == PlanKindStep || kind == PlanKindMilestone
}

func validPlanStatus(status string) bool {
	switch status {
	case PlanStatusPending, PlanStatusInProgress, PlanStatusCompleted, PlanStatusFailed, PlanStatusSkipped:
		return true
	default:
		return false
	}
}

func validPlanRel(rel string) bool {
	return rel == PlanRelDependsOn || rel == RelDerivedFrom || rel == RelYields
}

func normalizePlanPayload(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}", nil
	}
	if !json.Valid([]byte(trimmed)) {
		return "", errors.New("计划载荷不是合法 JSON")
	}
	return trimmed, nil
}

func scanPlanNodes(rows *sql.Rows) ([]*PlanNode, error) {
	defer rows.Close()
	var out []*PlanNode
	for rows.Next() {
		var n PlanNode
		if err := rows.Scan(
			&n.ID, &n.ExplorationID, &n.NodeID, &n.Kind, &n.Status, &n.Priority,
			&n.BudgetTokens, &n.MaxRetries, &n.RetriesUsed, &n.Version, &n.CheckpointID, &n.Payload,
		); err != nil {
			return nil, err
		}
		out = append(out, &n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanPlanEdges(rows *sql.Rows) ([]*PlanEdge, error) {
	defer rows.Close()
	var out []*PlanEdge
	for rows.Next() {
		var e PlanEdge
		if err := rows.Scan(&e.ID, &e.ExplorationID, &e.FromNode, &e.ToNode, &e.Rel); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
