package db

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Plan DAG 访问层（D-02，0.15.126）：Planner 待办清单的库内权威状态。
//
// 分工与纪律：
//   - DDL 走独立幂等文件 db/schema_plan_dag.sql（db/schema.sql 是 RESERVED），由
//     EnsurePlanDagSchema 在启动期应用——与 EnsureEdgeSchema 同款模式。
//   - 节点不复制意图行：node_id 引用 exploration_nodes(id)，DAG 只存规划层元数据。
//     权威状态永远是 exploration_nodes 的真实 state——本层是「规划视角的记账与
//     并发面」，不是第二真相源。
//   - 读清单→决策→写清单用 version 乐观并发：冲突返回 ErrPlanVersionConflict，
//     调用方重读重算，禁止 last-write-wins。expectVersion<0 是权威写通道
//     （回收/重建类调用），跳过版本校验。
//   - 依赖边方向：from = 前置（被依赖），to = 依赖方。ReadyNodes 只放行
//     「全部 from 依赖 completed」的 pending 节点。
//
// 与 D-05（意图租约）的边界：本层不感知租约；「卡在 in_progress」的回收判定
// 在 RebuildAfterRestart 里按意图节点权威 state 近似（open→pending），租约列
// 落地后由 D-05 的回收器接管权威写。

//go:embed schema_plan_dag.sql
var planDagSchemaSQL string

// planDagSchemaReady 记录某个连接已经应用过 Plan DAG DDL（与 edgeSchemaReady 同款）。
var planDagSchemaReady sync.Map

// ErrPlanVersionConflict 是乐观并发冲突：节点 version 与期望不符（他人已写）。
// 调用方必须重读重算，不得覆盖。
var ErrPlanVersionConflict = errors.New("plan node version conflict: 重读重算，不覆盖他人写入")

// EnsurePlanDagSchema 应用 Plan DAG 与 Supervisor 持久化的幂等 DDL。
func (d *DB) EnsurePlanDagSchema() error {
	if _, ok := planDagSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(planDagSchemaSQL); err != nil {
		return fmt.Errorf("应用 plan dag schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	planDagSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// PlanNodeStatus 是 plan_nodes.status 的五值。
const (
	PlanNodePending    = "pending"
	PlanNodeInProgress = "in_progress"
	PlanNodeCompleted  = "completed"
	PlanNodeFailed     = "failed"
	PlanNodeSkipped    = "skipped"
)

// PlanStatusForIntentState 把意图节点的权威 state 映射成 plan 节点状态——
// 引擎迁移同步与 RebuildAfterRestart 共用的唯一映射源（库内两处 CASE 与它
// 语义一致，改动必须三处同步）。未知/不参与映射的状态返回 ""（调用方跳过）。
func PlanStatusForIntentState(state string) string {
	switch state {
	case "running", "paused":
		return PlanNodeInProgress
	case "done":
		return PlanNodeCompleted
	case "stopped", "exhausted", "blocked":
		return PlanNodeFailed
	case "open":
		return PlanNodePending
	case "deleted":
		return PlanNodeSkipped
	}
	return ""
}

// IsSettledIntentState 报告一个意图 state 是否为「结算类」（本轮到此为止，
// 值得写一条规划检查点）。open/running/paused 是过程态，不结算。
func IsSettledIntentState(state string) bool {
	switch state {
	case "done", "stopped", "exhausted", "blocked", "deleted":
		return true
	}
	return false
}

// planNodeStatusValid 是状态白名单（与 schema CHECK 同表，双保险）。
func planNodeStatusValid(s string) bool {
	switch s {
	case PlanNodePending, PlanNodeInProgress, PlanNodeCompleted, PlanNodeFailed, PlanNodeSkipped:
		return true
	}
	return false
}

// PlanNode 是一条规划层节点（不复制意图行，node_id 指向 exploration_nodes）。
type PlanNode struct {
	ID            int64           `json:"id"`
	ExplorationID int64           `json:"exploration_id"`
	NodeID        int64           `json:"node_id"`
	Kind          string          `json:"kind"` // step / milestone
	Status        string          `json:"status"`
	Priority      int             `json:"priority"`
	BudgetTokens  int             `json:"budget_tokens"`
	MaxRetries    int             `json:"max_retries"`
	RetriesUsed   int             `json:"retries_used"`
	CheckpointID  sql.NullInt64   `json:"checkpoint_id,omitempty"`
	Version       int             `json:"version"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	CreatedAt     time.Time       `json:"created_at,omitempty"`
	UpdatedAt     time.Time       `json:"updated_at,omitempty"`
}

// PlanEdge 是一条依赖/血缘边：from = 前置（被依赖），to = 依赖方。
type PlanEdge struct {
	ID            int64  `json:"id"`
	ExplorationID int64  `json:"exploration_id"`
	FromNode      int64  `json:"from_node"`
	ToNode        int64  `json:"to_node"`
	Rel           string `json:"rel"` // depends_on / derived_from / yields
}

// PlanCheckpoint 是一次规划快照（加速物，不是权威）。
type PlanCheckpoint struct {
	ID            int64           `json:"id"`
	ExplorationID int64           `json:"exploration_id"`
	RoundNo       int64           `json:"round_no"`
	Snapshot      json.RawMessage `json:"snapshot"`
	CreatedAt     time.Time       `json:"created_at"`
}

const planNodeCols = `id, exploration_id, node_id, kind, status, priority, budget_tokens,
	max_retries, retries_used, checkpoint_id, version, payload, created_at, updated_at`

func scanPlanNode(scan func(dest ...any) error) (*PlanNode, error) {
	var n PlanNode
	var payload []byte
	if err := scan(&n.ID, &n.ExplorationID, &n.NodeID, &n.Kind, &n.Status, &n.Priority,
		&n.BudgetTokens, &n.MaxRetries, &n.RetriesUsed, &n.CheckpointID, &n.Version,
		&payload, &n.CreatedAt, &n.UpdatedAt); err != nil {
		return nil, err
	}
	n.Payload = json.RawMessage(payload)
	return &n, nil
}

// Plan 返回绑定到某探索的 PlanStore（与 ExplorationStore 同池同生命周期）。
func (d *DB) Plan(explorationID int64) *PlanStore { return &PlanStore{db: d, expID: explorationID} }

// PlanStore 是单个探索的 Plan DAG 读写面（不含 LLM 逻辑）。
type PlanStore struct {
	db    *DB
	expID int64
}

// LoadPlan 返回全量节点、边与节点最大版本（快照读取）。空 DAG 是零值非错误。
func (s *PlanStore) LoadPlan() ([]*PlanNode, []*PlanEdge, int, error) {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return nil, nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+planNodeCols+` FROM plan_nodes WHERE exploration_id=$1 ORDER BY id`, s.expID)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	nodes := []*PlanNode{}
	version := 0
	for rows.Next() {
		n, err := scanPlanNode(rows.Scan)
		if err != nil {
			return nil, nil, 0, err
		}
		if n.Version > version {
			version = n.Version
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	edges, err := s.loadEdges()
	if err != nil {
		return nil, nil, 0, err
	}
	return nodes, edges, version, nil
}

func (s *PlanStore) loadEdges() ([]*PlanEdge, error) {
	rows, err := s.db.Query(`SELECT id, exploration_id, from_node, to_node, rel
		FROM plan_edges WHERE exploration_id=$1 ORDER BY id`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edges := []*PlanEdge{}
	for rows.Next() {
		var e PlanEdge
		if err := rows.Scan(&e.ID, &e.ExplorationID, &e.FromNode, &e.ToNode, &e.Rel); err != nil {
			return nil, err
		}
		edges = append(edges, &e)
	}
	return edges, rows.Err()
}

// UpsertNode 插入或更新规划层元数据（ON CONFLICT (exploration_id, node_id)）。
// 不改 status/version——状态走 SetNodeStatus 的并发通道，避免绕过乐观锁。
func (s *PlanStore) UpsertNode(n *PlanNode) error {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return err
	}
	if n == nil || n.NodeID <= 0 {
		return errors.New("plan node 缺少 node_id")
	}
	if n.Kind == "" {
		n.Kind = "step"
	}
	if !planNodeStatusValid(n.Status) && n.Status != "" {
		return fmt.Errorf("非法 plan node 状态 %q", n.Status)
	}
	status := n.Status
	if status == "" {
		status = PlanNodePending
	}
	payload := n.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	_, err := s.db.Exec(`INSERT INTO plan_nodes
		(exploration_id, node_id, kind, status, priority, budget_tokens, max_retries, payload)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (exploration_id, node_id) DO UPDATE SET
			kind = EXCLUDED.kind, priority = EXCLUDED.priority,
			budget_tokens = EXCLUDED.budget_tokens, max_retries = EXCLUDED.max_retries,
			payload = EXCLUDED.payload, updated_at = now()`,
		s.expID, n.NodeID, n.Kind, status, n.Priority, n.BudgetTokens, n.MaxRetries, payload)
	return err
}

// SetNodeStatus 以乐观并发改节点状态。expectVersion 为节点当前 version；
// 冲突（0 行受影响）返回 ErrPlanVersionConflict。expectVersion<0 = 权威写
// （回收/重建类调用），跳过版本校验但仍然 +1 版本。countsAsRetry 决定本次
// 是否计入 retries_used（换模型重试不计，见 D-04/D-09 的恢复策略）。
func (s *PlanStore) SetNodeStatus(nodeID int64, status string, expectVersion int, countsAsRetry bool) error {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return err
	}
	if !planNodeStatusValid(status) {
		return fmt.Errorf("非法 plan node 状态 %q", status)
	}
	guard := "AND version = $4"
	args := []any{status, s.expID, nodeID, expectVersion}
	if expectVersion < 0 {
		guard = ""
		args = args[:3]
	}
	retry := ""
	if countsAsRetry {
		retry = "retries_used = retries_used + 1, "
	}
	res, err := s.db.Exec(`UPDATE plan_nodes SET status=$1, `+retry+`version = version + 1, updated_at = now()
		WHERE exploration_id=$2 AND node_id=$3 `+guard, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if expectVersion >= 0 {
			return ErrPlanVersionConflict
		}
		return sql.ErrNoRows
	}
	return nil
}

// ReadyNodes 返回下一轮可派的步骤集合：pending 且全部 depends_on 前置已
// completed，按 priority DESC, id ASC（替代原 TodoWrite 文本判断依赖）。
// 没有 plan_nodes 行时返回空——planner 侧此时按旧内存路径兜底（接线批次的事）。
func (s *PlanStore) ReadyNodes(limit int) ([]*PlanNode, error) {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT `+planNodeCols+` FROM plan_nodes p
		WHERE p.exploration_id=$1 AND p.status='pending'
		  AND NOT EXISTS (
		    SELECT 1 FROM plan_edges e JOIN plan_nodes dep ON dep.id = e.from_node
		    WHERE e.to_node = p.id AND e.rel = 'depends_on' AND dep.status <> 'completed')
		ORDER BY p.priority DESC, p.id ASC LIMIT $2`, s.expID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PlanNode{}
	for rows.Next() {
		n, err := scanPlanNode(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AddEdge 写一条依赖/血缘边（幂等：同 (from,to,rel) 重复写是空操作）。
//
// ⚠️ 契约：fromNode/toNode 是 **plan_nodes 代理 id**（本表主键），不是
// exploration_nodes 的业务节点 id——两者是独立 BIGSERIAL 序列，数值可能撞号，
// 撞号会让外键「偶然通过」然后换一个库/序列状态就爆 23503（2026-11-28 实证，
// 见 TestPlanDagReadyNodes 的修复）。调用方手里是业务节点 id 时，用
// EdgeByNodeIDs，由它内部解析代理 id。
func (s *PlanStore) AddEdge(fromNode, toNode int64, rel string) error {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return err
	}
	if rel != "depends_on" && rel != "derived_from" && rel != "yields" {
		return fmt.Errorf("非法 plan edge rel %q", rel)
	}
	_, err := s.db.Exec(`INSERT INTO plan_edges (exploration_id, from_node, to_node, rel)
		VALUES ($1,$2,$3,$4) ON CONFLICT (exploration_id, from_node, to_node, rel) DO NOTHING`,
		s.expID, fromNode, toNode, rel)
	return err
}

// EdgeByNodeIDs 按业务节点 id 写依赖/血缘边：fromNodeID/toNodeID 是
// exploration_nodes 的业务节点 id（意图/目标节点——调用方从 AddIntentInScope、
// TriggerEvent 等处拿到的那种），本方法解析出它们在本探索的 plan_nodes 代理 id
// 后复用 AddEdge。任一端在本探索没有 plan_nodes 镜像行 → 报可读错误
// （调用方应先 UpsertNode，不静默建边到不存在的端点）。
func (s *PlanStore) EdgeByNodeIDs(fromNodeID, toNodeID int64, rel string) error {
	if fromNodeID == toNodeID {
		return fmt.Errorf("plan edge 两端不能是同一节点 %d", fromNodeID)
	}
	resolve := func(nodeID int64) (int64, error) {
		var proxy int64
		err := s.db.QueryRow(`SELECT id FROM plan_nodes
WHERE exploration_id=$1 AND node_id=$2`, s.expID, nodeID).Scan(&proxy)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("节点 %d 在本探索没有 plan_nodes 镜像行：先 UpsertNode 再建边", nodeID)
		}
		return proxy, err
	}
	from, err := resolve(fromNodeID)
	if err != nil {
		return err
	}
	to, err := resolve(toNodeID)
	if err != nil {
		return err
	}
	return s.AddEdge(from, to, rel)
}

// SnapshotJSON 序列化当前 DAG 节点状态为检查点的 snapshot 形态：
// {nodes:[{id,status,version}], open_intents:N}。检查点是加速物不是权威
// （权威永远是 exploration_nodes 的真实 state）。
func (s *PlanStore) SnapshotJSON() (json.RawMessage, error) {
	nodes, _, _, err := s.LoadPlan()
	if err != nil {
		return nil, err
	}
	type snapNode struct {
		ID      int64  `json:"id"`
		Status  string `json:"status"`
		Version int    `json:"version"`
	}
	snap := struct {
		Nodes       []snapNode `json:"nodes"`
		OpenIntents int        `json:"open_intents"`
	}{Nodes: []snapNode{}}
	for _, n := range nodes {
		snap.Nodes = append(snap.Nodes, snapNode{ID: n.NodeID, Status: n.Status, Version: n.Version})
		if n.Status == PlanNodePending {
			snap.OpenIntents++
		}
	}
	return json.Marshal(snap)
}

// WriteCheckpoint 写一条规划快照，返回检查点 id 并把它挂到本轮有更新的节点上。
func (s *PlanStore) WriteCheckpoint(roundNo int64, snapshot json.RawMessage) (int64, error) {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return 0, err
	}
	if len(snapshot) == 0 {
		snapshot = json.RawMessage("{}")
	}
	var id int64
	if err := s.db.QueryRow(`INSERT INTO plan_checkpoints (exploration_id, round_no, snapshot)
		VALUES ($1,$2,$3) RETURNING id`, s.expID, roundNo, snapshot).Scan(&id); err != nil {
		return 0, err
	}
	_, err := s.db.Exec(`UPDATE plan_nodes SET checkpoint_id=$1, updated_at=now()
		WHERE exploration_id=$2 AND checkpoint_id IS NULL`, id, s.expID)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// LatestCheckpoint 返回最新检查点（round_no DESC）。没有时返回 nil。
func (s *PlanStore) LatestCheckpoint() (*PlanCheckpoint, error) {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return nil, err
	}
	var cp PlanCheckpoint
	var payload []byte
	err := s.db.QueryRow(`SELECT id, exploration_id, round_no, snapshot, created_at
		FROM plan_checkpoints WHERE exploration_id=$1 ORDER BY round_no DESC, id DESC LIMIT 1`, s.expID).
		Scan(&cp.ID, &cp.ExplorationID, &cp.RoundNo, &payload, &cp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cp.Snapshot = json.RawMessage(payload)
	return &cp, nil
}

// RebuildAfterRestart 重启后按权威状态回位 plan_nodes：
//   - 权威永远是 exploration_nodes 的真实 state，检查点只是加速；
//   - intent：done→completed；open→pending（未开跑或已回收）；running→in_progress；
//     paused→in_progress（人工暂停，恢复后继续）；
//     stopped/exhausted/blocked→failed（不可再推进的终止类）；deleted→skipped；
//   - goal：met→completed；abandoned→skipped；open→pending；
//   - plan 侧 in_progress 但权威已离开 running 的行回 pending/completed/failed
//     （即「卡住即回位」，D-05 租约落地后由回收器接管权威写）。
//
// 只更新有差异的行；每次更新 version+1（权威写，不走乐观锁）。
func (s *PlanStore) RebuildAfterRestart() error {
	if err := s.db.EnsurePlanDagSchema(); err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE plan_nodes p SET
		status = CASE
			WHEN n.kind = 'intent' THEN CASE n.state
				WHEN 'done'  THEN 'completed'
				WHEN 'open'  THEN 'pending'
				WHEN 'running' THEN 'in_progress'
				WHEN 'paused'  THEN 'in_progress'
				WHEN 'stopped' THEN 'failed'
				WHEN 'exhausted' THEN 'failed'
				WHEN 'blocked' THEN 'failed'
				WHEN 'deleted' THEN 'skipped'
				ELSE p.status END
			WHEN n.kind = 'goal' THEN CASE n.state
				WHEN 'met' THEN 'completed'
				WHEN 'abandoned' THEN 'skipped'
				WHEN 'open' THEN 'pending'
				ELSE p.status END
			ELSE p.status END,
		version = version + 1, updated_at = now()
		FROM exploration_nodes n
		WHERE p.node_id = n.id AND p.exploration_id=$1
		  AND p.status <> CASE
			WHEN n.kind = 'intent' THEN CASE n.state
				WHEN 'done'  THEN 'completed'
				WHEN 'open'  THEN 'pending'
				WHEN 'running' THEN 'in_progress'
				WHEN 'paused'  THEN 'in_progress'
				WHEN 'stopped' THEN 'failed'
				WHEN 'exhausted' THEN 'failed'
				WHEN 'blocked' THEN 'failed'
				WHEN 'deleted' THEN 'skipped'
				ELSE p.status END
			WHEN n.kind = 'goal' THEN CASE n.state
				WHEN 'met' THEN 'completed'
				WHEN 'abandoned' THEN 'skipped'
				WHEN 'open' THEN 'pending'
				ELSE p.status END
			ELSE p.status END`, s.expID)
	if err != nil {
		return err
	}
	_, _ = res.RowsAffected()
	return nil
}
