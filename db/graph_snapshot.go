package db

// 图读快照访问层（D-07-W1，0.15.145）。
//
// 分工与纪律：
//   - exploration_nodes 是图权威；graph_snapshots 只是读加速。任何调用方都必须
//     把「LoadSnapshot 未命中 / 读失败」当成「需要全量重算」，而不是错误。
//   - version 是【写驱动】的派生单调版本（SnapshotVersion = Σcontent_version +
//     COUNT(*)）。任何写都会让它严格前进（content_version bump 或新节点各 +1
//     以上），planner 轮进（BumpRound）不动它 ⇒ 无写轮次 0 查询命中、写后立即
//     失效。原方案「写路径 bump round_no」的写路径不在本卡允许文件内（权威写
//     路径禁改），以读侧派生承载同一失效语义——不引入第二套持久化版本。
//   - 方法全部绑定 ExplorationStore（expID 即任务探索）并带显式 taskID 一致性
//     护栏：调用方传错任务 id 一律按未命中/错误处理，不跨任务读写（卡面安全
//     要求）。全部参数化查询。
//   - SaveSnapshot 只在 version 严格更大时覆盖（乐观快照：并发重算后旧结果
//     不会回灌覆盖新结果）。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

var (
	//go:embed schema_graph_snapshot.sql
	graphSnapshotSchemaSQL string
	// 每 *sql.DB 幂等一次（与 health/run_profile 同款——DDL 应用是启动期一次性
	// 成本，缓存住避免每次调用都打一遍 CREATE TABLE IF NOT EXISTS）。
	graphSnapshotSchemaReady sync.Map
)

// GraphSnapshot 是一行图读快照。
type GraphSnapshot struct {
	TaskID    int64           `json:"task_id"`
	Version   int64           `json:"version"` // 写驱动派生版本（SnapshotVersion）
	Snapshot  json.RawMessage `json:"snapshot"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// EnsureGraphSnapshotSchema 应用 graph_snapshots 的幂等 DDL。启动期由 db.Open
// 调用（db/db.go 一行接线，0.15.128 纪律：漏接启动期会让第一次读写快照报
// 42P01）；测试直连也可先调它。
func (d *DB) EnsureGraphSnapshotSchema() error {
	if _, ok := graphSnapshotSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(graphSnapshotSchemaSQL); err != nil {
		return fmt.Errorf("应用 graph snapshot schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	graphSnapshotSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// SnapshotVersion 计算本任务当前的写驱动派生版本：Σcontent_version + COUNT(*)。
// 单调不减：写只 bump content_version 或新增节点（节点从不物理删除），两者都
// 使表达式严格 +1 以上；无写（含 planner 空转轮）时恒等 ⇒ 快照命中。
func (s *ExplorationStore) SnapshotVersion() (int64, error) {
	var v int64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(content_version),0) + COUNT(*)
FROM exploration_nodes WHERE exploration_id=$1`, s.expID).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("graph snapshot: 算版本: %w", err)
	}
	return v, nil
}

// LoadSnapshot 按 (task_id, version) 读快照：version 未变 → 命中返回；行不存在
// 或 version 已变 → (nil, nil)，调用方全量重算。taskID 与本 store 的探索不一致
// 时按未命中处理（不跨任务读——卡面安全要求）。
func (s *ExplorationStore) LoadSnapshot(taskID, version int64) (*GraphSnapshot, error) {
	if taskID != s.expID {
		return nil, nil
	}
	g := &GraphSnapshot{}
	err := s.db.QueryRow(`SELECT task_id, version, snapshot, updated_at
FROM graph_snapshots WHERE task_id=$1 AND version=$2`, taskID, version).
		Scan(&g.TaskID, &g.Version, &g.Snapshot, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("graph snapshot: 读快照: %w", err)
	}
	return g, nil
}

// SaveSnapshot 写回快照：无行 INSERT；有行只在 version 严格更大时覆盖
// （excluded.version > version——并发重算时旧版本不回灌）。taskID 与本 store
// 的探索不一致时报错（不跨任务写——卡面安全要求；Load 侧按未命中、Save 侧
// 报错：读路径 fail-open 到重算，写路径 fail-closed）。
func (s *ExplorationStore) SaveSnapshot(taskID, version int64, snapshot json.RawMessage) error {
	if taskID != s.expID {
		return fmt.Errorf("graph snapshot: task %d 与本探索 %d 不一致，拒绝写", taskID, s.expID)
	}
	if len(snapshot) == 0 {
		return fmt.Errorf("graph snapshot: 快照正文为空")
	}
	if _, err := s.db.Exec(`INSERT INTO graph_snapshots (task_id, version, snapshot)
VALUES ($1,$2,$3)
ON CONFLICT (task_id) DO UPDATE
SET version=EXCLUDED.version, snapshot=EXCLUDED.snapshot, updated_at=now()
WHERE graph_snapshots.version < EXCLUDED.version`, taskID, version, snapshot); err != nil {
		return fmt.Errorf("graph snapshot: 写快照: %w", err)
	}
	return nil
}

// maxChangedSinceNodes 是单次增量读的行数上界。触顶时调用方应按「需要全量重算」
// 处理，避免一次增量查询把整任务节点拖进内存。
const maxChangedSinceNodes = 20000

// ChangedSince 拉本任务某 kind 的增量行（增量重算的输入——只拉变了的节点，
// 不重扫全量）：content_version > sinceCv（旧节点被 bump）或 id > sinceID
// （新建节点）。按 id 降序（最新在前，与 ListByKindPageWithSourcesVisible 同序）。
// taskID 不一致时报错（同上口径）。
//
// 与卡面单游标签名的差异说明（有理由的差异）：新建节点 content_version 恒 0
// （AddNode 权威写路径不 bump cv，也不在本卡允许文件内），单 cv 游标会永久漏
// 掉一切新建节点——新增 sinceID 建游标补上「新增」这一增量维度；W2 快照里把
// 两游标一并存取。
//
// 注意：增量行的资产可见性过滤由调用方负责（W2 接线走 ListByKindVisible 同款
// 语义——卡面安全要求「增量行同样过 visible 过滤」，本层不做范围判定）。
func (s *ExplorationStore) ChangedSince(taskID int64, kind string, sinceCv int, sinceID int64) ([]*Node, error) {
	if taskID != s.expID {
		return nil, fmt.Errorf("graph snapshot: task %d 与本探索 %d 不一致，拒绝增量读", taskID, s.expID)
	}
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes
WHERE exploration_id=$1 AND kind=$2 AND (content_version > $3 OR id > $4)
ORDER BY id DESC LIMIT `+strconv.Itoa(maxChangedSinceNodes), s.expID, kind, sinceCv, sinceID)
	if err != nil {
		return nil, fmt.Errorf("graph snapshot: 增量读 %s: %w", kind, err)
	}
	defer rows.Close()
	return scanNodes(rows)
}
