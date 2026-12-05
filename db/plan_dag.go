package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	_ "embed"
)

//go:embed schema_plan_dag.sql
var planDagSchemaSQL string

// planDagSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var planDagSchemaReady sync.Map

const (
	PlanKindStep      = "step"
	PlanKindMilestone = "milestone"

	PlanStatusPending    = "pending"
	PlanStatusInProgress = "in_progress"
	PlanStatusCompleted  = "completed"
	PlanStatusFailed     = "failed"
	PlanStatusSkipped    = "skipped"

	// PlanRelDependsOn 表示 from 依赖 to。to 未完成时 from 不能派。
	PlanRelDependsOn = "depends_on"
)

// ErrPlanVersionConflict 表示这一写没有落到期望版本上。
// 行不存在、版本被别人改过，都是这个错误：调用方重读，不许用旧快照覆盖。
var ErrPlanVersionConflict = errors.New("plan dag: 版本冲突")

// ErrPlanScope 表示节点不属于这次探索。缺失和跨探索返回同一个错误，
// 拒绝文案不区分这两种情况，避免变成存在性探测。
var ErrPlanScope = errors.New("plan dag: 节点不在该探索内")

// PlanNode 是规划层的一条步骤。NodeID 是 exploration_nodes.id，不是本表的 id。
type PlanNode struct {
	ID, ExplorationID, NodeID                                int64
	Kind, Status                                             string
	Priority, BudgetTokens, MaxRetries, RetriesUsed, Version int
	CheckpointID                                             sql.NullInt64
	Payload                                                  json.RawMessage
}

// PlanEdge 是两条规划节点之间的边。FromNode / ToNode 是 plan_nodes.id。
type PlanEdge struct {
	ID, ExplorationID, FromNode, ToNode int64
	Rel                                 string
}

// PlanCheckpoint 是一轮规划留下的快照。Snapshot 只加速恢复，不是权威。
type PlanCheckpoint struct {
	ID, ExplorationID, RoundNo int64
	Snapshot                   json.RawMessage
	CreatedAt                  time.Time
}

// PlanStore 读写 Plan DAG。不含模型决策。
// 持有 *DB 而不是 *sql.DB：读写前要补 DDL，并和监督器走同一连接池。
type PlanStore struct{ db *DB }

// Plans 返回这个库上的 Plan DAG 读写层。Open 不把仓库缓存在 DB 上。
func (d *DB) Plans() *PlanStore { return &PlanStore{db: d} }

// EnsurePlanDagSchema 幂等补上 plan_nodes / plan_edges / plan_checkpoints。
// 启动期用迁移连接调用；运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
func (d *DB) EnsurePlanDagSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := planDagSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(planDagSchemaSQL); err != nil {
		return fmt.Errorf("应用 Plan DAG schema 失败: %w", err)
	}
	planDagSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (s *PlanStore) ensure() error {
	if s == nil || s.db == nil {
		return errors.New("plan dag: 存储未装配")
	}
	return s.db.EnsurePlanDagSchema()
}

// LoadPlan 读一次探索的规划快照。version 是节点 version 的最大值；没有节点时是 0。
// 没有单独的计划头表，汇总值不能拿来做覆盖写。冲突仍按节点自己的 version。
func (s *PlanStore) LoadPlan(ctx context.Context, expID int64) (nodes []*PlanNode, edges []*PlanEdge, version int, err error) {
	if err = s.ensure(); err != nil {
		return nil, nil, 0, err
	}
	if expID <= 0 {
		return nil, nil, 0, errors.New("plan dag: 缺少探索 id")
	}
	nodes = []*PlanNode{}
	edges = []*PlanEdge{}

	rows, err := s.db.QueryContext(ctx, `
SELECT id, exploration_id, node_id, kind, status, priority, budget_tokens,
       max_retries, retries_used, checkpoint_id, version, payload
  FROM plan_nodes
 WHERE exploration_id = $1
 ORDER BY id`, expID)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		n, scanErr := scanPlanNode(rows)
		if scanErr != nil {
			return nil, nil, 0, scanErr
		}
		if n.Version > version {
			version = n.Version
		}
		nodes = append(nodes, n)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, 0, err
	}

	erows, err := s.db.QueryContext(ctx, `
SELECT id, exploration_id, from_node, to_node, rel
  FROM plan_edges
 WHERE exploration_id = $1
 ORDER BY id`, expID)
	if err != nil {
		return nil, nil, 0, err
	}
	defer erows.Close()
	for erows.Next() {
		var e PlanEdge
		if err = erows.Scan(&e.ID, &e.ExplorationID, &e.FromNode, &e.ToNode, &e.Rel); err != nil {
			return nil, nil, 0, err
		}
		edges = append(edges, &e)
	}
	if err = erows.Err(); err != nil {
		return nil, nil, 0, err
	}
	return nodes, edges, version, nil
}

// UpsertNode 插入一条规划节点，或在版本吻合时更新规划字段。
// 版本对不上就返回 ErrPlanVersionConflict，不改行。
// 新行的 version 从 1 起。MaxRetries 为 0 时写成默认 2（与列默认值一致）。
// status 也在版本吻合时更新；只改状态更直接的入口是 SetNodeStatus。
func (s *PlanStore) UpsertNode(ctx context.Context, n *PlanNode) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if n == nil {
		return errors.New("plan dag: 缺少节点")
	}
	if err := normalizePlanNode(n); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := planNodeInExploration(ctx, tx, n.ExplorationID, n.NodeID); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `
INSERT INTO plan_nodes (
    exploration_id, node_id, kind, status, priority, budget_tokens,
    max_retries, retries_used, payload
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
ON CONFLICT (exploration_id, node_id) DO UPDATE SET
    kind = EXCLUDED.kind,
    status = EXCLUDED.status,
    priority = EXCLUDED.priority,
    budget_tokens = EXCLUDED.budget_tokens,
    max_retries = EXCLUDED.max_retries,
    retries_used = EXCLUDED.retries_used,
    payload = EXCLUDED.payload,
    version = plan_nodes.version + 1,
    updated_at = now()
WHERE plan_nodes.version = $10
RETURNING id, version, status`,
		n.ExplorationID, n.NodeID, n.Kind, n.Status, n.Priority, n.BudgetTokens,
		n.MaxRetries, n.RetriesUsed, n.Payload, n.Version,
	).Scan(&n.ID, &n.Version, &n.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPlanVersionConflict
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// SetNodeStatus 按期望版本改一条节点的状态。
// nodeID 是 exploration_nodes.id。影响 0 行（不存在或版本不符）返回 ErrPlanVersionConflict。
func (s *PlanStore) SetNodeStatus(ctx context.Context, expID, nodeID int64, status string, expectVersion int) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if expID <= 0 || nodeID <= 0 {
		return errors.New("plan dag: 缺少探索或节点 id")
	}
	if !validPlanStatus(status) {
		return fmt.Errorf("plan dag: 非法状态 %q", status)
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE plan_nodes
   SET status = $1, version = version + 1, updated_at = now()
 WHERE exploration_id = $2 AND node_id = $3 AND version = $4`,
		status, expID, nodeID, expectVersion)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrPlanVersionConflict
	}
	return nil
}

// ReadyNodes 返回依赖已全部完成、状态仍是 pending 的节点。
// 排序是 priority DESC, id ASC。depends_on 的方向：from 依赖 to。
// derived_from 和 yields 不参与这道门。
func (s *PlanStore) ReadyNodes(ctx context.Context, expID int64, limit int) ([]*PlanNode, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if expID <= 0 {
		return nil, errors.New("plan dag: 缺少探索 id")
	}
	if limit <= 0 {
		return nil, errors.New("plan dag: limit 必须为正")
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT p.id, p.exploration_id, p.node_id, p.kind, p.status, p.priority,
       p.budget_tokens, p.max_retries, p.retries_used, p.checkpoint_id, p.version, p.payload
  FROM plan_nodes p
 WHERE p.exploration_id = $1
   AND p.status = 'pending'
   AND NOT EXISTS (
        SELECT 1
          FROM plan_edges e
          JOIN plan_nodes dep ON dep.id = e.to_node
         WHERE e.exploration_id = p.exploration_id
           AND e.from_node = p.id
           AND e.rel = 'depends_on'
           AND dep.status <> 'completed'
   )
 ORDER BY p.priority DESC, p.id ASC
 LIMIT $2`, expID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PlanNode{}
	for rows.Next() {
		n, err := scanPlanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AddEdge 记下一条规划边。两端都必须是同一次探索里的 plan_nodes.id。
// 同一条边再写一次不报错，e.ID 填已有行。
func (s *PlanStore) AddEdge(ctx context.Context, e *PlanEdge) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if e == nil {
		return errors.New("plan dag: 缺少边")
	}
	if e.ExplorationID <= 0 || e.FromNode <= 0 || e.ToNode <= 0 {
		return errors.New("plan dag: 边缺少探索或端点")
	}
	if e.FromNode == e.ToNode {
		return errors.New("plan dag: 边的两端不能是同一个节点")
	}
	if e.Rel == "" {
		e.Rel = PlanRelDependsOn
	}
	if !validPlanRel(e.Rel) {
		return fmt.Errorf("plan dag: 非法关系 %q", e.Rel)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var n int
	if err := tx.QueryRowContext(ctx, `
SELECT count(*) FROM plan_nodes
 WHERE exploration_id = $1 AND id IN ($2, $3)`,
		e.ExplorationID, e.FromNode, e.ToNode).Scan(&n); err != nil {
		return err
	}
	if n != 2 {
		return ErrPlanScope
	}
	err = tx.QueryRowContext(ctx, `
INSERT INTO plan_edges (exploration_id, from_node, to_node, rel)
VALUES ($1,$2,$3,$4)
ON CONFLICT (exploration_id, from_node, to_node, rel) DO NOTHING
RETURNING id`, e.ExplorationID, e.FromNode, e.ToNode, e.Rel).Scan(&e.ID)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `
SELECT id FROM plan_edges
 WHERE exploration_id=$1 AND from_node=$2 AND to_node=$3 AND rel=$4`,
			e.ExplorationID, e.FromNode, e.ToNode, e.Rel).Scan(&e.ID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// WriteCheckpoint 追加一个检查点，并把这次探索里节点的 checkpoint_id 指过去。
// 这一下不增加 version：指针不是一次状态决策。
func (s *PlanStore) WriteCheckpoint(ctx context.Context, expID, roundNo int64, snapshot json.RawMessage) (int64, error) {
	if err := s.ensure(); err != nil {
		return 0, err
	}
	if expID <= 0 {
		return 0, errors.New("plan dag: 缺少探索 id")
	}
	if roundNo < 0 {
		return 0, errors.New("plan dag: round_no 不能为负")
	}
	if len(snapshot) == 0 {
		snapshot = []byte(`{}`)
	}
	if !json.Valid(snapshot) {
		return 0, errors.New("plan dag: 检查点快照不是 JSON")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var id int64
	if err := tx.QueryRowContext(ctx, `
INSERT INTO plan_checkpoints (exploration_id, round_no, snapshot)
VALUES ($1,$2,$3)
RETURNING id`, expID, roundNo, snapshot).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE plan_nodes SET checkpoint_id = $1 WHERE exploration_id = $2`, id, expID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// LatestCheckpoint 返回 round_no 最大的检查点。同一轮有多行时取 id 最大的。
// 还没有检查点时返回 nil, nil。
func (s *PlanStore) LatestCheckpoint(ctx context.Context, expID int64) (*PlanCheckpoint, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if expID <= 0 {
		return nil, errors.New("plan dag: 缺少探索 id")
	}
	var cp PlanCheckpoint
	var snap []byte
	err := s.db.QueryRowContext(ctx, `
SELECT id, exploration_id, round_no, snapshot, created_at
  FROM plan_checkpoints
 WHERE exploration_id = $1
 ORDER BY round_no DESC, id DESC
 LIMIT 1`, expID).Scan(&cp.ID, &cp.ExplorationID, &cp.RoundNo, &snap, &cp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cp.Snapshot = snap
	return &cp, nil
}

// RebuildAfterRestart 按探索节点的真实状态把规划节点对齐。
// 先读最新检查点，只确认它属于这次探索；快照内容不参与裁决。
// 已结算的意图改成 completed / failed / skipped。
// 仍卡在 in_progress、且没有未过期租约的节点改回 pending。
// D-05 的 lease_expires_at 还不存在时，所有 in_progress 都算无租约。
// 不插入、不删除 exploration_nodes。
func (s *PlanStore) RebuildAfterRestart(ctx context.Context, expID int64) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if expID <= 0 {
		return errors.New("plan dag: 缺少探索 id")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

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
	// 坏快照不当权威，也不阻断恢复。下面只看探索节点。
	_ = json.Valid(snap)

	hasLease, err := planLeaseColumn(ctx, tx)
	if err != nil {
		return err
	}
	q := `
SELECT p.id, p.status, n.kind, n.state`
	if hasLease {
		q += `, n.lease_expires_at`
	}
	q += `
  FROM plan_nodes p
  JOIN exploration_nodes n
    ON n.id = p.node_id AND n.exploration_id = p.exploration_id
 WHERE p.exploration_id = $1
 FOR UPDATE OF p`
	rows, err := tx.QueryContext(ctx, q, expID)
	if err != nil {
		return err
	}
	type aligned struct {
		id     int64
		status string
	}
	var updates []aligned
	for rows.Next() {
		var id int64
		var current, kind, state string
		var lease sql.NullTime
		var scanErr error
		if hasLease {
			scanErr = rows.Scan(&id, &current, &kind, &state, &lease)
		} else {
			scanErr = rows.Scan(&id, &current, &kind, &state)
		}
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		next := nextPlanStatus(kind, state, current, lease, hasLease)
		if next != current {
			updates = append(updates, aligned{id: id, status: next})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, u := range updates {
		res, err := tx.ExecContext(ctx, `
UPDATE plan_nodes
   SET status = $1, version = version + 1, updated_at = now()
 WHERE id = $2 AND exploration_id = $3 AND status IS DISTINCT FROM $1`,
			u.status, u.id, expID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrPlanVersionConflict
		}
	}
	return tx.Commit()
}

// nextPlanStatus 把探索节点的状态收成规划状态。
// 已结算的状态优先于 in_progress 回退。没有结算结论时，无租约的 in_progress 回到 pending。
func nextPlanStatus(kind, state, current string, lease sql.NullTime, hasLease bool) string {
	if settled, ok := settledPlanStatus(kind, state); ok {
		return settled
	}
	if current == PlanStatusInProgress && !leaseHeld(lease, hasLease) {
		return PlanStatusPending
	}
	return current
}

func settledPlanStatus(kind, state string) (string, bool) {
	switch kind {
	case KindIntent:
		switch state {
		case "done":
			return PlanStatusCompleted, true
		case "blocked", "exhausted", "stopped":
			return PlanStatusFailed, true
		case "deleted":
			return PlanStatusSkipped, true
		}
	case KindGoal:
		switch state {
		case "met":
			return PlanStatusCompleted, true
		case "abandoned":
			return PlanStatusSkipped, true
		}
	case KindFact:
		switch state {
		case "confirmed", "verified", "origin":
			return PlanStatusCompleted, true
		case "dismissed", "refuted":
			return PlanStatusFailed, true
		}
	case KindFinding:
		switch state {
		case "confirmed":
			return PlanStatusCompleted, true
		case "dismissed":
			return PlanStatusFailed, true
		}
	}
	return "", false
}

func leaseHeld(lease sql.NullTime, hasLease bool) bool {
	if !hasLease {
		return false
	}
	return lease.Valid && lease.Time.After(time.Now())
}

func planLeaseColumn(ctx context.Context, tx *sql.Tx) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
    SELECT 1 FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'exploration_nodes'
       AND column_name = 'lease_expires_at'
)`).Scan(&ok)
	return ok, err
}

func planNodeInExploration(ctx context.Context, tx *sql.Tx, expID, nodeID int64) error {
	var owner int64
	err := tx.QueryRowContext(ctx, `SELECT exploration_id FROM exploration_nodes WHERE id=$1`, nodeID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != expID) {
		return ErrPlanScope
	}
	return err
}

func normalizePlanNode(n *PlanNode) error {
	if n.ExplorationID <= 0 || n.NodeID <= 0 {
		return errors.New("plan dag: 缺少探索或节点 id")
	}
	if n.Kind == "" {
		n.Kind = PlanKindStep
	}
	if n.Kind != PlanKindStep && n.Kind != PlanKindMilestone {
		return fmt.Errorf("plan dag: 非法种类 %q", n.Kind)
	}
	if n.Status == "" {
		n.Status = PlanStatusPending
	}
	if !validPlanStatus(n.Status) {
		return fmt.Errorf("plan dag: 非法状态 %q", n.Status)
	}
	if n.BudgetTokens < 0 || n.RetriesUsed < 0 {
		return errors.New("plan dag: 预算和已用重试不能为负")
	}
	if n.MaxRetries < 0 {
		return errors.New("plan dag: max_retries 不能为负")
	}
	if n.MaxRetries == 0 {
		n.MaxRetries = 2
	}
	if len(n.Payload) == 0 {
		n.Payload = []byte(`{}`)
	} else if !json.Valid(n.Payload) {
		return errors.New("plan dag: payload 不是 JSON")
	}
	return nil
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
	switch rel {
	case PlanRelDependsOn, RelDerivedFrom, RelYields:
		return true
	default:
		return false
	}
}

type planNodeScanner interface {
	Scan(dest ...any) error
}

func scanPlanNode(sc planNodeScanner) (*PlanNode, error) {
	var n PlanNode
	var payload []byte
	if err := sc.Scan(
		&n.ID, &n.ExplorationID, &n.NodeID, &n.Kind, &n.Status, &n.Priority,
		&n.BudgetTokens, &n.MaxRetries, &n.RetriesUsed, &n.CheckpointID, &n.Version, &payload,
	); err != nil {
		return nil, err
	}
	n.Payload = payload
	return &n, nil
}
