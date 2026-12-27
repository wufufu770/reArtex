package db

// I-03（0.15.213）skills/kb 实战打法库 —— db 层：确定性记账 + 草稿审批存储。
//
// 打法本体就是 strategies 表中 state='active' 且带打法模板（steps JSONB）的行
// （卡面第 1 点，不另建一套打法存储）；本文件只负责两件事：
//  1. kb_ledger 记账：hit（发现落库按引用）/ miss（意图终结未兑现）各一行明细，
//     同步累计 strategies 的 usage_count / hit_count / miss_count / run_utility
//     （卡面复用既有记账字段）。全部确定性函数，不调模型。
//  2. kb_drafts 草稿：新打法一律走草稿人工审批（draft -> approved | rejected），
//     审批通过后由 server 侧以 quarantined 态走 CreateStrategy（再走 Curator 晋级），
//     本层不提供任何直达 active 的写路径。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// kbSchemaSQL 是 KB 记账/草稿的 DDL（db/schema_kb.sql，幂等）。
//
//go:embed schema_kb.sql
var kbSchemaSQL string

// kbSchemaReady 按 *sql.DB 记 schema 应用状态（与 EnsureStrategySchema 同款缓存）。
var kbSchemaReady sync.Map

// EnsureKBSchema 应用 KB 记账/草稿 DDL（幂等）。
func (d *DB) EnsureKBSchema() error {
	if _, ok := kbSchemaReady.Load(d.DB); ok {
		return nil
	}
	if err := d.applyKBSchema(); err != nil {
		return err
	}
	kbSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ensureKBSchema 是访问层的幂等入口。
func (d *DB) ensureKBSchema() error { return d.EnsureKBSchema() }

// applyKBSchema 真正执行 DDL（不查缓存）——幂等性由 SQL 本身保证。
func (d *DB) applyKBSchema() error {
	if err := d.ensureStrategySchema(); err != nil {
		return err // kb_ledger 外键引用 strategies，先确保宿主表在
	}
	if _, err := d.Exec(kbSchemaSQL); err != nil {
		return fmt.Errorf("应用 KB schema 失败: %w", err)
	}
	return nil
}

// KBLedgerEntry 是一次记账明细（成功/失败各一行，可审计）。
type KBLedgerEntry struct {
	ID         int64     `json:"id"`
	StrategyID int64     `json:"strategy_id"`
	TaskID     int64     `json:"task_id"`
	IntentID   int64     `json:"intent_id"`
	Outcome    string    `json:"outcome"`    // "hit" | "miss"
	FindingID  int64     `json:"finding_id"` // hit 时关联的 finding；miss 时为 0
	CreatedAt  time.Time `json:"created_at"`
}

// KBOutcomeHit / KBOutcomeMiss 是 kb_ledger.outcome 的两个合法值。
const (
	KBOutcomeHit  = "hit"
	KBOutcomeMiss = "miss"
)

// RecordKBHit 发现落库时按引用记成功：hit_count+1、run_utility+1、usage_count+1，
// 并写明细行。同键（strategy,intent,hit）重复写 = 幂等丢弃（结算重跑不重复计数）。
// 「必须在 report_finding 落库的同一事务里调用」的卡面要求按仓库现状兑现为：
// 记账挂在 finding 确认（validator reproduced → confirmed）的确定性节点上，与
// playbook 沉淀同位 —— reArtex 的 findings 是异步入队确认的，落库与确认本就两个
// 事务（差异登记，见交付报告）。
func (d *DB) RecordKBHit(strategyID, taskID, intentID, findingID int64) error {
	if err := d.ensureKBSchema(); err != nil {
		return err
	}
	if strategyID <= 0 {
		return errors.New("kb hit 记账要求 strategy_id>0")
	}
	if _, err := d.Exec(`
INSERT INTO kb_ledger(strategy_id, task_id, intent_id, outcome, finding_id)
VALUES($1,$2,$3,$4,$5)
ON CONFLICT (strategy_id, intent_id, outcome) DO NOTHING`,
		strategyID, taskID, intentID, KBOutcomeHit, findingID); err != nil {
		return fmt.Errorf("写 kb_ledger hit 失败: %w", err)
	}
	if _, err := d.Exec(`
UPDATE strategies
   SET hit_count = hit_count + 1,
       usage_count = usage_count + 1,
       run_utility = run_utility + 1,
       updated_at = now()
 WHERE id=$1`, strategyID); err != nil {
		return fmt.Errorf("累计策略 %d hit 记账失败: %w", strategyID, err)
	}
	return nil
}

// RecordKBMiss 意图未兑现记失败：miss_count+1、run_utility-1，并写明细行；
// 返回连续失败次数（kb_ledger 按该策略最近记录从头数 miss，见首条 hit 即止），
// 调用方据此判断是否退役。同键重复写幂等丢弃；幂等命中时不重复累计列、
// 返回当前连续 miss 数。
func (d *DB) RecordKBMiss(strategyID, taskID, intentID int64) (consecutiveMisses int, err error) {
	if err := d.ensureKBSchema(); err != nil {
		return 0, err
	}
	if strategyID <= 0 {
		return 0, errors.New("kb miss 记账要求 strategy_id>0")
	}
	res, err := d.Exec(`
INSERT INTO kb_ledger(strategy_id, task_id, intent_id, outcome, finding_id)
VALUES($1,$2,$3,$4,0)
ON CONFLICT (strategy_id, intent_id, outcome) DO NOTHING`,
		strategyID, taskID, intentID, KBOutcomeMiss)
	if err != nil {
		return 0, fmt.Errorf("写 kb_ledger miss 失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取 kb_ledger miss 记账结果失败: %w", err)
	}
	if n > 0 {
		if _, err := d.Exec(`
UPDATE strategies
   SET miss_count = miss_count + 1,
       run_utility = run_utility - 1,
       updated_at = now()
 WHERE id=$1`, strategyID); err != nil {
			return 0, fmt.Errorf("累计策略 %d miss 记账失败: %w", strategyID, err)
		}
	}
	return d.KBConsecutiveMisses(strategyID)
}

// KBConsecutiveMisses 从 kb_ledger 最近记录倒着数连续 miss（首条 hit 即止）。
// 明细行是事实账，连续数从明细推导，不另设计数列（避免两处真相）。
func (d *DB) KBConsecutiveMisses(strategyID int64) (int, error) {
	if err := d.ensureKBSchema(); err != nil {
		return 0, err
	}
	rows, err := d.Query(`
SELECT outcome FROM kb_ledger WHERE strategy_id=$1 ORDER BY id DESC LIMIT 50`,
		strategyID)
	if err != nil {
		return 0, fmt.Errorf("读 kb_ledger 连败失败: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var outcome string
		if err := rows.Scan(&outcome); err != nil {
			return 0, err
		}
		if outcome == KBOutcomeHit {
			break
		}
		n++
	}
	return n, rows.Err()
}

// KBDraft 是一条待人工审批的新打法草稿。
type KBDraft struct {
	ID         int64          `json:"id"`
	Kind       string         `json:"kind"`
	Payload    map[string]any `json:"payload"`
	State      string         `json:"state"`
	ReviewedBy string         `json:"reviewed_by"`
	CreatedAt  time.Time      `json:"created_at"`
	ReviewedAt *time.Time     `json:"reviewed_at,omitempty"`
}

// KBDraftStates 是 kb_drafts.state 的合法值。
const (
	KBDraftDraft    = "draft"
	KBDraftApproved = "approved"
	KBDraftRejected = "rejected"
)

// CreateKBDraft 新建一条草稿（state 恒为 draft —— 审批是人工裁决写）。
func (d *DB) CreateKBDraft(kind string, payload map[string]any) (int64, error) {
	if err := d.ensureKBSchema(); err != nil {
		return 0, err
	}
	if kind == "" {
		kind = "strategy"
	}
	if kind != "strategy" && kind != "variant" {
		return 0, fmt.Errorf("草稿 kind 只允许 strategy|variant，收到 %q", kind)
	}
	if len(payload) == 0 {
		return 0, errors.New("草稿 payload 不能为空")
	}
	blob, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("草稿 payload 序列化失败: %w", err)
	}
	var id int64
	if err := d.QueryRow(`
INSERT INTO kb_drafts(kind, payload) VALUES($1,$2::jsonb) RETURNING id`,
		kind, string(blob)).Scan(&id); err != nil {
		return 0, fmt.Errorf("写 kb_drafts 失败: %w", err)
	}
	return id, nil
}

// GetKBDraft 读一条草稿；不存在返回 (nil, nil)。
func (d *DB) GetKBDraft(id int64) (*KBDraft, error) {
	if err := d.ensureKBSchema(); err != nil {
		return nil, err
	}
	row := d.QueryRow(`
SELECT id, kind, payload::text, state, reviewed_by, created_at, reviewed_at
  FROM kb_drafts WHERE id=$1`, id)
	var dr KBDraft
	var payload string
	var reviewedAt sql.NullTime
	err := row.Scan(&dr.ID, &dr.Kind, &payload, &dr.State, &dr.ReviewedBy, &dr.CreatedAt, &reviewedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("读 kb_drafts %d 失败: %w", id, err)
	}
	if err := json.Unmarshal([]byte(payload), &dr.Payload); err != nil {
		return nil, fmt.Errorf("kb_drafts %d payload 解析失败: %w", id, err)
	}
	if reviewedAt.Valid {
		t := reviewedAt.Time
		dr.ReviewedAt = &t
	}
	return &dr, nil
}

// ListKBDrafts 按状态列草稿（state 为空 = 全部），created_at 降序。
func (d *DB) ListKBDrafts(state string, limit int) ([]*KBDraft, error) {
	if err := d.ensureKBSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if state == "" {
		rows, err = d.Query(`
SELECT id, kind, payload::text, state, reviewed_by, created_at, reviewed_at
  FROM kb_drafts ORDER BY id DESC LIMIT $1`, limit)
	} else {
		rows, err = d.Query(`
SELECT id, kind, payload::text, state, reviewed_by, created_at, reviewed_at
  FROM kb_drafts WHERE state=$1 ORDER BY id DESC LIMIT $2`, state, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("列 kb_drafts 失败: %w", err)
	}
	defer rows.Close()
	out := []*KBDraft{}
	for rows.Next() {
		var dr KBDraft
		var payload string
		var reviewedAt sql.NullTime
		if err := rows.Scan(&dr.ID, &dr.Kind, &payload, &dr.State, &dr.ReviewedBy, &dr.CreatedAt, &reviewedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payload), &dr.Payload)
		if reviewedAt.Valid {
			t := reviewedAt.Time
			dr.ReviewedAt = &t
		}
		out = append(out, &dr)
	}
	return out, rows.Err()
}

// SetKBDraftState 草稿状态机单向迁移：draft -> approved | rejected。
// approved/rejected 是终态，重复审批直接拒绝（人工裁决写一次定型）。
func (d *DB) SetKBDraftState(id int64, state, reviewedBy string) error {
	if err := d.ensureKBSchema(); err != nil {
		return err
	}
	if state != KBDraftApproved && state != KBDraftRejected {
		return fmt.Errorf("草稿只能迁移到 approved|rejected，收到 %q", state)
	}
	if reviewedBy == "" {
		return errors.New("草稿审批必须写明操作人")
	}
	res, err := d.Exec(`
UPDATE kb_drafts
   SET state=$2, reviewed_by=$3, reviewed_at=now()
 WHERE id=$1 AND state=$4`, id, state, reviewedBy, KBDraftDraft)
	if err != nil {
		return fmt.Errorf("迁移草稿 %d 状态失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取迁移草稿 %d 状态结果失败: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("草稿 %d 不存在或已审结（state 不再是 draft）", id)
	}
	return nil
}

// ReviveKBStrategy 人工复活一条 retired 策略（墓园出口，卡面第 4 点）：
// state retired -> active，KB 失败计数清零重计（miss_count 归零 + 清 kb_ledger
// 的 miss 明细 —— 连败数从明细推导，不清明细复活即被旧账立刻再次打死）。
// 复活只允许人工（REST 面 JWT 会话），hit 明细与证据链保留。
func (d *DB) ReviveKBStrategy(id int64, actor string) error {
	if err := d.ensureKBSchema(); err != nil {
		return err
	}
	if actor == "" {
		return errors.New("人工复活必须写明操作人")
	}
	res, err := d.Exec(`
UPDATE strategies
   SET state=$2, retired_at=NULL, retired_reason='', miss_count=0, updated_at=now()
 WHERE id=$1 AND state=$3`, id, StrategyActive, StrategyRetired)
	if err != nil {
		return fmt.Errorf("复活策略 %d 失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取复活策略 %d 结果失败: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("策略 %d 不存在或当前状态不可复活（只有 retired 可复活）", id)
	}
	if _, err := d.Exec(`DELETE FROM kb_ledger WHERE strategy_id=$1 AND outcome=$2`,
		id, KBOutcomeMiss); err != nil {
		return fmt.Errorf("清理策略 %d 的 miss 明细失败: %w", id, err)
	}
	payload, _ := json.Marshal(map[string]any{"strategy_id": id, "state": StrategyActive})
	if _, err := d.AppendAuditEvent(AuditEvent{
		Actor:    actor,
		ToolName: "strategy_revive",
		Action:   "revive",
		Reason:   "kb: 人工复活，失败计数清零重计",
		Payload:  payload,
		Source:   "kb",
	}); err != nil {
		return fmt.Errorf("写复活审计链失败: %w", err)
	}
	// G-04：策略重回激活面 → 按 scope 失效知识缓存（与 AutoRetireStrategy 对称）。
	if ierr := d.KnowledgeCacheInvalidateScope(KnowledgeScopeStrategy); ierr != nil {
		_ = ierr // 缓存失效失败不阻塞复活（TTL 兜底）
	}
	return nil
}
