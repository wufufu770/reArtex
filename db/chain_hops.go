package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// 攻击链续跳映射访问层（D-08-W1，0.15.137）。
//
// 分工与纪律：
//   - DDL+种子走独立幂等文件 db/schema_chain_hops.sql（db/schema.sql 是
//     RESERVED），由 EnsureChainHopsSchema 在启动期应用——种子 ON CONFLICT
//     DO NOTHING，人工改过的行不会被重跑覆盖。
//   - 本层只读映射 + 去重查询；派发决策与执行归 W2 的 server/chain_hop.go
//     （确定性派发器，无 LLM、不执行任何动作）。
//   - 去重通道（卡面③的现状校正，交付报告已登记）：血缘边在探索图
//     （exploration_edges rel=derived_from，src=finding 的图节点），续跳意图
//     payload.hop.to_kind 是派发标记。plan_edges 是规划层镜像且 kind CHECK
//     只允许 step/milestone——finding 没有合法镜像行，用它去重会漏判（或需
//     造语义错误的镜像行）；权威血缘 = 图边 + payload.hop 标记，D-08-W2 派发
//     即写这两样。

var (
	//go:embed schema_chain_hops.sql
	chainHopsSchemaSQL   string
	chainHopsSchemaReady sync.Map // *sql.DB -> struct{}（每连接幂等一次）
)

// EnsureChainHopsSchema 应用 chain_hops 的幂等 DDL + 种子。启动期由 db.Open
// 调用（db/db.go 一行接线）；测试直连也可先调它。
func (d *DB) EnsureChainHopsSchema() error {
	if _, ok := chainHopsSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(chainHopsSchemaSQL); err != nil {
		return fmt.Errorf("应用 chain hops schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	chainHopsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ChainHop 是一条类别→下一跳映射。
type ChainHop struct {
	ID             int64  `json:"id"`
	FromCategory   string `json:"from_category"`    // sqli / upload / xss / ssrf / idor ...
	ToKind         string `json:"to_kind"`          // 复用 intent_kind 词表：recon / exploit / verify
	ToTemplate     string `json:"to_template"`      // 下一跳意图模板（占位符 {asset} {param}）
	MinSeverity    string `json:"min_severity"`     // high（critical 自动包含）
	MinImpactLevel int    `json:"min_impact_level"` // 0=不限；C-04 的 L1–L4
	MaxHops        int    `json:"max_hops"`         // 防环上限
	Enabled        bool   `json:"enabled"`
}

// ListChainHops 读一个来源类别的【启用】映射（卡面安全要求：enabled=false 行
// 不派发，读侧直接过滤）。精确匹配——归一（大小写/别名）是调用方（W2
// findingCategory）的职责，本层不做二次解释。空类别/无匹配返回空切片。
func (s *ExplorationStore) ListChainHops(category string) ([]*ChainHop, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("chain hops: store 为空")
	}
	category = strings.TrimSpace(category)
	rows, err := s.db.Query(`SELECT id, from_category, to_kind, to_template,
min_severity, min_impact_level, max_hops, enabled
FROM chain_hops WHERE from_category=$1 AND enabled=TRUE ORDER BY id`, category)
	if err != nil {
		return nil, fmt.Errorf("chain hops: 读映射: %w", err)
	}
	defer rows.Close()
	var out []*ChainHop
	for rows.Next() {
		h := &ChainHop{}
		if err := rows.Scan(&h.ID, &h.FromCategory, &h.ToKind, &h.ToTemplate,
			&h.MinSeverity, &h.MinImpactLevel, &h.MaxHops, &h.Enabled); err != nil {
			return nil, fmt.Errorf("chain hops: 扫描: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HopDispatched 报告（finding, to_kind）是否已派发过——同一（finding, to_kind）
// 只派一次的去重查询（W2 派发即写边 + payload.hop 标记，本查询读回）。
// findingID 语义 = finding 的【图节点】id（exploration_nodes.id；findings 表行
// 的图身份是其 node_id——W2 派发器从 finding 行解析后传入）。
func (s *ExplorationStore) HopDispatched(findingID int64, toKind string) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("chain hops: store 为空")
	}
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1
FROM exploration_edges e
JOIN exploration_nodes n ON n.id=e.dst_id AND n.exploration_id=e.exploration_id
WHERE e.exploration_id=$1 AND e.src_id=$2 AND e.rel=$3 AND n.kind=$4
  AND n.payload->'hop'->>'to_kind'=$5)`,
		s.expID, findingID, RelDerivedFrom, KindIntent, toKind).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("chain hops: 去重查询: %w", err)
	}
	return ok, nil
}

// ---------- D-08-W2 派发器支撑面（不改 W1 访问语义；文件归属偏差已登记）----------

// ChainHopFinding 是续跳派发所需的最小 finding 行投影。
type ChainHopFinding struct {
	ID          int64
	TaskID      int64 // 0 = 无任务上下文（findings.task_id NULL）——派发跳过
	NodeID      int64 // 0 = 无图节点（历史行）——派发跳过
	VulnClass   string
	Name        string
	Summary     string
	Severity    string
	ImpactLevel int    // C-04 影响层级（0=未分档）
	Status      string // findings.status（分诊状态机；与节点验证态平行，见下）
}

// ChainHopFindingByNode 按 finding 的图节点 id 读最小投影（多条取最新——
// node_id 不是 findings 的唯一键）。查不到返回 nil（无错误）。
func (d *DB) ChainHopFindingByNode(nodeID int64) (*ChainHopFinding, error) {
	if d == nil {
		return nil, fmt.Errorf("chain hops: db 为空")
	}
	f := &ChainHopFinding{}
	var taskID, nodeIDCol sql.NullInt64
	err := d.QueryRow(`SELECT id, task_id, node_id, COALESCE(vulnclass,''), COALESCE(name,''),
COALESCE(summary,''), COALESCE(severity,''), COALESCE(impact_level,0), COALESCE(status,'pending')
FROM findings WHERE node_id=$1 ORDER BY id DESC LIMIT 1`, nodeID).
		Scan(&f.ID, &taskID, &nodeIDCol, &f.VulnClass, &f.Name, &f.Summary, &f.Severity, &f.ImpactLevel, &f.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("chain hops: 按 node 读 finding: %w", err)
	}
	f.TaskID = taskID.Int64
	f.NodeID = nodeIDCol.Int64
	return f, nil
}

// HopDepthOf 返回 finding 节点当前所处的续跳深度：产出它的链上意图（intent
// --RelYields--> finding 节点，RecordFinding 写边）里 payload.hop.hop_depth 的
// 最大值；非续跳产出（常规 planner/人工意图）返回 0——链的起点。
func (s *ExplorationStore) HopDepthOf(findingNodeID int64) (int, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("chain hops: store 为空")
	}
	var depth sql.NullInt64
	err := s.db.QueryRow(`SELECT max((n.payload->'hop'->>'hop_depth')::int)
FROM exploration_edges e
JOIN exploration_nodes n ON n.id=e.src_id AND n.exploration_id=e.exploration_id
WHERE e.exploration_id=$1 AND e.dst_id=$2 AND e.rel=$3 AND n.kind=$4
  AND n.payload->'hop' IS NOT NULL`,
		s.expID, findingNodeID, RelYields, KindIntent).Scan(&depth)
	if err != nil {
		return 0, fmt.Errorf("chain hops: 读链深度: %w", err)
	}
	return int(depth.Int64), nil
}

// chainHopNotify 是 validate_finding（verifier lane）confirmed 裁决的宿主回调
// （D-08-W2）：db 层只发信号，派发决策与执行全在 server 的 ChainHopper。包级
// 变量 + Set/Notify 两个 nil 安全入口——与 db.SetToolTableFallback 同款手法
// （宿主启动期注入一次，未装配 = 行为与从前完全一致）。
var chainHopNotify func(findingNodeID int64)

// SetChainHopNotify 装配续跳回调（server 启动期一次）。fn=nil 清除。
func SetChainHopNotify(fn func(findingNodeID int64)) {
	chainHopNotify = fn
}

// NotifyChainHop 通知「finding 节点已验证为 confirmed」（nil 回调 = no-op）。
// 由 agent 侧 validate_finding 工具的成功路径调用。
func NotifyChainHop(findingNodeID int64) {
	if chainHopNotify != nil {
		chainHopNotify(findingNodeID)
	}
}
