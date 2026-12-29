package db

// 统一事件 outbox 访问层（v2.1 统一架构优化增补 §0.6，0.15.64，批次 TI-06）。
//
// 分工与纪律：
//   - DDL 在 db/schema_task_intelligence.sql（domain_events /
//     domain_event_consumers 两表），随 EnsureTaskIntelligenceSchema 启动期应用；
//   - 本层只做存储：入队（event_id 唯一 = 生产端幂等；EnqueueEventTx 供生产方
//     与状态写入同事务）、认领（FOR UPDATE SKIP LOCKED，多实例安全；同事务 60s
//     租约与 attempts 记账）、状态迁移、消费幂等台账。重试/退避/dead 判定等
//     **策略在 events.Dispatcher**，不在这里；
//   - 派发语义 at-least-once：崩溃在任意两步之间会重投，幂等靠消费台账 +
//     handler 自身幂等（events 包文档有完整口径）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// 生产方事件类型常量：db 不能反向 import events（events 依赖 db），故在此定义
// 字面值，events 包常量从此处别名，保持事件类型单一真相源。
const (
	EventIntentStateChanged    = "intent.state.changed"
	EventAssetDiscovered       = "asset.discovered"
	EventQuotaReserved         = "quota.reserved"
	EventTaskCreated           = "task.created"
	EventTaskInheritanceLinked = "task.inheritance.linked"
	EventApprovalAskBroadcast  = "approval.ask.broadcast"
	EventExternalChannelWakeup = "external.channel.wakeup"
)

// assetDiscoveredEventID 构成 asset.discovered 的生产端幂等键（P1-16）：
//   - 有 task_id 时按 (类型, 任务, 业务键) 去重：同任务重复 Upsert 幂等，
//     第二个任务发现同一资产则产出带新 task_id 的新事件，不再被 ON CONFLICT
//     DO NOTHING 压掉；
//   - 无 task_id 沿用历史形态，兼容既有 event_id 契约与无归属 Upsert 去重。
//
// 跨任务同一资产因此各自带自己的 task_id 落入 outbox，ON CONFLICT DO NOTHING
// 只压同任务重复入队；消毒门与 audit_events 零改动。
func assetDiscoveredEventID(assetType, key string, taskID int64) string {
	if taskID > 0 {
		return fmt.Sprintf("asset:discovered:%s:%d:%s", assetType, taskID, key)
	}
	return fmt.Sprintf("asset:discovered:%s:%s", assetType, key)
}

// DomainEventRecord 是 domain_events 表的一行（存储投影；§0.6 envelope 与本
// 结构的互转在 events 包：ToRecord / envelope）。
type DomainEventRecord struct {
	ID            int64           `json:"id"`
	EventID       string          `json:"event_id"`
	Type          string          `json:"type"`
	SchemaVersion int             `json:"schema_version"`
	TaskID        int64           `json:"task_id"`
	CompanyID     int64           `json:"company_id"` // envelope.CompanyID 投影（0=无企业维度）
	ExecutionID   string          `json:"execution_id"`
	CorrelationID string          `json:"correlation_id"`
	CausationID   string          `json:"causation_id"`
	ScopeVersion  int64           `json:"scope_version"` // envelope.ScopeVersion 投影（0=未记录）
	Payload       json.RawMessage `json:"payload"`
	Status        string          `json:"status"`
	Attempts      int             `json:"attempts"`
	NextAttemptAt time.Time       `json:"next_attempt_at"`
	LastError     string          `json:"last_error"`
	OccurredAt    time.Time       `json:"occurred_at"`
	CreatedAt     time.Time       `json:"created_at"`
}

// idStringToInt envelope 字符串 → 水位/企业 bigint（空串/非法 = 0）。
func idStringToInt(s string) int64 {
	if s == "" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// enqueueEventTx 在给定事务里写一条事件（status=pending）。所有校验、§0.12
// 消毒、CleanJSONB、event_id 唯一幂等逻辑集中在此，EnqueueEvent 与
// EnqueueEventTx 共用同一份实现，生产方无法绕过消毒门。
func enqueueEventTx(tx *sql.Tx, ev *DomainEventRecord) (id int64, deduped bool, err error) {
	if ev == nil {
		return 0, false, fmt.Errorf("事件记录为空")
	}
	if ev.EventID == "" || ev.Type == "" {
		return 0, false, fmt.Errorf("事件缺 event_id/type")
	}
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage("{}")
	}
	// §0.12 消毒门（TI-12，0.15.70）：存储单点强制，生产方无法绕过。
	// 凭据类键值改写占位符；超限/非 JSON 整体拒绝。
	clean, redacted, err := SanitizeEventPayload(ev.Payload)
	if err != nil {
		return 0, false, fmt.Errorf("事件 %s 消毒拒绝: %w", ev.EventID, err)
	}
	ev.Payload = clean
	_ = redacted // 键路径已记录进 payload 的 _sanitized 标记块（可观测面）
	// JSONB-B2（0.18.130）：脱敏之后再清洗 jsonb 可写性（NUL/孤立代理项/非法 UTF-8），
	// 坏载荷如实报错而不是让整条事件写入失败。
	cleanedPayload, err := CleanJSONB(ev.Payload)
	if err != nil {
		return 0, false, fmt.Errorf("domain event payload 不可写: %w", err)
	}
	if ev.SchemaVersion == 0 {
		ev.SchemaVersion = 1
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now()
	}
	row := tx.QueryRow(`
INSERT INTO domain_events(event_id, type, schema_version, task_id, company_id,
                          execution_id, correlation_id, causation_id, scope_version,
                          payload, occurred_at)
VALUES ($1,$2,$3,NULLIF($4,0),NULLIF($5,0),$6,$7,$8,$9,$10::jsonb,$11)
ON CONFLICT (event_id) DO NOTHING
RETURNING id`,
		ev.EventID, ev.Type, ev.SchemaVersion, ev.TaskID, ev.CompanyID,
		ev.ExecutionID, ev.CorrelationID, ev.CausationID, ev.ScopeVersion,
		string(cleanedPayload), ev.OccurredAt)
	if err := row.Scan(&id); err == nil {
		return id, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("enqueue event: %w", err)
	}
	// ON CONFLICT 命中：取既有行（幂等重投面）。
	err = tx.QueryRow(`SELECT id FROM domain_events WHERE event_id=$1`, ev.EventID).Scan(&id)
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// EnqueueEventTx 在调用方事务内写入 outbox：状态写入与事件入队同事务提交/回滚，
// 保证「事件落库 = 状态已提交」。event_id 唯一索引兜底同一事件重复入队 no-op。
func (d *DB) EnqueueEventTx(tx *sql.Tx, ev *DomainEventRecord) (int64, bool, error) {
	if tx == nil {
		return 0, false, fmt.Errorf("同事务入队需要非空事务")
	}
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return 0, false, err
	}
	return enqueueEventTx(tx, ev)
}

// EnqueueEvent 把一条事件写入 outbox（status=pending），单事务包装 enqueueEventTx。
func (d *DB) EnqueueEvent(ev *DomainEventRecord) (id int64, deduped bool, err error) {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return 0, false, err
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback() //nolint:errcheck
	id, deduped, err = enqueueEventTx(tx, ev)
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return id, deduped, nil
}

// eventClaimLeaseSeconds 是认领租约长度（秒）：复用 next_attempt_at 作租约，
// 认领时把它推到 now()+租约，使派发完成前其它实例/轮询不会重复认领；派发器
// 崩溃时租约到期自然回可认领状态（at-least-once 的来源）。
const eventClaimLeaseSeconds = 60

// ClaimDueEvents 认领一批到期事件（status pending/failed 且 next_attempt_at
// 已到）。FOR UPDATE SKIP LOCKED：多实例/多轮询并发认领互不重复；同一认领事务
// 内原子更新 attempts=attempts+1 与 next_attempt_at=now()+租约（复用到期列作
// 租约，不改表结构），避免多实例派发完成前重复认领。返回行保持原状态不动——
// 派发器处理完后用 MarkEventDispatched / MarkEventFailed 收尾；崩溃遗留的行为
// 租约到期后可再认领（at-least-once 的来源）。
func (d *DB) ClaimDueEvents(ctx context.Context, limit int) ([]*DomainEventRecord, error) {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 32
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.QueryContext(ctx, `
SELECT id, event_id, type, schema_version, COALESCE(task_id,0), COALESCE(company_id,0),
       execution_id, correlation_id, causation_id, scope_version, payload,
       status, attempts, next_attempt_at, last_error, occurred_at, created_at
FROM domain_events
WHERE status IN ('pending','failed') AND next_attempt_at <= now()
ORDER BY id
LIMIT $1
FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return nil, err
	}
	var out []*DomainEventRecord
	var ids []int64
	for rows.Next() {
		r := &DomainEventRecord{}
		if err := rows.Scan(&r.ID, &r.EventID, &r.Type, &r.SchemaVersion, &r.TaskID, &r.CompanyID,
			&r.ExecutionID, &r.CorrelationID, &r.CausationID, &r.ScopeVersion, &r.Payload,
			&r.Status, &r.Attempts, &r.NextAttemptAt, &r.LastError, &r.OccurredAt, &r.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
		ids = append(ids, r.ID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		// 与上面的 FOR UPDATE SKIP LOCKED 同一事务：持锁期间推进租约并记一次
		// attempts，租约未到期前其它实例不会再次认领；无行/失败沿用既有口径
		// （回滚并返回错误或空结果）。
		leaseRows, err := tx.QueryContext(ctx, `
UPDATE domain_events
SET attempts=attempts+1, next_attempt_at=now()+make_interval(secs=>$2)
WHERE id=ANY($1::bigint[]) AND status IN ('pending','failed') AND next_attempt_at<=now()
RETURNING id, attempts, next_attempt_at`, ids, float64(eventClaimLeaseSeconds))
		if err != nil {
			return nil, err
		}
		claimed := map[int64]struct {
			attempts      int
			nextAttemptAt time.Time
		}{}
		for leaseRows.Next() {
			var id, attempts int64
			var next time.Time
			if err := leaseRows.Scan(&id, &attempts, &next); err != nil {
				leaseRows.Close()
				return nil, err
			}
			claimed[id] = struct {
				attempts      int
				nextAttemptAt time.Time
			}{int(attempts), next}
		}
		if err := leaseRows.Err(); err != nil {
			leaseRows.Close()
			return nil, err
		}
		if err := leaseRows.Close(); err != nil {
			return nil, err
		}
		if len(claimed) != len(ids) {
			return nil, fmt.Errorf("认领事件租约更新不完整：期望 %d 行，实际 %d 行", len(ids), len(claimed))
		}
		// 把认领后的代次（attempts）与租约写回记录，供终态 CAS 校验，
		// 过期重领后迟到的旧 dispatcher 写回命中 0 行而不覆写新状态。
		for _, r := range out {
			if c, ok := claimed[r.ID]; ok {
				r.Attempts = c.attempts
				r.NextAttemptAt = c.nextAttemptAt
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// ErrEventClaimStale 表示终态写回时认领代次已易主（租约过期被其它实例重领）。
var ErrEventClaimStale = errors.New("事件认领代次已易主，跳过过期写回")

// RenewEventClaim 心跳续租（P2-22）：只在认领代次未易主时推后租约，
// 0 行命中返回 ErrEventClaimStale，长消费者不再被其它实例重复认领。
func (d *DB) RenewEventClaim(eventID string, attempts int) error {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return err
	}
	tag, err := d.Exec(`
UPDATE domain_events
   SET next_attempt_at = now() + make_interval(secs=>$3)
 WHERE event_id=$1 AND status IN ('pending','failed') AND attempts=$2`,
		eventID, attempts, float64(eventClaimLeaseSeconds))
	if err != nil {
		return err
	}
	if n, _ := tag.RowsAffected(); n == 0 {
		return ErrEventClaimStale
	}
	return nil
}

// MarkEventDispatched 派发成功收尾；带 attempts 时执行代次 CAS，0 行命中返回
// ErrEventClaimStale，绝不把已被新实例认领的事件覆写为 dispatched。
func (d *DB) MarkEventDispatched(eventID string, attempts ...int) error {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return err
	}
	q := `UPDATE domain_events SET status='dispatched', last_error='', next_attempt_at=now() WHERE event_id=$1 AND status IN ('pending','failed')`
	args := []any{eventID}
	if len(attempts) > 0 && attempts[0] > 0 {
		q += ` AND attempts=$2`
		args = append(args, attempts[0])
	}
	tag, err := d.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := tag.RowsAffected(); n == 0 && len(attempts) > 0 && attempts[0] > 0 {
		return ErrEventClaimStale
	}
	return nil
}

// MarkEventFailed 失败收尾：dead=true 直接入死信（不再重试）；否则置 failed 并
// 写派发器算好的 next_attempt_at（退避策略在 events.Dispatcher，存储层不算策略）。
// 带 attempts 时同样执行代次 CAS。
func (d *DB) MarkEventFailed(eventID, lastErr string, nextAttemptAt time.Time, dead bool, attempts ...int) error {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return err
	}
	casAttempt := len(attempts) > 0 && attempts[0] > 0
	guard := ` AND status IN ('pending','failed')`
	var q string
	var args []any
	if dead {
		q = `UPDATE domain_events SET status='dead', last_error=$2 WHERE event_id=$1` + guard
		args = []any{eventID, lastErr}
		if casAttempt {
			q += ` AND attempts=$3`
			args = append(args, attempts[0])
		}
	} else {
		q = `UPDATE domain_events SET status='failed', last_error=$2, next_attempt_at=$3 WHERE event_id=$1` + guard
		args = []any{eventID, lastErr, nextAttemptAt}
		if casAttempt {
			q += ` AND attempts=$4`
			args = append(args, attempts[0])
		}
	}
	tag, err := d.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := tag.RowsAffected(); n == 0 && len(attempts) > 0 && attempts[0] > 0 {
		return ErrEventClaimStale
	}
	return nil
}

// MarkConsumerProcessed 记消费幂等台账（主键 event_id+consumer；重复记是 no-op）。
func (d *DB) MarkConsumerProcessed(eventID, consumer string) error {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`
INSERT INTO domain_event_consumers(event_id, consumer) VALUES ($1,$2)
ON CONFLICT (event_id, consumer) DO NOTHING`, eventID, consumer)
	return err
}

// HasConsumerProcessed 查消费幂等台账。
func (d *DB) HasConsumerProcessed(eventID, consumer string) (bool, error) {
	if err := d.ensureTaskIntelligenceSchema(); err != nil {
		return false, err
	}
	var one int
	err := d.QueryRow(`SELECT 1 FROM domain_event_consumers WHERE event_id=$1 AND consumer=$2`,
		eventID, consumer).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
