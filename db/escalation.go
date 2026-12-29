package db

// 升级提议 + 会话单循环硬锁（0.15.44，#12 single_loop 裁决落地）。
//
// 语义（方案 A/C-T1 的本仓落法——SoD：LLM 只提议，确定性代码裁决）：
//   - conversations.single_loop = 'on' ⇒ 该会话的工具面确定性剥离 spawn_task
//     （server/assembly.go ToolResolve）——agent 物理不可建任务；
//   - 替代出口 propose_task_escalation：LLM 只能写一张「升级提议」
//     （task_escalation_proposals，pending），**不执行**；
//   - 人工在任务页批准 → 后端用提议 payload 确定性建任务（spawnTaskCore）。
//
// 既有设计不破坏：未开启 single_loop 的会话 spawn_task 照旧（recon 派任务
// 是本仓设计能力）；锁是会话粒度 opt-in。

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
	"sync"
	"time"
)

// EscalationProposalTTL 是待审升级提议的默认有效期：24 小时（G5-A）。
// 取舍：删除审批默认 15 分钟，但对「等人工批准建任务」的升级提议太短——
// 人工可能隔夜处理；而提议重提成本很低、一天前的上下文已陈旧，24 小时是
// 「给人工足够窗口」与「不让陈旧提议长期淹没审批队列」的折中。
// 过期只触发超时通知，不禁止裁决（提议仍为 pending，人工仍可批准/驳回）。
const EscalationProposalTTL = 24 * time.Hour

//go:embed schema_selfloop.sql
var selfLoopSchemaSQL string

// selfLoopSchemaReady 记录某个连接已应用过本 DDL。
var selfLoopSchemaReady sync.Map

// EnsureSelfLoopSchema 应用单循环/升级提议 DDL（幂等）。
func (d *DB) EnsureSelfLoopSchema() error {
	if _, ok := selfLoopSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(selfLoopSchemaSQL); err != nil {
		return fmt.Errorf("应用单循环 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	selfLoopSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ConversationSingleLoop 读会话单循环硬锁。查不到/非法一律回落 off
// （读侧不收紧不放宽——engagement 同款纪律）。
func (d *DB) ConversationSingleLoop(convID int64) bool {
	if d == nil {
		return false
	}
	_ = d.EnsureSelfLoopSchema()
	var v string
	if err := d.QueryRow(`SELECT single_loop FROM conversations WHERE id=$1`, convID).Scan(&v); err != nil {
		return false
	}
	return v == "on"
}

// SetConversationSingleLoop 置/清会话单循环硬锁。
func (d *DB) SetConversationSingleLoop(convID int64, on bool) error {
	if err := d.EnsureSelfLoopSchema(); err != nil {
		return err
	}
	v := "off"
	if on {
		v = "on"
	}
	tag, err := d.Exec(`UPDATE conversations SET single_loop=$2 WHERE id=$1`, convID, v)
	if err != nil {
		return err
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查会话单循环更新影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("会话不存在")
	}
	return nil
}

// TaskEscalationProposal 是一张升级提议（LLM 只写不执行；人工批准才建任务）。
type TaskEscalationProposal struct {
	ID         int64          `json:"id"`
	SessionID  int64          `json:"session_id,omitempty"` // 发起会话（chat 提议时回填）
	AgentKey   string         `json:"agent_key"`
	TaskRef    string         `json:"task_ref,omitempty"` // 提议挂靠的任务（可选）
	Title      string         `json:"title"`
	Goal       string         `json:"goal"`
	Rationale  string         `json:"rationale,omitempty"`
	Payload    []byte         `json:"-"` // 原始 spawn 参数 JSON（批准时确定性重放）
	Status     string         `json:"status"`
	ProposedBy string         `json:"proposed_by,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	DecidedAt  sql.NullTime   `json:"decided_at,omitempty"`
	TaskID     sql.NullString `json:"task_id,omitempty"` // 批准后落成的任务号
	// G5-A（0.18.78）：有效期与超时通知标记。用指针（而非 sql.NullTime）避免
	// JSON 序列化成 {Time,Valid} 污染 API；NULL ⇒ nil（存量行不参与过期）。
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	ExpiredNotifiedAt *time.Time `json:"expired_notified_at,omitempty"`
}

// nullTimePtr 把 sql.NullTime 折成 *time.Time（NULL ⇒ nil）。
func nullTimePtr(nt sql.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time
	return &t
}

// CreateTaskEscalationProposal 写一张待审提议（payload = 原始 spawn 参数 JSON）。
func (d *DB) CreateTaskEscalationProposal(sessionID int64, agentKey, taskRef, title, goal, rationale, proposedBy string, payload []byte) (int64, error) {
	if err := d.EnsureSelfLoopSchema(); err != nil {
		return 0, err
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return 0, fmt.Errorf("提议标题不能为空")
	}
	if strings.TrimSpace(goal) == "" {
		return 0, fmt.Errorf("提议目标不能为空")
	}
	var id int64
	err := d.QueryRow(`
INSERT INTO task_escalation_proposals (session_id, agent_key, task_ref, title, goal, rationale, payload, status, proposed_by, expires_at)
VALUES ($1, $2, NULLIF($3,''), $4, $5, $6, $7, 'pending', $8, now() + make_interval(secs => $9)) RETURNING id`,
		sessionID, agentKey, taskRef, title, goal, rationale, payload, proposedBy, int64(EscalationProposalTTL.Seconds())).Scan(&id)
	return id, err
}

// ListTaskEscalationProposals 列提议（status 空 = 全部；pending|approved|rejected|converted）。
func (d *DB) ListTaskEscalationProposals(status string, limit int) ([]*TaskEscalationProposal, error) {
	if err := d.EnsureSelfLoopSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q := `SELECT id, COALESCE(session_id,0), COALESCE(agent_key,''), COALESCE(task_ref,''),
		title, goal, COALESCE(rationale,''), payload, status, COALESCE(proposed_by,''),
		created_at, decided_at, task_id, expires_at, expired_notified_at
	FROM task_escalation_proposals`
	args := []any{limit}
	if s := strings.TrimSpace(status); s != "" {
		q += ` WHERE status=$2`
		args = append(args, s)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT $1`
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TaskEscalationProposal{}
	for rows.Next() {
		p := &TaskEscalationProposal{}
		var expiresAt, expiredNotifiedAt sql.NullTime
		if err := rows.Scan(&p.ID, &p.SessionID, &p.AgentKey, &p.TaskRef, &p.Title, &p.Goal,
			&p.Rationale, &p.Payload, &p.Status, &p.ProposedBy,
			&p.CreatedAt, &p.DecidedAt, &p.TaskID,
			&expiresAt, &expiredNotifiedAt); err != nil {
			return nil, err
		}
		p.ExpiresAt = nullTimePtr(expiresAt)
		p.ExpiredNotifiedAt = nullTimePtr(expiredNotifiedAt)
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetTaskEscalationProposal 读一张提议（不存在 ⇒ nil, nil）。
func (d *DB) GetTaskEscalationProposal(id int64) (*TaskEscalationProposal, error) {
	if err := d.EnsureSelfLoopSchema(); err != nil {
		return nil, err
	}
	p := &TaskEscalationProposal{}
	var expiresAt, expiredNotifiedAt sql.NullTime
	err := d.QueryRow(`
SELECT id, COALESCE(session_id,0), COALESCE(agent_key,''), COALESCE(task_ref,''),
	title, goal, COALESCE(rationale,''), payload, status, COALESCE(proposed_by,''),
	created_at, decided_at, task_id, expires_at, expired_notified_at
FROM task_escalation_proposals WHERE id=$1`, id).
		Scan(&p.ID, &p.SessionID, &p.AgentKey, &p.TaskRef, &p.Title, &p.Goal,
			&p.Rationale, &p.Payload, &p.Status, &p.ProposedBy,
			&p.CreatedAt, &p.DecidedAt, &p.TaskID, &expiresAt, &expiredNotifiedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	p.ExpiresAt = nullTimePtr(expiresAt)
	p.ExpiredNotifiedAt = nullTimePtr(expiredNotifiedAt)
	return p, nil
}

// ClaimExpiredEscalationProposals 把「已过期且未通知过」的 pending 提议原子
// 标记 expired_notified_at=now()，返回**本次标记成功**的行（G5-A，0.18.78）。
//
//   - 一条 UPDATE ... WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED) ... RETURNING
//     原子完成判定与标记：条件含 status='pending' AND expires_at IS NOT NULL
//     AND expires_at <= $1 AND expired_notified_at IS NULL；非 pending / 无有效期
//     （存量行）/ 已通知过的一律不碰 ⇒ 重复扫描幂等（第二轮返回空集，不重复通知）；
//   - 只写 expired_notified_at，绝不改 status / decided_at / task_id——过期是
//     「无人裁决超时」的通知，不是裁决（提议仍待审，人工仍可批准/驳回）；
//   - limit 是单轮水位（<=0 表示不限批）：子查询按 expires_at 升序取前 limit 条
//     并 FOR UPDATE SKIP LOCKED（不阻塞并发裁决事务，被锁住的行下一轮再扫）；
//     外层再复判一次条件，保证子查询与更新之间状态变了也不会误标记。
func (d *DB) ClaimExpiredEscalationProposals(ctx context.Context, now time.Time, limit int) ([]*TaskEscalationProposal, error) {
	if err := d.EnsureSelfLoopSchema(); err != nil {
		return nil, err
	}
	const updatePrefix = `UPDATE task_escalation_proposals SET expired_notified_at=now()
	  WHERE id IN (SELECT id FROM task_escalation_proposals
	                WHERE status='pending' AND expires_at IS NOT NULL AND expires_at <= $1 AND expired_notified_at IS NULL`
	const updateSuffix = `)
	    AND status='pending' AND expires_at IS NOT NULL AND expires_at <= $1 AND expired_notified_at IS NULL
	  RETURNING id, COALESCE(session_id,0), COALESCE(agent_key,''), COALESCE(task_ref,''),
		title, goal, COALESCE(rationale,''), payload, status, COALESCE(proposed_by,''),
		created_at, decided_at, task_id, expires_at, expired_notified_at`
	q := updatePrefix
	args := []any{now}
	if limit > 0 {
		q += ` ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED`
		args = append(args, limit)
	} else {
		q += ` ORDER BY expires_at FOR UPDATE SKIP LOCKED`
	}
	q += updateSuffix
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("标记过期升级提议: %w", err)
	}
	defer rows.Close()
	out := []*TaskEscalationProposal{}
	for rows.Next() {
		p := &TaskEscalationProposal{}
		var expiresAt, expiredNotifiedAt sql.NullTime
		if err := rows.Scan(&p.ID, &p.SessionID, &p.AgentKey, &p.TaskRef, &p.Title, &p.Goal,
			&p.Rationale, &p.Payload, &p.Status, &p.ProposedBy,
			&p.CreatedAt, &p.DecidedAt, &p.TaskID,
			&expiresAt, &expiredNotifiedAt); err != nil {
			return nil, fmt.Errorf("扫描过期升级提议行: %w", err)
		}
		p.ExpiresAt = nullTimePtr(expiresAt)
		p.ExpiredNotifiedAt = nullTimePtr(expiredNotifiedAt)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读过期升级提议结果: %w", err)
	}
	return out, nil
}

// DecideTaskEscalationProposal 人工裁决一张提议（CAS：pending → decided 状态；
// 返回是否真的改了——并发/重复裁决不二写）。
func (d *DB) DecideTaskEscalationProposal(id int64, status, taskID string) (bool, error) {
	if err := d.EnsureSelfLoopSchema(); err != nil {
		return false, err
	}
	switch status {
	case "approved", "rejected":
	default:
		return false, fmt.Errorf("裁决状态只允许 approved|rejected")
	}
	tag, err := d.Exec(`
UPDATE task_escalation_proposals
SET status=$2, decided_at=now(), task_id=NULLIF($3,'')
WHERE id=$1 AND status='pending'`, id, status, taskID)
	if err != nil {
		return false, err
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("检查升级提议裁决影响行数: %w", err)
	}
	return n > 0, nil
}
