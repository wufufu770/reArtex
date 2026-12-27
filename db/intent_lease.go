package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 意图租约（D-05，0.15.128）：running 意图的时限所有权。
//
// 三面分工：
//   - 认领发租约：两条认领路径（ExplorationStore.ClaimIntent 与 server 的
//     claimIntentInTx）都写 claimed_by/claimed_at/lease_expires_at——claimed_by
//     由此从观测数据升级为调度依据，两条路径必须一致。
//   - 心跳续租：worker 执行期间每 IntentLeaseHeartbeat 调 RenewLease；只有
//     持有者能续（claimed_by 匹配 + 仍 running + 租约未过期）。续租失败 =
//     租约已过期易主，worker 必须立即停手（不再写回），双写保护由状态机
//     CAS 兜底。
//   - 过期回收：调度器定期扫 ExpiredLeases，把过期行 CAS 回 open（唯一回
//     open 写路径），outcomes 记 LEASE_EXPIRED。
//
// 兼容口径：lease_expires_at IS NULL 的旧行（租约机制之前认领的）不参与回收；
// 心跳对 NULL 行也放行续租（续上即纳入管理）——存量运行中任务不被误杀。

// ErrLeaseNotHeld 是续租失败：租约已过期、已易主或意图不再是 running。
// 调用方（worker 心跳）收到它必须立即停手。
var ErrLeaseNotHeld = errors.New("租约不在手上：已过期或已易主，立即停手")

// IntentLeaseTTL 是认领时发放的租约时长（卡面默认 5 分钟）。var 而非 const：
// 测试用短 TTL（秒级）驱动过期回收，不改生产路径；生产代码不得改写它。
var IntentLeaseTTL = 5 * time.Minute

// IntentLeaseHeartbeat 是 worker 执行期间的心跳周期（卡面默认 60s）。
// 远小于 TTL：一次续租失败不影响运行，两次失败（TTL 内无心跳）才过期。
const IntentLeaseHeartbeat = 60 * time.Second

// RenewLease 续租：只有持有者能续。0 行受影响 → ErrLeaseNotHeld。
func (s *ExplorationStore) RenewLease(id int64, worker string, ttl time.Duration) error {
	res, err := s.db.Exec(`UPDATE exploration_nodes SET lease_expires_at = now() + make_interval(secs => $4)
WHERE id=$1 AND exploration_id=$2 AND kind='intent' AND state='running' AND claimed_by=$3
  AND (lease_expires_at IS NULL OR lease_expires_at > now())`,
		id, s.expID, worker, int(ttl.Seconds()))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取续租结果失败: %w", err)
	}
	if n == 0 {
		return ErrLeaseNotHeld
	}
	return nil
}

// LeaseExpiry 是一条过期租约：意图 id + 所属探索/任务 id（回收器要按任务唤醒
// worker、按探索拿 store）。
type LeaseExpiry struct {
	IntentID      int64 `json:"intent_id"`
	ExplorationID int64 `json:"exploration_id"`
	TaskID        int64 `json:"task_id"`
}

// ExpiredLeases 列出租约已过期的 running 意图（最旧优先）。无租约（NULL）的
// 行不参与——旧行不受回收影响；终态任务（done/failed/timeout）也不参与，
// 否则收尾时残留的 running 意图会被 CAS 回 open，令已结束的任务复活。
func (d *DB) ExpiredLeases(limit int) ([]LeaseExpiry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.Query(`SELECT n.id, n.exploration_id, t.id
FROM exploration_nodes n
JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE n.kind='intent' AND n.state='running'
  AND n.lease_expires_at IS NOT NULL AND n.lease_expires_at < now()
  AND t.status IN ('created','running','paused')
ORDER BY n.lease_expires_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LeaseExpiry{}
	for rows.Next() {
		var lx LeaseExpiry
		if err := rows.Scan(&lx.IntentID, &lx.ExplorationID, &lx.TaskID); err != nil {
			return nil, err
		}
		out = append(out, lx)
	}
	return out, rows.Err()
}

// AppendLeaseExpiredOutcome 在意图 outcomes 里记一条 LEASE_EXPIRED（与既有
// 结算标注同形态：字符串数组，元素经 to_jsonb(text) 生成——裸字面量不是合法
// JSON，2026-11-28 实证 SQLSTATE 22P02；标注是观测数据，不改变 state——回
// open 由回收器的 CAS 单独完成）。
func (s *ExplorationStore) AppendLeaseExpiredOutcome(id int64) error {
	_, err := s.db.Exec(`UPDATE exploration_nodes
SET outcomes = COALESCE(outcomes,'[]'::jsonb) || to_jsonb('LEASE_EXPIRED'::text),
    content_version = content_version + 1
WHERE id=$1 AND exploration_id=$2 AND kind='intent'`, id, s.expID)
	return err
}

// LeaseExpiresAt 读一条意图的租约到期时间（NULL = 无租约）。测试断言用。
func (s *ExplorationStore) LeaseExpiresAt(id int64) (time.Time, bool, error) {
	var t sql.NullTime
	err := s.db.QueryRow(`SELECT lease_expires_at FROM exploration_nodes
WHERE id=$1 AND exploration_id=$2 AND kind='intent'`, id, s.expID).Scan(&t)
	if err != nil {
		return time.Time{}, false, err
	}
	return t.Time, t.Valid, nil
}
