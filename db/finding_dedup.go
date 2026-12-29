// finding 去重的人工合并原语（E-04，0.15.174）。
//
// 0.15.35（evidence/finding_dedup.go）已落「自动标记，不自动合并」：root_cause_key
// 是同根因合并提议，合并走人工——自动合并会把多条各自独立登记/验证的记录折叠成
// 一个高后果写，且破坏复核流（标记是提议，合并是人权）。但 0.15.35 只给了标记，
// 没给行使人权的工具：合并原语、候选清单、冲突守卫都缺位。本文件补的正是这一段，
// 仍不给任何自动合并开闸：
//
//   - MergeFindingIntoParent 只能由操作者显式调用（server/finding_merge.go 的
//     POST /api/exploration/findings/{id}/merge），一个事务内完成：守卫 → 子置
//     duplicate+parent_finding_id → 父追加 affected_locations+merge_count → 审计；
//   - 守卫 fail-closed：key 不一致/空 key/自并/已并/父自身是 duplicate 一律拒绝；
//     同根因但严重度冲突必须显式 override（卡面「宁可重复，不可错并」），override
//     记进审计 payload；
//   - 跨任务合并天然支持（不按 task 过滤父候选）：父 task_id 保持首次发现任务，
//     affected_locations 的 task_id 记来源任务（卡面「跨任务标注来源」）；
//   - ListDedupCandidates 给人工一张待裁决清单（按 key 聚组 + 严重度冲突/跨任务
//     标志），合并后组自然消失。
//
// 不采纳（差异留档，卡面原文 vs 仓库现实）：①卡面自动合并子 finding——违反
// 0.15.35 已裁决模型，不建；②卡面 RootCauseKey(cwe,sink,file-stem) 键公式——
// 本仓 finding 无 cwe/sink/组件字段（DAST 模型：自由文本证据+URL 归因），且换
// 公式作废已存 root_cause_key，归一化目标（query 无关、变体段归一）0.15.35 的
// NormalizePathPattern 已覆盖；③root_cause_key 全局唯一索引——见 schema 注释。

package db

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	//go:embed schema_finding_dedup.sql
	findingDedupSchemaSQL string
	// 每 *sql.DB 幂等一次（与 finding_oracle 同款）。
	findingDedupSchemaReady sync.Map
)

// EnsureFindingDedupSchema 幂等应用去重台账列 DDL（E-04）。
func (d *DB) EnsureFindingDedupSchema() error {
	if _, ok := findingDedupSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(findingDedupSchemaSQL); err != nil {
		return fmt.Errorf("应用 finding 去重 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	findingDedupSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// 可区分的合并守卫错误（errors.Is）：调用方（HTTP 层/前端）要能分辨拒绝原因。
var (
	// ErrDedupSelfMerge 把 finding 并入自身。
	ErrDedupSelfMerge = errors.New("不能把 finding 并入自身")
	// ErrDedupEmptyKey 任一方 root_cause_key 为空：没标记就没提议，不参与合并。
	ErrDedupEmptyKey = errors.New("root_cause_key 为空的 finding 不参与合并（宁缺勿错口径）")
	// ErrDedupKeyMismatch 两条 finding 的 root_cause_key 不一致：不同根因不许并。
	ErrDedupKeyMismatch = errors.New("两条 finding 的 root_cause_key 不一致，不是同根因")
	// ErrDedupAlreadyMerged 子 finding 已并入别的父 finding。
	ErrDedupAlreadyMerged = errors.New("该 finding 已并入父 finding，不能重复合并")
	// ErrDedupParentIsChild 父 finding 自身已是 duplicate：不允许链式合并
	//（父必须是无父的根记录，合并树只有两层）。
	ErrDedupParentIsChild = errors.New("父 finding 自身已是 duplicate，不允许链式合并")
	// ErrDedupSeverityConflict 同 key 但严重度冲突：卡面「宁可重复，不可错并」——
	// 不带显式 override 不许合并，override 会记进审计。
	ErrDedupSeverityConflict = errors.New("同根因但严重度冲突，需显式确认才能合并")
	// ErrFindingDuplicateRootCause 是 DEDUP-1 重复上报硬闸的哨兵错误：本任务已
	// 存在同 root_cause_key 的活行。错误详情用 FindingDedupConflictError 携带
	// 已有 finding_id（调用方据此给下一步指引）。
	ErrFindingDuplicateRootCause = errors.New("duplicate_root_cause")
)

// FindingDedupRejectCode 是重复上报拒绝文案里的机器可读原因码。
const FindingDedupRejectCode = "duplicate_root_cause"

// 重复上报硬闸的 operator 显式开关。默认开；只有同时写
// finding_dedup_gate=off 与 finding_dedup_gate_off_confirmed=1 才旁路，
// 未确认的 off 一律按默认开执行（fail-closed，形态同 confirm_fail_open /
// intercept_ask_timeout_allow_confirmed 的一次性确认纪律）。旁路放行会写
// finding_dedup_gate_bypassed 审计。
const (
	FindingDedupGateSetting             = "finding_dedup_gate"
	FindingDedupGateOffConfirmedSetting = "finding_dedup_gate_off_confirmed"
)

// FindingDedupConflictError 表示同任务已存在同根因的活 finding。
// ExistingStatus / ExistingNodeState 让调用方（拒绝文案）能区分旧记录是仍有效
// 还是已处于豁免态（防御分支）。
type FindingDedupConflictError struct {
	ExistingFindingID int64
	TaskID            int64
	ExistingStatus    string
	ExistingNodeState string
}

func (e *FindingDedupConflictError) Error() string {
	return fmt.Sprintf("%s: 本任务已存在同根因漏洞 finding_id=%d", FindingDedupRejectCode, e.ExistingFindingID)
}

func (e *FindingDedupConflictError) Unwrap() error { return ErrFindingDuplicateRootCause }

// findActiveFindingByRootCauseTx 在任务锁内按 (task_id, root_cause_key) 取已有的
// 活行。死亡态口径照抄 ListDedupCandidates：duplicate / ignored / false_positive
// 以及节点验证态 dismissed 不拦（复核后判死、重打一次的合法路径；dismissed 是
// 终局裁决——节点 state='dismissed' 而 findings.status 保持 pending 是常态）。
// 必须用 NOT EXISTS 而非 INNER JOIN/NOT IN：AddFinding 形态的 node_id 可为 NULL，
// 等值比较对 NULL 为 NULL，NOT EXISTS 才能让这些行照常被当作活行。
// taskID<=0 或空 key 不参与查重（空键是自由文本归因不可靠的合法状态，不得互相拦）。
func (d *DB) findActiveFindingByRootCauseTx(ctx context.Context, tx *sql.Tx, taskID int64, key string) (id int64, status, nodeState string, found bool, err error) {
	if taskID <= 0 || key == "" {
		return 0, "", "", false, nil
	}
	err = tx.QueryRowContext(ctx, `
SELECT f.id, COALESCE(f.status, ''), COALESCE(n.state, '')
FROM findings f
LEFT JOIN exploration_nodes n
  ON n.id = f.node_id AND n.kind = 'finding'
WHERE f.task_id = $1
  AND f.root_cause_key = $2
  AND f.parent_finding_id IS NULL
  AND f.status NOT IN ('duplicate', 'ignored', 'false_positive', 'dismissed')
  AND NOT EXISTS (SELECT 1 FROM exploration_nodes n2
                  WHERE n2.id = f.node_id AND n2.kind = 'finding' AND n2.state = 'dismissed')
ORDER BY f.created_at, f.id
LIMIT 1`, taskID, key).Scan(&id, &status, &nodeState)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", false, nil
	}
	if err != nil {
		return 0, "", "", false, fmt.Errorf("查询同根因活 finding 失败: %w", err)
	}
	return id, status, nodeState, true, nil
}

// findingDedupGateDisabledTx 判定去重闸是否被 operator 显式关闭并确认。
func findingDedupGateDisabledTx(tx *sql.Tx) (bool, error) {
	var gate, confirmed string
	err := tx.QueryRow(`SELECT
  COALESCE((SELECT value FROM settings WHERE key=$1), ''),
  COALESCE((SELECT value FROM settings WHERE key=$2), '')`,
		FindingDedupGateSetting, FindingDedupGateOffConfirmedSetting).Scan(&gate, &confirmed)
	if err != nil {
		return false, fmt.Errorf("读取去重闸开关失败: %w", err)
	}
	return strings.EqualFold(strings.TrimSpace(gate), "off") &&
		strings.TrimSpace(confirmed) == "1", nil
}

// AffectedLocation 是父 finding 的 affected_locations[] 一项：同一根因出现过的
// 位置（含父自己——首个位置是父自己，合并后组里每个成员都有出处）。
type AffectedLocation struct {
	Endpoint  string `json:"endpoint"`          // 证据里的首条 URL（可空；自由文本归因不可靠时不硬造）
	Param     string `json:"param,omitempty"`   // 本仓 findings 无参数字段，恒空（卡面字段 N/A 留档）
	TaskID    *int64 `json:"task_id,omitempty"` // 来源任务：父自己=首次发现任务，子=各自任务（跨任务合并的来源标注）
	FindingID int64  `json:"finding_id"`
	FirstSeen string `json:"first_seen"` // RFC3339；取库里 created_at（权威），调用方传的不采纳
}

// mergeRow 是合并守卫要读的行切片。
type mergeRow struct {
	id             int64
	status         string
	parentID       int64
	rootCauseKey   string
	severity       string
	taskID         *int64
	createdAt      time.Time
	affectedLocRaw []byte
}

func scanMergeRow(scanner interface{ Scan(...any) error }) (mergeRow, error) {
	var r mergeRow
	if err := scanner.Scan(&r.id, &r.status, &r.parentID, &r.rootCauseKey,
		&r.severity, &r.taskID, &r.createdAt, &r.affectedLocRaw); err != nil {
		return mergeRow{}, err
	}
	return r, nil
}

const mergeSelectCols = `id, status, COALESCE(parent_finding_id, 0), COALESCE(root_cause_key, ''),
 severity, task_id, created_at, COALESCE(affected_locations, '[]'::jsonb)`

// MergeFindingIntoParent 把子 finding 并入父 finding（操作者显式调用，无自动路径）。
//
// 一个事务：SELECT FOR UPDATE 锁两行 → 全守卫过 → 子置 duplicate（复用
// SetFindingStatusTx，处置状态变更推送照发）+ parent_finding_id → 父的
// affected_locations 追加子位置（按 finding_id 去重；首次合并先补父自己的位置，
// 与卡面「3 条上报合并后 affected_locations 长度 3」验收对齐）→ merge_count+1 →
// 提交 → 审计落链（finding_merged，override 事实在 payload）。审计在提交后落
// （合并是既成事实）；审计失败返回明确错误提示人工核查，不回滚合并。
//
// endpointChild/endpointParent 由调用方从各自证据抽取（db 层不依赖 evidence 包，
// 依赖方向反了）；可为空——空 endpoint 的位置行仍记 finding_id/first_seen 出处。
func (d *DB) MergeFindingIntoParent(ctx context.Context, childID, parentID int64,
	operator, endpointChild, endpointParent string, allowSeverityConflict bool) (
	locations []AffectedLocation, mergeCount int, err error) {
	if err := d.EnsureFindingDedupSchema(); err != nil {
		return nil, 0, err
	}
	if childID <= 0 || parentID <= 0 {
		return nil, 0, fmt.Errorf("%w: child=%d parent=%d", ErrDedupSelfMerge, childID, parentID)
	}
	if childID == parentID {
		return nil, 0, ErrDedupSelfMerge
	}
	if operator = trimOr(operator, "operator"); operator == "" {
		operator = "operator"
	}

	tx, err := d.Begin()
	if err != nil {
		return nil, 0, fmt.Errorf("开启合并事务失败: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// C-P2-9：单条 SELECT ... WHERE id IN ($1,$2) ORDER BY id FOR UPDATE 固定锁序，
	// 互逆合并（A→B 与 B→A 并发）不会因相反加锁顺序死锁；取回后再分派 child/parent。
	rows, err := tx.Query(`SELECT `+mergeSelectCols+` FROM findings
 WHERE id IN ($1, $2) ORDER BY id FOR UPDATE`, childID, parentID)
	if err != nil {
		return nil, 0, fmt.Errorf("锁定合并双方 finding 失败: %w", err)
	}
	var locked []mergeRow
	for rows.Next() {
		r, err := scanMergeRow(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		locked = append(locked, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, fmt.Errorf("读取合并双方 finding 失败: %w", err)
	}
	rows.Close()
	var child, parent mergeRow
	var hasChild, hasParent bool
	for _, r := range locked {
		switch r.id {
		case childID:
			child, hasChild = r, true
		case parentID:
			parent, hasParent = r, true
		}
	}
	if !hasChild {
		return nil, 0, fmt.Errorf("子 finding %d 不存在: %w", childID, sql.ErrNoRows)
	}
	if !hasParent {
		return nil, 0, fmt.Errorf("父 finding %d 不存在: %w", parentID, sql.ErrNoRows)
	}
	if err := dedupGuard(child, parent, allowSeverityConflict); err != nil {
		return nil, 0, err
	}

	// 子：处置状态置 duplicate（状态变更推送/审计边复用现有原语）+ 指回父。
	if _, _, _, _, err := SetFindingStatusTx(ctx, tx, childID, FindingDuplicate); err != nil {
		return nil, 0, fmt.Errorf("子 finding 置 duplicate 失败: %w", err)
	}
	if _, err := tx.Exec(`UPDATE findings SET parent_finding_id=$1 WHERE id=$2`, parentID, childID); err != nil {
		return nil, 0, fmt.Errorf("写 parent_finding_id 失败: %w", err)
	}

	// 父：affected_locations 追加（按 finding_id 去重）+ merge_count+1。
	locs := []AffectedLocation{}
	if len(parent.affectedLocRaw) > 0 {
		if err := json.Unmarshal(parent.affectedLocRaw, &locs); err != nil {
			return nil, 0, fmt.Errorf("解析父 affected_locations 失败: %w", err)
		}
	}
	if len(locs) == 0 {
		// 首次合并：先补父自己的位置（组的第一个出处是父自己）。
		locs = append(locs, newLocation(parentID, endpointParent, parent.taskID, parent.createdAt))
	}
	if !locationExists(locs, childID) {
		locs = append(locs, newLocation(childID, endpointChild, child.taskID, child.createdAt))
	}
	raw, err := json.Marshal(locs)
	if err != nil {
		return nil, 0, fmt.Errorf("序列化 affected_locations 失败: %w", err)
	}
	if _, err := tx.Exec(`UPDATE findings SET affected_locations=$1, merge_count=merge_count+1 WHERE id=$2`,
		string(raw), parentID); err != nil {
		return nil, 0, fmt.Errorf("更新父 affected_locations 失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("提交合并事务失败: %w", err)
	}

	override := severityConflicts(parent, child)
	// 审计落链（池连接，与 E-06 同款）：合并是高后果写，谁合的、有没有 override 必须留痕。
	payload, err := json.Marshal(map[string]any{
		"child_id":                   childID,
		"parent_id":                  parentID,
		"root_cause_key":             child.rootCauseKey,
		"severity_conflict_override": override,
	})
	if err != nil {
		return locs, len(locs) - 1, fmt.Errorf("合并已提交但审计 payload 序列化失败（需人工核查）: %w", err)
	}
	if _, err := d.AppendAuditEvent(AuditEvent{
		Actor:    operator,
		ToolName: "finding_merge",
		Action:   "finding_merged",
		Reason:   fmt.Sprintf("root_cause_key=%s override=%v", child.rootCauseKey, override),
		Payload:  payload,
		Source:   "server",
	}); err != nil {
		return locs, len(locs) - 1, fmt.Errorf("合并已提交但审计落链失败（需人工核查审计链）: %w", err)
	}
	return locs, len(locs) - 1, nil
}

// dedupGuard 合并守卫：全过才许并。顺序即报错优先级（身份类 → 键类 → 状态类 → 语义类）。
func dedupGuard(child, parent mergeRow, allowSeverityConflict bool) error {
	if child.rootCauseKey == "" || parent.rootCauseKey == "" {
		return ErrDedupEmptyKey
	}
	if child.rootCauseKey != parent.rootCauseKey {
		return fmt.Errorf("%w: %s ≠ %s", ErrDedupKeyMismatch, child.rootCauseKey, parent.rootCauseKey)
	}
	if child.parentID != 0 || child.status == FindingDuplicate {
		return fmt.Errorf("%w: finding %d", ErrDedupAlreadyMerged, child.id)
	}
	if parent.parentID != 0 || parent.status == FindingDuplicate {
		return fmt.Errorf("%w: finding %d", ErrDedupParentIsChild, parent.id)
	}
	if severityConflicts(parent, child) && !allowSeverityConflict {
		return fmt.Errorf("%w: %s ≠ %s（确认同根因可带显式 override 重试，将留审计）",
			ErrDedupSeverityConflict, parent.severity, child.severity)
	}
	return nil
}

// severityConflicts 双方 severity 都非空且不同才算冲突——缺评级不算冲突（评级是
// 系统按证据裁决的，未评级 ≠ 异议）。
func severityConflicts(parent, child mergeRow) bool {
	return parent.severity != "" && child.severity != "" && parent.severity != child.severity
}

func newLocation(findingID int64, endpoint string, taskID *int64, createdAt time.Time) AffectedLocation {
	return AffectedLocation{
		Endpoint:  endpoint,
		TaskID:    taskID,
		FindingID: findingID,
		FirstSeen: createdAt.Format(time.RFC3339),
	}
}

func locationExists(locs []AffectedLocation, findingID int64) bool {
	for _, l := range locs {
		if l.FindingID == findingID {
			return true
		}
	}
	return false
}

// DedupCandidateMember 是候选组里一条 finding 的投影。
type DedupCandidateMember struct {
	FindingID int64  `json:"finding_id"`
	Name      string `json:"name"`
	VulnClass string `json:"vulnclass"`
	Severity  string `json:"severity"`
	Status    string `json:"status"`
	TaskID    *int64 `json:"task_id,omitempty"`
	CreatedAt string `json:"created_at"`
}

// DedupCandidateGroup 是一组「疑似同根因」候选：同 root_cause_key 的未合并行
// ≥2 条。SeverityConflict/CrossTask 是给人工的裁决提示（冲突组合并需显式 override）。
type DedupCandidateGroup struct {
	RootCauseKey     string                 `json:"root_cause_key"`
	Count            int                    `json:"count"`
	SeverityConflict bool                   `json:"severity_conflict"`
	CrossTask        bool                   `json:"cross_task"`
	Members          []DedupCandidateMember `json:"members"`
}

// ListDedupCandidates 列出待人工裁决的同根因组：未合并（无父且非 duplicate）、
// 有标记、非死状态（ignored/false_positive 不参与——已裁决死亡的记录折叠无意义）
// 且同 key ≥2 条。taskID>0 时**选中组**（组内含该任务 ≥1 条）但成员仍全局展示
// ——人工裁决恰恰需要看到跨任务全貌（成员各自带 task_id 来源标注）。按组大小
// 降序，limit 兜底 ≤100。
func (d *DB) ListDedupCandidates(ctx context.Context, taskID int64, limit int) ([]DedupCandidateGroup, error) {
	if err := d.EnsureFindingDedupSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	rows, err := d.QueryContext(ctx, `
SELECT root_cause_key, count(*) AS n,
       count(DISTINCT NULLIF(severity, '')) AS sev_k,
       count(DISTINCT task_id) AS task_k,
       json_agg(json_build_object(
           'finding_id', id,
           'name', COALESCE(NULLIF(name, ''), vulnclass),
           'vulnclass', vulnclass,
           'severity', severity,
           'status', status,
           'task_id', task_id,
           'created_at', created_at) ORDER BY created_at) AS members
FROM findings
WHERE COALESCE(root_cause_key, '') <> ''
  AND parent_finding_id IS NULL
  AND status NOT IN ('duplicate', 'ignored', 'false_positive', 'dismissed')
  AND NOT EXISTS (SELECT 1 FROM exploration_nodes n
                  WHERE n.id = findings.node_id AND n.kind = 'finding' AND n.state = 'dismissed')
GROUP BY root_cause_key
HAVING count(*) >= 2 AND ($1 = 0 OR count(*) FILTER (WHERE task_id = $1) >= 1)
ORDER BY n DESC, root_cause_key
LIMIT $2`, taskID, limit)
	if err != nil {
		return nil, fmt.Errorf("查询去重候选失败: %w", err)
	}
	defer rows.Close()
	var out []DedupCandidateGroup
	for rows.Next() {
		var (
			g     DedupCandidateGroup
			mRaw  []byte
			sevK  int
			taskK int
		)
		if err := rows.Scan(&g.RootCauseKey, &g.Count, &sevK, &taskK, &mRaw); err != nil {
			return nil, fmt.Errorf("读去重候选行失败: %w", err)
		}
		g.SeverityConflict = sevK > 1
		g.CrossTask = taskK > 1
		if len(mRaw) > 0 {
			if err := json.Unmarshal(mRaw, &g.Members); err != nil {
				return nil, fmt.Errorf("解析候选组成员失败: %w", err)
			}
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// FindingMergeView 是一条 finding 的合并视图：父视角给出子清单与合并账本；
// 子视角给出父指针。人工合并后的持久读面（不挤 Finding DTO，零列表查询变更）。
type FindingMergeView struct {
	FindingID         int64                  `json:"finding_id"`
	IsDuplicate       bool                   `json:"is_duplicate"`
	ParentFindingID   int64                  `json:"parent_finding_id,omitempty"`
	MergeCount        int                    `json:"merge_count"`
	AffectedLocations []AffectedLocation     `json:"affected_locations"`
	Children          []DedupCandidateMember `json:"children,omitempty"`
}

// GetFindingMergeView 读合并视图（父或子都可用：子返回 is_duplicate+parent 指针）。
func (d *DB) GetFindingMergeView(ctx context.Context, findingID int64) (*FindingMergeView, error) {
	if err := d.EnsureFindingDedupSchema(); err != nil {
		return nil, err
	}
	var (
		v      FindingMergeView
		status string
		raw    []byte
	)
	err := d.QueryRowContext(ctx, `SELECT id, status, COALESCE(parent_finding_id, 0),
 merge_count, COALESCE(affected_locations, '[]'::jsonb) FROM findings WHERE id=$1`, findingID).
		Scan(&v.FindingID, &status, &v.ParentFindingID, &v.MergeCount, &raw)
	if err != nil {
		return nil, fmt.Errorf("读 finding %d 合并视图失败: %w", findingID, err)
	}
	v.IsDuplicate = status == FindingDuplicate || v.ParentFindingID != 0
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &v.AffectedLocations); err != nil {
			return nil, fmt.Errorf("解析 affected_locations 失败: %w", err)
		}
	}
	if !v.IsDuplicate {
		children, err := d.listMergeChildren(ctx, findingID)
		if err != nil {
			return nil, err
		}
		v.Children = children
	}
	return &v, nil
}

func (d *DB) listMergeChildren(ctx context.Context, parentID int64) ([]DedupCandidateMember, error) {
	rows, err := d.QueryContext(ctx, `
SELECT id, COALESCE(NULLIF(name, ''), vulnclass), vulnclass, severity, status, task_id, created_at
FROM findings WHERE parent_finding_id=$1 ORDER BY created_at`, parentID)
	if err != nil {
		return nil, fmt.Errorf("查询合并子记录失败: %w", err)
	}
	defer rows.Close()
	var out []DedupCandidateMember
	for rows.Next() {
		var m DedupCandidateMember
		if err := rows.Scan(&m.FindingID, &m.Name, &m.VulnClass, &m.Severity, &m.Status, &m.TaskID, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("读合并子记录行失败: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// trimOr 空白身份回退默认值。
func trimOr(s, fallback string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	if s == "" {
		return fallback
	}
	return s
}
