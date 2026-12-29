package db

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 偏锋探索（方法论驱动探索线）访问层：edge_cells / edge_runs。
//
// 分工与纪律：
//   - DDL 走独立幂等文件 db/schema_edge.sql（db/schema.sql 是 RESERVED），由
//     EnsureEdgeSchema 在启动期应用——与 EnsureLoopSchema 同款模式。
//   - 格点/运行是循环的【观测记账面】：判据进度必须落在格点行上（可审计性的
//     前提——结束后要能回答「哪些控制点乘哪些 UCA 型已被覆盖、哪些还没有」）；
//     只在运行表留一个最终布尔值则事后无法复算。
//   - stop_reason 取值固定七类（StopReason* 常量）：主路径（判据成立）与兜底
//     （三熔断）、边界（operator_guard）、异常（cancelled/failed）必须在统计上
//     可区分——判据触发率（doctrine_complete 占比）是自主终止是否真实发生的
//     唯一直接度量。
//   - edge_cells.attempts 是【格点尝试数】，与 exploration_nodes.attempts
//     （意图认领计数）语义无关——两处 DDL 注释都写死了这条边界。

//go:embed schema_edge.sql
var edgeSchemaSQL string

// edgeSchemaReady 记录某个连接已经应用过偏锋 DDL（与 loopTrackSchemaReady 同款）。
var edgeSchemaReady sync.Map

// EnsureEdgeSchema 应用偏锋探索的幂等 DDL。
func (d *DB) EnsureEdgeSchema() error {
	if _, ok := edgeSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(edgeSchemaSQL); err != nil {
		return fmt.Errorf("应用偏锋探索 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	edgeSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ensureEdgeSchema 是访问层的幂等入口。
func (d *DB) ensureEdgeSchema() error { return d.EnsureEdgeSchema() }

// ---------- stop_reason 七值（统计口径上必须可区分）----------

const (
	// StopReasonDoctrine 主路径：方法论判据成立（四门收尾的第四门过了）。
	StopReasonDoctrine = "doctrine_complete"
	// StopReasonDegenerate 兜底①：连续 N 条假设未通过溯因门禁。
	StopReasonDegenerate = "degenerate_hypothesis"
	// StopReasonStalled 兜底②：判据状态连续 M 轮无推进（规范化哈希不变）。
	StopReasonStalled = "criterion_stalled"
	// StopReasonCellExhausted 兜底③：格点封顶（attempts 达上限强制封格）。
	StopReasonCellExhausted = "cell_exhausted"
	// StopReasonOperatorGuard 边界层：人设最坏情况兜底（墙钟/轮数上限）。
	StopReasonOperatorGuard = "operator_guard"
	// StopReasonCancelled 运行异常：人工取消。
	StopReasonCancelled = "cancelled"
	// StopReasonFailed 运行异常：出错终止。
	StopReasonFailed = "failed"
)

// edge_cells.state 白名单常量。
const (
	EdgeCellOpen       = "open"
	EdgeCellDispatched = "dispatched"
	EdgeCellConfirmed  = "confirmed"
	EdgeCellDisproven  = "disproven"
	EdgeCellFolded     = "folded"
)

// EdgeCellMaxAttempts 是格点封顶阈值（熔断③）：同一格点下发满 N 次仍未确证
// ⇒ 强制封为 disproven 并退出候选集。代码常量不进 settings（与 guard 短路表
// 同理：熔断参数是安全属性，不是调优项）。
const EdgeCellMaxAttempts = 2

// arch/2.4：主 Loop → pianfeng 强门槛与共用账本常量（编译期常量，不进热改面）。
const (
	// EdgeAutoHighPriorityThreshold 是「常规高优意图」的 priority 下限；
	// edge_dispatch 默认 priority=6，刻意不把偏锋假设算作常规高优意图。
	EdgeAutoHighPriorityThreshold = 7
	// EdgeAutoNoProgressRounds 是自动切入要求的连续无进展终态意图条数。
	// 跨 run 复用 exploration_nodes.attempts / outcomes（与 edge_cells.attempts
	// 语义严格隔离——后者只是单任务上的格点尝试数）。
	EdgeAutoNoProgressRounds = 3
	// EdgeAutoMinRemainingTokens 是自动切入要求的主池剩余 token 下限
	// （AvailableBudget 已扣掉独立 10% 收尾缓冲池）。
	EdgeAutoMinRemainingTokens = 500
	// EdgeWakeBudgetProbeTokens 是 fireEdgeWake 唤醒一轮 edge_exec 之前的
	// 原子预扣探测额度（同一 ReserveTaskBudget 三段式账本，探测后立即释放）。
	EdgeWakeBudgetProbeTokens = 200
)

func edgeAutoEntryKey(taskID int64) string { return fmt.Sprintf("edge_auto_entry:%d", taskID) }

// EdgeCell 是 edge_cells 的一行。
type EdgeCell struct {
	ID             int64           `json:"id"`
	TaskID         int64           `json:"task_id"`
	CellID         string          `json:"cell_id"`
	MethodologyID  string          `json:"methodology_id"`
	State          string          `json:"state"`
	Attempts       int             `json:"attempts"`
	CriterionState json.RawMessage `json:"criterion_state"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// EdgeRun 是 edge_runs 的一行。
type EdgeRun struct {
	ID             int64           `json:"id"`
	TaskID         int64           `json:"task_id"`
	MethodologyID  string          `json:"methodology_id"`
	CriterionTrace json.RawMessage `json:"criterion_trace"`
	StopReason     string          `json:"stop_reason"`
	StopDetail     json.RawMessage `json:"stop_detail"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// StartEdgeRun 开一次偏锋运行（edge_run 工具建任务后调用；edge_activate 在
// 任务内模式时也可开运行行以记录判据轨迹）。
func (d *DB) StartEdgeRun(taskID int64, methodologyID string) (int64, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return 0, err
	}
	var id int64
	err := d.QueryRow(`
INSERT INTO edge_runs(task_id, methodology_id) VALUES ($1,$2) RETURNING id`,
		taskID, methodologyID).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("start edge run: %w", err)
	}
	return id, nil
}

// UpsertEdgeCell 幂等登记一个格点（初始化坐标系时批量调用；重复调用是 no-op）。
func (d *DB) UpsertEdgeCell(taskID int64, cellID, methodologyID string, criterionState map[string]any) error {
	if err := d.ensureEdgeSchema(); err != nil {
		return err
	}
	cs, err := json.Marshal(criterionState)
	if err != nil {
		return err
	}
	// JSONB-B3b：criterion_state 进 jsonb 前清洗；判据进度是核心记账，坏值拒绝。
	if cs, err = CleanJSONB(cs); err != nil {
		return fmt.Errorf("edge_cells.criterion_state 不可写: %w", err)
	}
	_, err = d.Exec(`
INSERT INTO edge_cells(task_id, cell_id, methodology_id, criterion_state)
VALUES ($1,$2,$3,$4)
ON CONFLICT (task_id, cell_id) DO NOTHING`, taskID, cellID, methodologyID, cs)
	return err
}

// RecordEdgeDispatch 记一次格点下发：attempts +1、state → dispatched。
// 返回更新后的 attempts；达到 EdgeCellMaxAttempts 时调用方应触发封格熔断。
func (d *DB) RecordEdgeDispatch(taskID int64, cellID string) (int, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return 0, err
	}
	var attempts int
	err := d.QueryRow(`
UPDATE edge_cells SET attempts = attempts + 1, state = $3
WHERE task_id=$1 AND cell_id=$2
RETURNING attempts`, taskID, cellID, EdgeCellDispatched).Scan(&attempts)
	if err != nil {
		return 0, fmt.Errorf("record edge dispatch: %w", err)
	}
	return attempts, nil
}

// ErrEdgeCellNotFound 表示事务内记下发时格点不存在（调用方据此触发自动建格）。
var ErrEdgeCellNotFound = errors.New("edge cell not found")

// ErrEdgeCellNotDispatchable 表示格点已到终态（confirmed/disproven/folded），
// 状态守卫拒绝再下发。
var ErrEdgeCellNotDispatchable = errors.New("edge cell not dispatchable")

// RecordEdgeDispatchTx 是 RecordEdgeDispatch 的事务内版本：锁住格点行、校验
// 状态守卫（仅 open/dispatched 可下发）后 attempts+1、state → dispatched。
// 返回更新后的 attempts 与行锁读到的旧状态；失败由调用方回滚整个事务
// （attempts 与 state 都回退到下发前）。
func (d *DB) RecordEdgeDispatchTx(tx *sql.Tx, taskID int64, cellID string) (int, string, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return 0, "", err
	}
	if tx == nil {
		return 0, "", fmt.Errorf("record edge dispatch tx: nil tx")
	}
	var attempts int
	var state string
	err := tx.QueryRow(
		"SELECT attempts, state FROM edge_cells WHERE task_id=$1 AND cell_id=$2 FOR UPDATE",
		taskID, cellID).Scan(&attempts, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", ErrEdgeCellNotFound
	}
	if err != nil {
		return 0, "", fmt.Errorf("record edge dispatch tx: %w", err)
	}
	if state != EdgeCellOpen && state != EdgeCellDispatched {
		return attempts, state, fmt.Errorf("%w: %s", ErrEdgeCellNotDispatchable, state)
	}
	if err := tx.QueryRow(
		"UPDATE edge_cells SET attempts = attempts + 1, state = $3 WHERE task_id=$1 AND cell_id=$2 RETURNING attempts",
		taskID, cellID, EdgeCellDispatched).Scan(&attempts); err != nil {
		return 0, state, fmt.Errorf("record edge dispatch tx: %w", err)
	}
	return attempts, state, nil
}

// FoldEdgeCellTx 是 FoldEdgeCell 的事务内版本（封格与下发记账同事务提交/回滚）。
func (d *DB) FoldEdgeCellTx(tx *sql.Tx, taskID int64, cellID, state string) error {
	if err := d.ensureEdgeSchema(); err != nil {
		return err
	}
	if tx == nil {
		return fmt.Errorf("fold edge cell tx: nil tx")
	}
	if state != EdgeCellFolded && state != EdgeCellDisproven && state != EdgeCellConfirmed {
		return fmt.Errorf("非法格点终态 %q", state)
	}
	_, err := tx.Exec("UPDATE edge_cells SET state=$3 WHERE task_id=$1 AND cell_id=$2", taskID, cellID, state)
	return err
}

// EdgeCellSettlement 是一次「意图终态 → 格点回写」的幂等载荷。
//
// 幂等键 = (intent_id, intent_attempts, terminal_state)，落在 criterion_state 的
// settled_intent_id / settled_attempt / settled_outcome 三个键上：
//   - 相同 key 再次抵达 = no-op（迟到重放/批量补跑不重复写判据）；
//   - done：仅当格点仍处于 open/dispatched 且 marker 不是同 key 时才写
//     confirmed/disproven——绝不覆盖其它意图已落定的格点终态；
//   - 非 done（exhausted/stopped/blocked/deleted…）：仅当格点 state='dispatched'
//     时放回 open（其余情况只按幂等键写判据，供 replay 收敛）。
type EdgeCellSettlement struct {
	TaskID         int64
	CellID         string
	IntentID       int64
	IntentAttempts int
	Outcome        string // 意图终态
	Verdict        string // done 时的格点终态：confirmed / disproven
	Criterion      map[string]any
}

// SettleEdgeCellByIntent 以条件 UPDATE 写格点判据/状态。返回是否真的改了一行
// （false = 幂等命中、格点已处于其它意图的终态、或被另一在飞意图占用，未覆盖）。
//
// 归属守卫：若同探索图上仍有别的意图（id<>本次意图，state in open/running/
// paused）挂在同一格点上，本次结算不改行——旧 ReopenEdgeCell 只看 state=
// dispatched 不看归属，会把别人在飞的格点误重开/抢写终态。
func (d *DB) SettleEdgeCellByIntent(s EdgeCellSettlement) (bool, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return false, err
	}
	if s.TaskID <= 0 || strings.TrimSpace(s.CellID) == "" || s.IntentID <= 0 || strings.TrimSpace(s.Outcome) == "" {
		return false, fmt.Errorf("格点结算参数不完整")
	}
	criterion := map[string]any{}
	for k, v := range s.Criterion {
		criterion[k] = v
	}
	criterion["settled_intent_id"] = s.IntentID
	criterion["settled_attempt"] = s.IntentAttempts
	criterion["settled_outcome"] = s.Outcome
	cs, err := json.Marshal(criterion)
	if err != nil {
		return false, err
	}
	// JSONB-B2（0.18.130）：写 jSONB 列前清洗，坏值拒绝（结算不能半写）。
	if cs, err = CleanJSONB(cs); err != nil {
		return false, err
	}
	keyIntent := strconv.FormatInt(s.IntentID, 10)
	keyAttempt := strconv.Itoa(s.IntentAttempts)
	if s.Outcome == "done" {
		if s.Verdict != EdgeCellConfirmed && s.Verdict != EdgeCellDisproven {
			return false, fmt.Errorf("非法格点结论 %q", s.Verdict)
		}
		res, err := d.Exec("UPDATE edge_cells "+
			"SET criterion_state=$3::jsonb, state=$4 "+
			"WHERE task_id=$1 AND cell_id=$2 "+
			"  AND state IN ('open','dispatched') "+
			"  AND NOT (COALESCE(criterion_state->>'settled_intent_id','') = $5 "+
			"           AND COALESCE(criterion_state->>'settled_attempt','') = $6 "+
			"           AND COALESCE(criterion_state->>'settled_outcome','') = $7) "+
			"  AND NOT EXISTS ("+
			"    SELECT 1 FROM exploration_nodes a "+
			"    JOIN tasks t ON t.exploration_id = a.exploration_id "+
			"    WHERE t.id = edge_cells.task_id AND t.deleted_at IS NULL "+
			"      AND a.kind = 'intent' "+
			"      AND a.state IN ('open','running','paused') "+
			"      AND a.id <> $8 "+
			"      AND a.payload->>'edge_cell' = edge_cells.cell_id)",
			s.TaskID, s.CellID, cs, s.Verdict, keyIntent, keyAttempt, s.Outcome, s.IntentID)
		if err != nil {
			return false, fmt.Errorf("settle edge cell: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("settle edge cell: 读取更新行数失败: %w", err)
		}
		return n > 0, nil
	}
	res, err := d.Exec("UPDATE edge_cells "+
		"SET criterion_state=$3::jsonb, "+
		"    state = CASE WHEN state='dispatched' THEN 'open' ELSE state END "+
		"WHERE task_id=$1 AND cell_id=$2 "+
		"  AND state IN ('open','dispatched') "+
		"  AND NOT (COALESCE(criterion_state->>'settled_intent_id','') = $4 "+
		"           AND COALESCE(criterion_state->>'settled_attempt','') = $5 "+
		"           AND COALESCE(criterion_state->>'settled_outcome','') = $6) "+
		"  AND NOT EXISTS ("+
		"    SELECT 1 FROM exploration_nodes a "+
		"    JOIN tasks t ON t.exploration_id = a.exploration_id "+
		"    WHERE t.id = edge_cells.task_id AND t.deleted_at IS NULL "+
		"      AND a.kind = 'intent' "+
		"      AND a.state IN ('open','running','paused') "+
		"      AND a.id <> $7 "+
		"      AND a.payload->>'edge_cell' = edge_cells.cell_id)",
		s.TaskID, s.CellID, cs, keyIntent, keyAttempt, s.Outcome, s.IntentID)
	if err != nil {
		return false, fmt.Errorf("settle edge cell: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("settle edge cell: 读取更新行数失败: %w", err)
	}
	return n > 0, nil
}

// StaleEdgeCell 是滞留 dispatched 的格点及其最新意图信息（reconciliation 输入）。
type StaleEdgeCell struct {
	TaskID               int64
	CellID               string
	Attempts             int
	LatestIntentID       int64
	LatestIntentState    string
	LatestIntentAttempts int
}

// ListStaleDispatchedEdgeCells 列出跨任务滞留 dispatched 的格点：同探索图上
// 不存在任何在飞意图（open/running/paused，payload edge_cell=cell_id），并带回
// 该格点最新一条意图的 id/state/attempts。limit<=0 取 100。
func (d *DB) ListStaleDispatchedEdgeCells(limit int) ([]*StaleEdgeCell, error) {
	return d.listStaleDispatchedEdgeCells(0, limit)
}

// ListStaleDispatchedEdgeCellsForTask 是 ListStaleDispatchedEdgeCells 的单任务版
// （fireEdgeWake 在算判据哈希之前对本任务即时收敛，走 (task_id,state) 索引）。
func (d *DB) ListStaleDispatchedEdgeCellsForTask(taskID int64, limit int) ([]*StaleEdgeCell, error) {
	if taskID <= 0 {
		return nil, nil
	}
	return d.listStaleDispatchedEdgeCells(taskID, limit)
}

func (d *DB) listStaleDispatchedEdgeCells(taskID int64, limit int) ([]*StaleEdgeCell, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.Query(`
SELECT ec.task_id, ec.cell_id, ec.attempts,
       COALESCE(li.id, 0), COALESCE(li.state, ''), COALESCE(li.attempts, 0)
FROM edge_cells ec
JOIN tasks t ON t.id = ec.task_id AND t.deleted_at IS NULL
LEFT JOIN LATERAL (
    SELECT n.id, n.state, n.attempts
    FROM exploration_nodes n
    WHERE n.exploration_id = t.exploration_id
      AND n.kind = 'intent'
      AND n.payload->>'edge_cell' = ec.cell_id
    ORDER BY n.id DESC
    LIMIT 1
) li ON true
WHERE ec.state = 'dispatched'
  AND ($2::bigint = 0 OR ec.task_id = $2::bigint)
  AND NOT EXISTS (
    SELECT 1 FROM exploration_nodes a
    WHERE a.exploration_id = t.exploration_id
      AND a.kind = 'intent'
      AND a.state IN ('open','running','paused')
      AND a.payload->>'edge_cell' = ec.cell_id
  )
ORDER BY ec.task_id, ec.cell_id
LIMIT $1`, limit, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*StaleEdgeCell{}
	for rows.Next() {
		c := &StaleEdgeCell{}
		if err := rows.Scan(&c.TaskID, &c.CellID, &c.Attempts,
			&c.LatestIntentID, &c.LatestIntentState, &c.LatestIntentAttempts); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ReopenStaleEdgeCell 把「已 dispatched 且无在飞意图」的滞留格点放回 open。
// 条件 UPDATE 兜住与并发新下发的竞争：此刻若已有在飞意图（或格点已不在
// dispatched / 任务已删），不改任何行。不递减 attempts、不伪造结论。
func (d *DB) ReopenStaleEdgeCell(taskID int64, cellID string) (bool, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return false, err
	}
	res, err := d.Exec(`
UPDATE edge_cells ec
SET state=$3
FROM tasks t
WHERE ec.task_id=$1 AND ec.cell_id=$2 AND ec.state=$4
  AND t.id = ec.task_id AND t.deleted_at IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM exploration_nodes a
    WHERE a.exploration_id = t.exploration_id
      AND a.kind = 'intent'
      AND a.state IN ('open','running','paused')
      AND a.payload->>'edge_cell' = ec.cell_id
  )`, taskID, cellID, EdgeCellOpen, EdgeCellDispatched)
	if err != nil {
		return false, fmt.Errorf("reopen stale edge cell: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reopen stale edge cell: 读取更新行数失败: %w", err)
	}
	return n > 0, nil
}

// FoldEdgeCell 封格（熔断③或判据否定）：state → folded/disproven。
func (d *DB) FoldEdgeCell(taskID int64, cellID, state string) error {
	if err := d.ensureEdgeSchema(); err != nil {
		return err
	}
	if state != EdgeCellFolded && state != EdgeCellDisproven && state != EdgeCellConfirmed {
		return fmt.Errorf("非法格点终态 %q", state)
	}
	_, err := d.Exec(`UPDATE edge_cells SET state=$3 WHERE task_id=$1 AND cell_id=$2`, taskID, cellID, state)
	return err
}

// ListEdgeCells 列任务的格点（判据进度查询面）。
func (d *DB) ListEdgeCells(taskID int64) ([]*EdgeCell, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`
SELECT id, task_id, cell_id, methodology_id, state, attempts, criterion_state, created_at, updated_at
FROM edge_cells WHERE task_id=$1 ORDER BY cell_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EdgeCell
	for rows.Next() {
		c := &EdgeCell{}
		if err := rows.Scan(&c.ID, &c.TaskID, &c.CellID, &c.MethodologyID, &c.State,
			&c.Attempts, &c.CriterionState, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out == nil {
		out = []*EdgeCell{}
	}
	return out, nil
}

// OpenEdgeRun 取任务上未收尾的运行（stop_reason 为空）；没有返回 (nil, nil)。
func (d *DB) OpenEdgeRun(taskID int64) (*EdgeRun, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return nil, err
	}
	run := &EdgeRun{}
	err := d.QueryRow(`
SELECT id, task_id, methodology_id, criterion_trace, stop_reason, stop_detail, created_at, updated_at
FROM edge_runs WHERE task_id=$1 AND stop_reason='' ORDER BY id DESC LIMIT 1`, taskID).
		Scan(&run.ID, &run.TaskID, &run.MethodologyID, &run.CriterionTrace, &run.StopReason,
			&run.StopDetail, &run.CreatedAt, &run.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

// AppendEdgeCriterionTrace 往运行轨迹追加一条判据对账记录（edge_exec 每轮一条）。
func (d *DB) AppendEdgeCriterionTrace(runID int64, entry map[string]any) error {
	if err := d.ensureEdgeSchema(); err != nil {
		return err
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	// JSONB-B2（0.18.130）：criterion_trace 追加前清洗。
	if b, err = CleanJSONB(b); err != nil {
		return err
	}
	_, err = d.Exec(`
UPDATE edge_runs SET criterion_trace = criterion_trace || $2::jsonb WHERE id=$1`, runID, b)
	return err
}

// ConcludeEdgeRun 收尾一次运行：写 stop_reason 与 detail（唯一写入口——
// edge_conclude 工具与熔断路径都走这里；调用方负责审计与人工确认分支）。
func (d *DB) ConcludeEdgeRun(runID int64, stopReason string, stopDetail map[string]any) error {
	if err := d.ensureEdgeSchema(); err != nil {
		return err
	}
	switch stopReason {
	case StopReasonDoctrine, StopReasonDegenerate, StopReasonStalled,
		StopReasonCellExhausted, StopReasonOperatorGuard, StopReasonCancelled, StopReasonFailed:
	default:
		return fmt.Errorf("非法 stop_reason %q（必须是七类之一）", stopReason)
	}
	b, err := json.Marshal(stopDetail)
	if err != nil {
		return err
	}
	// JSONB-B3b：stop_detail 是附属明细——不可写时降级空对象并记日志（不得静默），
	// stop_reason 仍必须落库，否则运行永远收不了尾。
	if cleaned, cerr := CleanJSONB(b); cerr != nil {
		log.Printf("[edge] stop_detail 不可写，降级为空对象: %v", cerr)
		b = []byte(`{}`)
	} else {
		b = cleaned
	}
	_, err = d.Exec(`UPDATE edge_runs SET stop_reason=$2, stop_detail=$3 WHERE id=$1`,
		runID, stopReason, b)
	return err
}

// ---------- tasks 表的 edge 字段（methodology_id / edge_mode）----------

// SetTaskEdgeMode 写任务的偏锋模式字段（edge_run 建任务时 / edge_activate 热切时）。
// methodologyID 为空串 = 清除方法论（关模式时传空 + off）。
func (d *DB) SetTaskEdgeMode(taskID int64, on bool, methodologyID string) error {
	_, err := d.Exec(`UPDATE tasks SET edge_mode=$2, methodology_id=$3 WHERE id=$1`,
		taskID, on, methodologyID)
	return err
}

// TaskEdgeFields 读任务的偏锋模式字段；任务不存在返回 (false, "", false)。
func (d *DB) TaskEdgeFields(taskID int64) (edgeMode bool, methodologyID string, ok bool) {
	err := d.QueryRow(`SELECT edge_mode, methodology_id FROM tasks WHERE id=$1`, taskID).
		Scan(&edgeMode, &methodologyID)
	if err != nil {
		return false, "", false
	}
	return edgeMode, methodologyID, true
}

// ErrNoOpenEdgeRun 标记「任务没有进行中的偏锋运行」（0.15.13：调用方按
// errors.Is 区分语义性 404 与后端错误，不再靠错误文案字符串匹配）。
var ErrNoOpenEdgeRun = errors.New("no open edge run")

// StopOpenEdgeRun 人工停止任务的 open 运行（stop_reason=cancelled，0.15.2
// 偏锋页交互面）。无 open 行返回 ErrNoOpenEdgeRun 包装错误。返回收尾的 run id。
func (d *DB) StopOpenEdgeRun(taskID int64, reason string) (int64, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return 0, err
	}
	var runID int64
	err := d.QueryRow(`
UPDATE edge_runs SET stop_reason=$2, stop_detail=jsonb_build_object('reason','人工停止'), updated_at=now()
WHERE id = (SELECT id FROM edge_runs WHERE task_id=$1 AND stop_reason='' ORDER BY id DESC LIMIT 1)
RETURNING id`, taskID, reason).Scan(&runID)
	if err == sql.ErrNoRows {
		return 0, fmt.Errorf("任务 #%d 无进行中的偏锋运行: %w", taskID, ErrNoOpenEdgeRun)
	}
	if err != nil {
		return 0, fmt.Errorf("stop open run: %w", err)
	}
	return runID, nil
}

// ListOpenEdgeRuns 列全部未收尾的偏锋运行（fireEdgeWake 的候选流；与 fireGoals
// 同款：调度器按 scheduler_state 水位去重，这里只给「还没停」的行）。
func (d *DB) ListOpenEdgeRuns() ([]*EdgeRun, error) {
	if err := d.ensureEdgeSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`
SELECT id, task_id, methodology_id, criterion_trace, stop_reason, stop_detail, created_at, updated_at
FROM edge_runs WHERE stop_reason='' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EdgeRun
	for rows.Next() {
		r := &EdgeRun{}
		if err := rows.Scan(&r.ID, &r.TaskID, &r.MethodologyID, &r.CriterionTrace, &r.StopReason,
			&r.StopDetail, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------- 偏锋总览（前端总览页数据源）----------

// EdgeTaskOverview 是「偏锋总览」一行：一个 edge_mode 任务 + 它的判据进度。
type EdgeTaskOverview struct {
	TaskID      int64          `json:"task_id"`
	TaskDesc    string         `json:"task_desc"`
	TaskGoal    string         `json:"task_goal"`
	Status      string         `json:"status"`
	Methodology string         `json:"methodology_id"`
	CellsTotal  int            `json:"cells_total"`
	CellsDone   int            `json:"cells_terminal"`
	Progress    float64        `json:"criterion_progress"`
	OpenRun     *EdgeRun       `json:"open_run"`
	StopStats   map[string]int `json:"stop_stats"`
}

// ListEdgeTasksOverview 列全部 edge_mode 的未删任务及其判据进度
// （偏锋总览页的数据源；零 LLM，纯机械汇总）。判据进度 = 终态格点 / 总格点。
func (d *DB) ListEdgeTasksOverview() ([]*EdgeTaskOverview, error) {
	rows, err := d.Query(`
SELECT t.id, t.description, t.goal, t.status, COALESCE(t.methodology_id,'')
FROM tasks t
WHERE t.edge_mode=true AND t.deleted_at IS NULL
ORDER BY t.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EdgeTaskOverview
	ids := []int64{}
	byID := map[int64]*EdgeTaskOverview{}
	for rows.Next() {
		o := &EdgeTaskOverview{StopStats: map[string]int{}}
		if err := rows.Scan(&o.TaskID, &o.TaskDesc, &o.TaskGoal, &o.Status, &o.Methodology); err != nil {
			return nil, err
		}
		out = append(out, o)
		ids = append(ids, o.TaskID)
		byID[o.TaskID] = o
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	// EDGE-OVERVIEW-BATCH-1（调研 L0-4）：1+3N 次查询收敛为 3 条 ANY 批量查询；
	// 字段、顺序与逐任务口径逐字等价。
	cellRows, err := d.Query(`SELECT task_id, state FROM edge_cells WHERE task_id = ANY($1::bigint[])`, ids)
	if err != nil {
		return nil, err
	}
	for cellRows.Next() {
		var tid int64
		var state string
		if err := cellRows.Scan(&tid, &state); err != nil {
			cellRows.Close()
			return nil, err
		}
		if o, ok := byID[tid]; ok {
			o.CellsTotal++
			if state == EdgeCellConfirmed || state == EdgeCellDisproven || state == EdgeCellFolded {
				o.CellsDone++
			}
		}
	}
	if err := cellRows.Err(); err != nil {
		cellRows.Close()
		return nil, err
	}
	cellRows.Close()
	for _, o := range out {
		if o.CellsTotal > 0 {
			o.Progress = float64(o.CellsDone) / float64(o.CellsTotal)
		}
	}
	runRows, err := d.Query(`SELECT DISTINCT ON (task_id)
		id, task_id, methodology_id, criterion_trace, stop_reason, stop_detail, created_at, updated_at
		FROM edge_runs WHERE task_id = ANY($1::bigint[]) AND stop_reason=''
		ORDER BY task_id, id DESC`, ids)
	if err != nil {
		return nil, err
	}
	for runRows.Next() {
		run := &EdgeRun{}
		if err := runRows.Scan(&run.ID, &run.TaskID, &run.MethodologyID, &run.CriterionTrace,
			&run.StopReason, &run.StopDetail, &run.CreatedAt, &run.UpdatedAt); err != nil {
			runRows.Close()
			return nil, err
		}
		if o, ok := byID[run.TaskID]; ok {
			o.OpenRun = run
		}
	}
	if err := runRows.Err(); err != nil {
		runRows.Close()
		return nil, err
	}
	runRows.Close()
	stopRows, err := d.Query(`SELECT task_id, stop_reason, COUNT(*) FROM edge_runs
		WHERE task_id = ANY($1::bigint[]) GROUP BY task_id, stop_reason`, ids)
	if err != nil {
		return nil, err
	}
	for stopRows.Next() {
		var tid int64
		var reason string
		var n int
		if err := stopRows.Scan(&tid, &reason, &n); err != nil {
			stopRows.Close()
			return nil, err
		}
		if o, ok := byID[tid]; ok {
			o.StopStats[reason] = n
		}
	}
	if err := stopRows.Err(); err != nil {
		stopRows.Close()
		return nil, err
	}
	stopRows.Close()
	return out, nil
}

// ---------- arch/2.4：共用预算账本 + 自动切入强门槛 + 证据格式口径 ----------

// ReserveEdgeTaskBudget 让偏锋宿主调用与主 Loop 共用同一 ReserveTaskBudget
// 三段式账本（任务级优先、全局兜底；未配置限额返回 (0,nil) 不改无预算部署）。
func (d *DB) ReserveEdgeTaskBudget(taskID int64, estimatedMax int64, purpose string) (int64, error) {
	if taskID <= 0 {
		return 0, errors.New("偏锋预算预扣必须带 task_id")
	}
	return d.ReserveTaskBudget(strconv.FormatInt(taskID, 10), estimatedMax, purpose)
}

// ProbeEdgeTaskBudget 用同一账本做「这一轮是否还有可用额度」的原子预扣探测：
// 预扣成功即释放，不重复计费；主池（含并发在飞预扣）不足时返回 false。
// 非 ErrTaskBudgetExceeded 的错误原样返回，由调用方 fail-closed 处理。
func (d *DB) ProbeEdgeTaskBudget(taskID int64, estimatedMax int64, purpose string) (bool, error) {
	id, err := d.ReserveEdgeTaskBudget(taskID, estimatedMax, purpose)
	if errors.Is(err, ErrTaskBudgetExceeded) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if id == 0 {
		return true, nil // 未配置任务预算 ⇒ 不启用预扣
	}
	if err := d.ReleaseTaskBudget(id); err != nil {
		return false, fmt.Errorf("释放偏锋预算探测预扣失败: %w", err)
	}
	return true, nil
}

// HasActiveRegularHighPriorityIntent 查任务的探索图上是否仍有【常规高优意图】
// 在途（state ∈ open/running/paused、priority ≥ EdgeAutoHighPriorityThreshold、
// 非 edge_cell 偏锋假设）。自动切入条件①。
func (d *DB) HasActiveRegularHighPriorityIntent(taskID int64) (bool, error) {
	if taskID <= 0 {
		return false, errors.New("查询常规高优意图必须带 task_id")
	}
	var exists bool
	err := d.QueryRow(`
SELECT EXISTS (
  SELECT 1 FROM exploration_nodes n
  JOIN tasks t ON t.exploration_id = n.exploration_id
  WHERE t.id = $1 AND t.deleted_at IS NULL
    AND n.kind = 'intent'
    AND n.state IN ('open','running','paused')
    AND n.priority >= $2
    AND NOT (n.payload ? 'edge_cell')
)`, taskID, EdgeAutoHighPriorityThreshold).Scan(&exists)
	return exists, err
}

// RecentNoProgressStreak 数探索图上【连续】无进展的常规终态意图条数（跨 run）：
// 由近及远读终态意图，遇到 state='done'（有实际产出进展）即停；其余
// exhausted/blocked/stopped 且 attempts>0、outcomes 末项非 done 的计一条。
// 严格复用 exploration_nodes.attempts / outcomes，不碰 edge_cells.attempts。
// 自动切入条件②。
func (d *DB) RecentNoProgressStreak(taskID int64, limit int) (int, error) {
	if taskID <= 0 {
		return 0, errors.New("查询连续无进展必须带 task_id")
	}
	if limit <= 0 {
		limit = EdgeAutoNoProgressRounds
	}
	rows, err := d.Query(`
SELECT n.state, n.attempts, COALESCE(n.outcomes, '[]'::jsonb)
FROM exploration_nodes n
JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE t.id = $1 AND t.deleted_at IS NULL
  AND n.kind = 'intent'
  AND n.state IN ('done','blocked','exhausted','stopped')
  AND NOT (n.payload ? 'edge_cell')
ORDER BY n.completed_at DESC NULLS LAST, n.id DESC
LIMIT $2`, taskID, limit)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	streak := 0
	for rows.Next() {
		var state, outcomes string
		var attempts int
		if err := rows.Scan(&state, &attempts, &outcomes); err != nil {
			return 0, err
		}
		if state == "done" {
			break
		}
		if attempts <= 0 {
			break
		}
		var list []string
		if err := json.Unmarshal([]byte(outcomes), &list); err != nil {
			break
		}
		if len(list) > 0 && list[len(list)-1] == "done" {
			break
		}
		streak++
	}
	return streak, rows.Err()
}

// EdgeAutoGateConditions 是自动切入偏锋的三条件逐项判定（失败原因可审计）。
type EdgeAutoGateConditions struct {
	RegularHighPriorityCleared bool  `json:"regular_high_priority_cleared"`
	NoProgressStreak           int   `json:"no_progress_streak"`
	BudgetSufficient           bool  `json:"budget_sufficient"`
	BudgetConfigured           bool  `json:"budget_configured"`
	RemainingMainTokens        int64 `json:"remaining_main_tokens"`
}

// Allowed 报三条件是否全部满足。任何读库错误都已把对应条件置 false（fail-closed）。
func (c EdgeAutoGateConditions) Allowed() bool {
	return c.RegularHighPriorityCleared &&
		c.NoProgressStreak >= EdgeAutoNoProgressRounds &&
		c.BudgetSufficient
}

// EvaluateEdgeAutoGate 确定性评估自动切入强门槛，不改任何状态。
// 预算未配置时按 1.6 既定语义视为不设限（条件③成立）；一旦配置即要求
// 主池剩余 ≥ EdgeAutoMinRemainingTokens 且全局二级扩展未冻结。
func (d *DB) EvaluateEdgeAutoGate(taskID int64) (EdgeAutoGateConditions, error) {
	c := EdgeAutoGateConditions{}
	hasHigh, err := d.HasActiveRegularHighPriorityIntent(taskID)
	if err != nil {
		return c, fmt.Errorf("自动切入条件①读探索图失败: %w", err)
	}
	c.RegularHighPriorityCleared = !hasHigh
	streak, err := d.RecentNoProgressStreak(taskID, EdgeAutoNoProgressRounds)
	if err != nil {
		return c, fmt.Errorf("自动切入条件②读探索图失败: %w", err)
	}
	c.NoProgressStreak = streak
	snap, err := d.TaskBudgetSnapshot(strconv.FormatInt(taskID, 10))
	if err != nil {
		return c, fmt.Errorf("自动切入条件③读任务预算失败: %w", err)
	}
	c.BudgetConfigured = snap.BudgetTokens > 0
	c.RemainingMainTokens = snap.RemainingMainTokens
	if !c.BudgetConfigured {
		c.BudgetSufficient = true
	} else {
		frozen, err := d.GlobalExpansionFrozen()
		if err != nil {
			return c, fmt.Errorf("自动切入条件③读全局冻结失败: %w", err)
		}
		c.BudgetSufficient = !frozen && snap.RemainingMainTokens >= EdgeAutoMinRemainingTokens
	}
	return c, nil
}

// EdgeAutoEntryUsed 读 scheduler_state 中单任务自动切入额度是否已用掉（跨重启持久）。
func (d *DB) EdgeAutoEntryUsed(taskID int64) (bool, error) {
	v, err := d.GetSchedState(edgeAutoEntryKey(taskID))
	return v == "1", err
}

// ClaimEdgeAutoEntry 原子领取单任务仅 1 次的自动切入额度（持久化在
// scheduler_state，与 edge_breaker/edge_wake 同款重启语义）。返回 false
// 表示该任务已自动切入过；手动切入不调本函数、不受此限。
func (d *DB) ClaimEdgeAutoEntry(taskID int64) (bool, error) {
	if taskID <= 0 {
		return false, errors.New("领取自动切入额度必须带 task_id")
	}
	res, err := d.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,'1')
		ON CONFLICT (key) DO NOTHING`, edgeAutoEntryKey(taskID))
	if err != nil {
		return false, fmt.Errorf("领取自动切入额度失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取自动切入额度结果失败: %w", err)
	}
	return n > 0, nil
}

// EdgeEvidenceSummary 是偏锋产出的漏洞证据与主 Loop 同格式的机械核对
// （evidence.Store.Record 同事务写 root_cause_key / evidence_status，
//
//	Bind 追加 finding_traffic_bindings 并递增 findings.evidence_version）。
type EdgeEvidenceSummary struct {
	Format        string `json:"format"`
	Total         int    `json:"evidence_total"`
	WithRootCause int    `json:"evidence_with_root_cause_key"`
	Bound         int    `json:"evidence_bound"`
	NonConforming int    `json:"evidence_non_conforming"`
}

// EdgeEvidenceSummary 汇总一个偏锋任务的证据格式口径，写进 edge_runs.stop_detail，
// 让 doctrine_complete 的统计同时可核对「证据是否走了统一 Store」。
func (d *DB) EdgeEvidenceSummary(taskID int64) (EdgeEvidenceSummary, error) {
	s := EdgeEvidenceSummary{Format: "evidence_store"}
	if taskID <= 0 {
		return s, nil
	}
	err := d.QueryRow(`
SELECT count(*),
       count(*) FILTER (WHERE COALESCE(f.root_cause_key,'') <> ''),
       count(*) FILTER (WHERE f.evidence_version > 0
          OR EXISTS (SELECT 1 FROM finding_traffic_bindings b WHERE b.finding_id = f.id)),
       count(*) FILTER (WHERE COALESCE(f.root_cause_key,'') = ''
          OR COALESCE(f.evidence_status,'') NOT IN ('verified','unverified','na')
          OR (f.evidence_version > 0
              AND NOT EXISTS (SELECT 1 FROM finding_traffic_bindings b WHERE b.finding_id = f.id)))
FROM findings f WHERE f.task_id = $1`, taskID).
		Scan(&s.Total, &s.WithRootCause, &s.Bound, &s.NonConforming)
	if err != nil {
		return s, fmt.Errorf("汇总偏锋证据格式失败: %w", err)
	}
	if s.NonConforming > 0 {
		s.Format = "mixed"
	}
	return s, nil
}
