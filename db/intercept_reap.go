package db

// PENDING-REAP-1：僵尸待审审批回收（owner + 心跳，方案 B）。
//
// 缺口：intercept_pending 的 pending 行此前没有任何「等待者还在不在」的信息。
// 进程崩溃/被强杀后，HandleAsk 的 goroutine 随进程消失，行却永远停在 pending：
// 内网实测 95 条平均滞留 43.9 小时，审批页被僵尸淹没，任务看起来还在等一个
// 永远不会来的裁决。
//
// 方案（owner + 心跳）：
//   - 每行记下等待者的进程身份 owner（hostname:pid:<进程启动 nonce>，nonce 防
//     PID 复用）与最近一次心跳 heartbeat_at；
//   - 活着的实例周期性给自己的 pending 行续心跳（HeartbeatOwnPendingIntercepts）；
//   - 回收器只翻「不是自己 owner」且（心跳超过 5 分钟，或从无心跳且创建超过
//     24 小时）的行，外加任务已终态/已删除/已归档的零误杀子集；
//   - 翻面复用 ResolveIntercept 的 CAS（WHERE status='pending'），置 timeout，
//     **绝不置 allowed**。
//
// 两列必须可空：归档恢复走 `json_populate_recordset(NULL::intercept_pending,…)`
// （db/task_archives_restore.go 的 restoreInterceptRows），旧 archive 缺这两个键
// 时会填 NULL，NOT NULL 会让恢复硬失败。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

const (
	// pendingHeartbeatStaleAfter：他人 owner 的心跳超过该时长即视为等待者已死。
	// 5 分钟 = 心跳周期（server 侧 30s）的 10 倍：容忍短暂停顿，又不让僵尸久留。
	pendingHeartbeatStaleAfter = 5 * time.Minute
	// pendingNoOwnerStaleAfter：没有 owner/心跳的历史行（本特性上线前的存量）
	// 按创建时间判旧。24 小时覆盖最长的人工作业间隔，又不让几十小时的僵尸继续堆积。
	pendingNoOwnerStaleAfter = 24 * time.Hour
	// pendingReapDefaultBatch 是单轮回收上限（与删除审批/升级提议扫描同量级）。
	pendingReapDefaultBatch = 200
)

// PendingReapReason 是回收结案写进 audit.decision_reason 的理由。server 侧的
// 回收审计复用同一文案（单一真源）。
const PendingReapReason = "审批已过期回收（无等待者）"

// terminalTaskStatuses 与 IsTerminal 同一口径（done/failed/timeout）。任务已终态
// ⇒ 不可能再有活的等待者，直接回收是零误杀子集。IsTerminal 若有变更，
// db/intercept_reap_test.go 的口径核对会提醒同步这里。
var terminalTaskStatuses = []string{"done", "failed", "timeout"}

var (
	pendingOwnerOnce sync.Once
	pendingOwnerID   string
)

// PendingOwner 返回本进程的身份（hostname:pid:<nonce>）。
//
// nonce 每个进程随机生成一次：PID 会被系统复用，单靠 hostname:pid 会把新进程
// 误认成旧进程、把旧进程的僵尸行当成自己的活等待而永不回收。
func PendingOwner() string {
	pendingOwnerOnce.Do(func() {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "unknown-host"
		}
		nonce := make([]byte, 8)
		if _, err := rand.Read(nonce); err != nil {
			// 随机源不可用时退到纳秒时间：只需进程内唯一，不用于安全判定。
			pendingOwnerID = fmt.Sprintf("%s:%d:%x", host, os.Getpid(), time.Now().UnixNano())
			return
		}
		pendingOwnerID = fmt.Sprintf("%s:%d:%s", host, os.Getpid(), hex.EncodeToString(nonce))
	})
	return pendingOwnerID
}

// EnsureInterceptReapSchema 应用 owner/heartbeat_at 两列（幂等 ALTER）。
//
// 只在启动迁移段（db.Open，持迁移锁、有 DDL 权限）调用；运行期不再调用，
// 因此不需要「已就位」memo（本层不涉及 markRuntimeSchemasReady 的登记面）。
func (d *DB) EnsureInterceptReapSchema() error {
	if d == nil || d.DB == nil {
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
	if _, err := tx.Exec(`
ALTER TABLE intercept_pending ADD COLUMN IF NOT EXISTS owner TEXT;
ALTER TABLE intercept_pending ADD COLUMN IF NOT EXISTS heartbeat_at TIMESTAMPTZ;`); err != nil {
		return fmt.Errorf("应用审批等待者 owner/心跳 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	return nil
}

// HeartbeatOwnPendingIntercepts 续期本进程 owner 的全部 pending 行，返回续期行数。
// 进程死掉后心跳停止，5 分钟后别人才会把它当成僵尸回收。
func (d *DB) HeartbeatOwnPendingIntercepts(ctx context.Context, owner string) (int64, error) {
	if d == nil || d.DB == nil || owner == "" {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := d.ExecContext(ctx, `UPDATE intercept_pending SET heartbeat_at=now() WHERE owner=$1 AND status='pending'`, owner)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// pendingReapStalePredicate 是「他人 owner + 心跳/创建仍 stale，或任务已终态
// 不可能再有活等待者」的统一判定，选行与翻面 CAS 共用，杜绝选出后心跳刚被
// 续上仍被回收的窗口。ownerParam 是 owner 的占位符名（$1 或 $2），$3/$4 为
// 心跳/无心跳超时秒数，$5 为终态任务状态数组；调用方须按此编号绑参。
func pendingReapStalePredicate(ownerParam string) string {
	return `(ip.owner IS NULL OR ip.owner <> ` + ownerParam + `)
  AND (
    (ip.heartbeat_at IS NOT NULL AND ip.heartbeat_at < now() - $3 * interval '1 second')
    OR (ip.heartbeat_at IS NULL AND ip.created_at < now() - $4 * interval '1 second')
    OR (CASE WHEN ip.task_id ~ '^[0-9]{1,18}$' THEN NOT EXISTS (
          SELECT 1 FROM tasks t
          WHERE t.id = ip.task_id::bigint
            AND t.deleted_at IS NULL
            AND t.archived_at IS NULL
            AND t.status <> ALL($5::text[]))
        ELSE false END)
  )`
}

// ListStalePendingIDs 选出一批可回收的 pending 行 id（最旧优先，单轮 limit 条）。
//
// 判定（全部在同一事务里用 FOR UPDATE SKIP LOCKED 取快照，事务在返回前提交，
// 锁不跨到逐行 CAS 回收阶段；与 ReapPendingIntercepts 的原子 CAS 同一口径）：
//   - 永不选自己的 owner：本进程正在等待的审批只由它自己的超时/取消结案；
//   - 他人 owner：心跳超过 5 分钟 ⇒ 等待者已死；
//   - 无心跳：创建超过 24 小时（本特性上线前的存量形态）；
//   - 零误杀子集：task_id 是十进制串且对应任务已终态/已删除/已归档/不存在
//     ⇒ 不可能再有等待者。task_id 是 TEXT，先按字符形态守卫再转 bigint
//     （CASE 保证短路，且 18 位以内必不溢出）。
func (d *DB) ListStalePendingIDs(ctx context.Context, owner string, limit int) ([]int64, error) {
	if d == nil || d.DB == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 || limit > 1000 {
		limit = pendingReapDefaultBatch
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.QueryContext(ctx, `
SELECT ip.id
FROM intercept_pending ip
WHERE ip.status='pending'
  AND `+pendingReapStalePredicate("$1")+`
ORDER BY ip.created_at, ip.id
LIMIT $2
FOR UPDATE SKIP LOCKED`,
		owner, limit,
		int64(pendingHeartbeatStaleAfter.Seconds()),
		int64(pendingNoOwnerStaleAfter.Seconds()),
		terminalTaskStatuses)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// ReapedIntercept 是一条**本次真正翻面成功**的 pending 行的回收信息
// （审计与播报用；CAS 输了的行不出现在结果里）。
type ReapedIntercept struct {
	ID             int64
	TaskID         string
	ConversationID int64
	CreatedAt      time.Time
	Owner          string
	HeartbeatAt    *time.Time
}

// ReapPendingIntercepts 逐行用**单语句原子 CAS**把无等待者的 pending 行结案为
// timeout/deny（decision_kind=auto，audit 合并 effective_action=deny、
// decision_reason=PendingReapReason、execution_status=not_executed；audit 为
// NULL 时保持 NULL），语义与 ResolveIntercept 逐字对齐。
//
// P1-8：不再「先 SELECT owner/heartbeat，再只按 status='pending' 调
// ResolveIntercept」——选出与回收之间心跳刚被续上或 owner 刚被本进程接管时
// 会误杀活等待。现在 owner/心跳新鲜度、任务终态子集与翻面在同一条 UPDATE 里
// 判定并 RETURNING 行信息；并发的人工裁决/超时/心跳续期与回收恰好一方成功。
//
// 返回成功翻面的行信息；单行失败不阻断其余行，错误为首个失败原因。
func (d *DB) ReapPendingIntercepts(ctx context.Context, ids []int64) ([]ReapedIntercept, error) {
	if d == nil || d.DB == nil || len(ids) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	patch, err := json.Marshal(map[string]any{
		"effective_action": "deny", "decision_reason": PendingReapReason, "execution_status": "not_executed",
	})
	if err != nil {
		return nil, fmt.Errorf("回收结案 audit patch 序列化失败: %w", err)
	}
	if patch, err = CleanJSONB(patch); err != nil {
		return nil, fmt.Errorf("回收结案 audit patch 清洗失败: %w", err)
	}
	owner := PendingOwner()
	kind := resolveDecisionKind("timeout", PendingReapReason)
	staleSecs := int64(pendingHeartbeatStaleAfter.Seconds())
	noOwnerSecs := int64(pendingNoOwnerStaleAfter.Seconds())

	var out []ReapedIntercept
	var firstErr error
	for _, id := range ids {
		var row ReapedIntercept
		var rowOwner sql.NullString
		var heartbeat sql.NullTime
		err := d.QueryRowContext(ctx, `
UPDATE intercept_pending ip
   SET status='timeout', decided_at=NOW(), decision_kind=$6,
       audit=CASE WHEN ip.audit IS NULL THEN NULL ELSE ip.audit || $7::jsonb END
 WHERE ip.id=$1 AND ip.status='pending'
   AND `+pendingReapStalePredicate("$2")+`
 RETURNING ip.id, COALESCE(ip.task_id,''), COALESCE(ip.conversation_id,0),
           ip.created_at, ip.owner, ip.heartbeat_at`,
			id, owner, staleSecs, noOwnerSecs, terminalTaskStatuses, kind, patch).Scan(
			&row.ID, &row.TaskID, &row.ConversationID, &row.CreatedAt, &rowOwner, &heartbeat)
		if errors.Is(err, sql.ErrNoRows) {
			continue // 已被人工裁决/超时结案，或心跳已续新/owner 已变更
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		row.Owner = rowOwner.String
		if heartbeat.Valid {
			hb := heartbeat.Time
			row.HeartbeatAt = &hb
		}
		out = append(out, row)
	}
	return out, firstErr
}
