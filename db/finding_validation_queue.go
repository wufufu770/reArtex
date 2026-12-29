// finding 自动验证队列的访问层（E-05，0.15.175）。
//
// 分工纪律：**队列是机械，裁决是人权+独立验证方**——本文件只管进出与租约，
// 不做任何验证判断。入队点（都是 best-effort，不阻塞 finding 落库）：
//   - agent report_finding 成功后（EnqueueFindingValidationIfVerifiable：
//     evidence_status='unverified' 不入队——先补证据；E-03 通过后由
//     SetFindingEvidenceStatus(verified) 触发补入队）；
//   - 处置死亡状态（duplicate/ignored/false_positive/fixed/resolved/risk_accepted）
//     不入队——已裁决的记录不需要自动验证。
//
// 租约纪律（与 D-05 意图租约同款独立实现）：取租约即 attempts+1 并置
// lease_owner/lease_until；worker 崩了租约过期，下次 Lease 由先到者收回；取租约
// 前先收过期、再判死信（attempts 已达 max 的不再发租约，直接 dead）——无进展的
// 崩溃循环也计费，不会无限重试。
//
// 退避：失败重排 next_run_at = now() + 2^attempts 分钟（封顶 32 分钟）。
package db

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

var (
	//go:embed schema_finding_validation_queue.sql
	findingValidationQueueSchemaSQL string
	findingValidationQueueReady     sync.Map
)

// 队列状态（与 db/finding_validation.go 的验证态三值正交——那个回答「结论有没有
// 被独立复核过」，这个回答「自动验证流水线走到哪了」）。
const (
	ValidationQueued = "queued"
	ValidationLeased = "leased"
	ValidationDone   = "done"
	ValidationFailed = "failed"
	ValidationDead   = "dead"
)

// EnsureFindingValidationQueueSchema 幂等应用队列 DDL。
func (d *DB) EnsureFindingValidationQueueSchema() error {
	if _, ok := findingValidationQueueReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(findingValidationQueueSchemaSQL); err != nil {
		return fmt.Errorf("应用验证队列 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	findingValidationQueueReady.Store(d.DB, struct{}{})
	return nil
}

// QueuedValidation 是队列一行。
type QueuedValidation struct {
	ID          int64      `json:"id"`
	FindingID   int64      `json:"finding_id"`
	Status      string     `json:"status"`
	Priority    int        `json:"priority"`
	Attempts    int        `json:"attempts"`
	MaxAttempts int        `json:"max_attempts"`
	LeaseOwner  string     `json:"lease_owner"`
	LeaseUntil  *time.Time `json:"lease_until,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	ReasonCode  string     `json:"reason_code,omitempty"`
	NextRunAt   time.Time  `json:"next_run_at"`
	RetestID    int64      `json:"retest_id"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

const valqCols = `id, finding_id, status, priority, attempts, max_attempts, lease_owner,
 lease_until, last_error, reason_code, next_run_at, retest_id, created_at, updated_at`

func scanValq(scanner interface{ Scan(...any) error }) (*QueuedValidation, error) {
	var v QueuedValidation
	if err := scanner.Scan(&v.ID, &v.FindingID, &v.Status, &v.Priority, &v.Attempts,
		&v.MaxAttempts, &v.LeaseOwner, &v.LeaseUntil, &v.LastError, &v.ReasonCode, &v.NextRunAt,
		&v.RetestID, &v.CreatedAt, &v.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &v, nil
}

// EnqueueFindingValidation 入队（重复入队 no-op：在途唯一索引兜底）。失败记
// validation_enqueue_failed 审计（卡面：入队失败不阻塞 finding 落库，但必须留痕）。
func (d *DB) EnqueueFindingValidation(ctx context.Context, findingID int64, priority int) error {
	// P2-56：验证 worker 显式关闭时不再产生新的 queued 台账行
	//（存量行由 drain/人工接管收口）。
	if !CachedValidationWorkerEnabled() {
		return nil
	}
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return err
	}
	_, err := d.ExecContext(ctx, `INSERT INTO finding_validation_queue(finding_id, priority)
VALUES ($1, $2) ON CONFLICT DO NOTHING`, findingID, priority)
	if err != nil {
		err = fmt.Errorf("finding %d 入队失败: %w", findingID, err)
		// 0.18.6（A8）：卡面要求「入队失败不阻塞 finding 落库，但必须留痕」——
		// 留痕失败不能吞：payload 序列化失败与审计写失败都上抛（对齐 finding_dedup.go 口径）。
		payload, jerr := json.Marshal(map[string]any{"finding_id": findingID, "error": err.Error()})
		if jerr != nil {
			return fmt.Errorf("%w（入队失败审计 payload 序列化失败，必须人工核查）: %v", err, jerr)
		}
		if _, aerr := d.AppendAuditEvent(AuditEvent{
			Actor: "platform", ToolName: "finding_validation_queue",
			Action: "validation_enqueue_failed", Reason: err.Error(),
			Payload: payload, Source: "platform",
		}); aerr != nil {
			return fmt.Errorf("%w（入队失败审计留痕失败，必须人工核查）: %v", err, aerr)
		}
		return err
	}
	return nil
}

// validationEligibleStatuses 允许自动验证的处置状态：还没被人工裁决死亡的记录。
func validationEligible(status, evidenceStatus string) bool {
	switch status {
	case FindingPending, FindingInProgress:
	default:
		return false
	}
	return evidenceStatus != "unverified" // 先补证据，E-03 通过后由状态变更触发入队
}

// EnqueueFindingValidationIfVerifiable 按门控入队：finding 不存在/不在待验证状态/
// 证据未验证 → 静默跳过（nil，正常流）；入队原语失败由原语自身记审计。
// 调用方一律 best-effort（finding 已落库，队列是异步增强）。
func (d *DB) EnqueueFindingValidationIfVerifiable(ctx context.Context, findingID int64) error {
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return err
	}
	var status, evStatus, severity string
	err := d.QueryRowContext(ctx, `SELECT status, COALESCE(evidence_status, 'na'),
 COALESCE(severity, '') FROM findings WHERE id=$1`, findingID).Scan(&status, &evStatus, &severity)
	if err != nil {
		return fmt.Errorf("finding %d 读取入队门控失败: %w", findingID, err)
	}
	if !validationEligible(status, evStatus) {
		return nil
	}
	return d.EnqueueFindingValidation(ctx, findingID, FindingValidationPriority(severity))
}

// FindingValidationPriority 严重度→队列优先级：critical 3 / high 2 / medium 1 / 其余 0。
func FindingValidationPriority(severity string) int {
	switch severity {
	case "critical":
		return 3
	case "high":
		return 2
	case "medium":
		return 1
	}
	return 0
}

// LeaseDueValidations 收过期租约 → 判死信 → 发新租约（FOR UPDATE SKIP LOCKED，
// 多实例安全：先到先得，撞锁的行跳过留给下轮）。
func (d *DB) LeaseDueValidations(ctx context.Context, owner string, limit int, lease time.Duration) (out []*QueuedValidation, err error) {
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return nil, err
	}
	recordValidationLeaseOwner(d, ctx, owner)
	defer func() {
		if err != nil {
			clearValidationLeaseOwner(d, ctx)
		}
	}()
	if limit <= 0 {
		limit = 10
	}
	// 三步必须在同一事务内完成（S3-22A D2）：任意一步失败整体回滚，且其他实例
	// 不会在「已收过期/已判死信但尚未发租约」的中间态插队领走达上限的行。
	// WithEvidenceTx 的事务级咨询锁同时串行化多实例的租约轮转。
	var items []*QueuedValidation
	err = d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		// 1) 崩了租约过期即回 queued（回队列不清 attempts——无进展的重试也计费）。
		// 仅当 last_error 为空时填默认文案，不覆盖上一次已知失败原因。
		if _, err := tx.ExecContext(ctx, `UPDATE finding_validation_queue
 SET status='queued', lease_owner='', lease_until=NULL,
     reason_code='lease_expired',
     last_error=CASE WHEN last_error='' THEN '验证租约过期，已回队列重试' ELSE last_error END,
     updated_at=now()
 WHERE status='leased' AND lease_until < now()`); err != nil {
			return fmt.Errorf("收回过期租约失败: %w", err)
		}
		// 2) 重试预算耗尽 → 死信（人工处理，卡面验收）。
		if _, err := tx.ExecContext(ctx, `UPDATE finding_validation_queue
 SET status='dead', lease_owner='', lease_until=NULL,
     reason_code='attempts_exhausted',
     last_error=CASE WHEN last_error='' THEN '重试预算耗尽，转人工处理' ELSE last_error END,
     updated_at=now()
 WHERE status='queued' AND attempts >= max_attempts`); err != nil {
			return fmt.Errorf("死信判定失败: %w", err)
		}
		// 3) 发租约：到期的 queued 行按优先级/先进先出，SKIP LOCKED 防多实例抢同行。
		// attempts < max_attempts 必须在发租约子查询内兜底（D2）：即便并发窗口里
		// 第 2 步尚未对某个达上限行落死信，也绝不发租约、绝不继续消耗 attempts。
		// LOOP-VALID-1（0.18.91）：所属任务暂停的行不领取（findings.task_id 可空；
		// 无任务/NULL 不受影响）。谓词必须在子查询内、LIMIT 之前，否则暂停行仍会被
		// FOR UPDATE 锁住并占掉批次名额。不领取 = 不消耗 attempts（attempts 只在
		// 本语句 +1），恢复后下一轮自动继续。`paused` 布尔列是暂停的权威标志，
		// 兼容旧版本遗留的 status='paused'。
		rows, err := tx.QueryContext(ctx, `UPDATE finding_validation_queue q
 SET status='leased', lease_owner=$1, lease_until=now()+make_interval(secs=>$2),
     attempts=attempts+1, updated_at=now()
 WHERE q.id IN (
   SELECT q2.id FROM finding_validation_queue q2
   WHERE q2.status='queued' AND q2.next_run_at <= now()
     AND q2.attempts < q2.max_attempts
     AND NOT EXISTS (
       SELECT 1 FROM findings f JOIN tasks t ON t.id = f.task_id
       WHERE f.id = q2.finding_id AND (t.paused OR t.status = 'paused'))
   ORDER BY q2.priority DESC, q2.created_at ASC
   LIMIT $3
   FOR UPDATE SKIP LOCKED)
 RETURNING `+valqCols, owner, lease.Seconds(), limit)
		if err != nil {
			return fmt.Errorf("取验证租约失败: %w", err)
		}
		defer rows.Close()
		items = []*QueuedValidation{}
		for rows.Next() {
			v, err := scanValq(rows)
			if err != nil {
				return err
			}
			items = append(items, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// RenewValidationLeases 续租本实例名下全部 leased 行（retester 会话是异步的，
// 队列行要在等待期间保活；崩溃后自然过期回队）。
func (d *DB) RenewValidationLeases(ctx context.Context, owner string, lease time.Duration) (err error) {
	recordValidationLeaseOwner(d, ctx, owner)
	defer func() {
		if err != nil {
			clearValidationLeaseOwner(d, ctx)
		}
	}()
	_, err = d.ExecContext(ctx, `UPDATE finding_validation_queue
 SET lease_until=now()+make_interval(secs=>$2), updated_at=now()
 WHERE status='leased' AND lease_owner=$1`, owner, lease.Seconds())
	return err
}

// validationOwnerCtxKey 让调用方把当前租约归属 owner 绑进 ctx。
type validationOwnerCtxKey struct{}

// WithValidationOwner 把租约 owner 绑进 ctx，供终止性队列操作做归属 CAS。
// 未显式传 owner 实参时优先取此值；此通道不依赖进程内全局表，执行器与测试
// 均优先使用（见 C-P1-1）。未绑定的旧调用方才回落到取/续租留痕。
func WithValidationOwner(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, validationOwnerCtxKey{}, owner)
}

// validationLeaseKey 用「DB 池 + 进程内单调递增的唯一序号」作键，**不含 ctx
// 地址**：Go 运行时会复用已释放对象的地址，裸指针不能当长期键。
type validationLeaseKey struct {
	db  *sql.DB
	seq uint64
}

// validationLeaseRecord 是一条在途租约归属留痕。ctxKey 仅用于把同一 ctx 的
// 取租/续租与结算关联（不作为键），随条目在结算/释放时一并 Delete。
type validationLeaseRecord struct {
	ctxKey uintptr
	owner  string
}

// validationLeaseOwners 只为兼容「未显式传 owner、也未用 WithValidationOwner」
// 的旧调用方留痕：取租/续租写一条，结算/释放（含错误路径）立即 Delete。
// 键带 DB 池身份，避免不同测试/不同实例串味；条目数有硬上限兜底。
var (
	validationLeaseSeq    atomic.Uint64
	validationLeaseOwners sync.Map // validationLeaseKey → validationLeaseRecord
)

// validationLeaseOwnerMaxEntries 是异常调用方（取租后永不结算）的防御性上限。
const validationLeaseOwnerMaxEntries = 4096

// validationCtxIdentity 只做同代关联，绝不作为 sync.Map 的键。
func validationCtxIdentity(ctx context.Context) uintptr {
	if ctx == nil {
		return 0
	}
	if v := reflect.ValueOf(ctx); v.Kind() == reflect.Pointer {
		return v.Pointer()
	}
	return 0
}

// deleteValidationLeaseOwnerFor 删除该 DB 池 + 该 ctx 身份下的全部留痕（正常
// 情况下至多一条），既用于新一代覆盖旧一代，也用于结算/释放清场。
func deleteValidationLeaseOwnerFor(dbHandle *sql.DB, ctxKey uintptr) {
	if dbHandle == nil {
		return
	}
	validationLeaseOwners.Range(func(k, v any) bool {
		rec, ok := v.(validationLeaseRecord)
		if ok && rec.ctxKey == ctxKey && k.(validationLeaseKey).db == dbHandle {
			validationLeaseOwners.Delete(k)
		}
		return true
	})
}

// pruneValidationLeaseOwners 在超额时淘汰 seq 最小的旧条目，保证长跑进程有界。
func pruneValidationLeaseOwners() {
	count := 0
	validationLeaseOwners.Range(func(_, _ any) bool { count++; return true })
	for count > validationLeaseOwnerMaxEntries {
		var oldestSeq uint64
		var oldestKey any
		validationLeaseOwners.Range(func(k, _ any) bool {
			key := k.(validationLeaseKey)
			if oldestKey == nil || key.seq < oldestSeq {
				oldestSeq, oldestKey = key.seq, k
			}
			return true
		})
		if oldestKey == nil {
			return
		}
		validationLeaseOwners.Delete(oldestKey)
		count--
	}
}

func recordValidationLeaseOwner(d *DB, ctx context.Context, owner string) {
	if d == nil || d.DB == nil || ctx == nil || owner == "" {
		return
	}
	ctxKey := validationCtxIdentity(ctx)
	// 同 ctx 再次取/续租：先清掉上一代，避免地址复用后误读旧 owner，也避免
	// 周期续租在同一键上不断堆积。
	deleteValidationLeaseOwnerFor(d.DB, ctxKey)
	seq := validationLeaseSeq.Add(1)
	validationLeaseOwners.Store(validationLeaseKey{db: d.DB, seq: seq},
		validationLeaseRecord{ctxKey: ctxKey, owner: owner})
	pruneValidationLeaseOwners()
}

// clearValidationLeaseOwner 在租约结算/释放（含错误路径 defer）中清掉留痕，
// 防止 ctx 地址被复用后把上一代 owner 串到下一代 CAS。
func clearValidationLeaseOwner(d *DB, ctx context.Context) {
	if d == nil || d.DB == nil || ctx == nil {
		return
	}
	deleteValidationLeaseOwnerFor(d.DB, validationCtxIdentity(ctx))
}

// resolveValidationOwner 按「显式实参 > ctx 绑定 > 取/续租留痕」解析调用方归属。
// 留痕若出现多归属（地址复用/并发未结算），一律返回空 owner 让 CAS 拒绝写入，
// 绝不猜一个 lease_owner（C-P1-7）。
func (d *DB) resolveValidationOwner(ctx context.Context, explicit []string) string {
	if len(explicit) > 0 {
		if owner := strings.TrimSpace(explicit[0]); owner != "" {
			return owner
		}
	}
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(validationOwnerCtxKey{}).(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if d == nil || d.DB == nil {
		return ""
	}
	ctxKey := validationCtxIdentity(ctx)
	var found string
	var ambiguous bool
	validationLeaseOwners.Range(func(k, v any) bool {
		rec, ok := v.(validationLeaseRecord)
		if !ok || rec.ctxKey != ctxKey || k.(validationLeaseKey).db != d.DB {
			return true
		}
		if found == "" {
			found = rec.owner
		} else if found != rec.owner {
			ambiguous = true
			return false
		}
		return true
	})
	if ambiguous {
		return ""
	}
	return found
}

// execValidationCAS 以归属 CAS 执行终止性状态迁移：仅当行仍在 leased 且
// lease_owner 与当前 worker 一致时允许写入；RowsAffected==0 即租约已失效/被重租，
// 与 SetValidationRetest 同口径拒绝覆盖（C-P2-1/C-P2-7）。setClause 中 $1=id、
// $2=owner，其余参数从 $3 起。
// 无论 CAS 成功、0 行还是报错，都在退出时清掉本 ctx 的取/续租留痕。
func (d *DB) execValidationCAS(ctx context.Context, id int64, owner, setClause string, args ...any) error {
	defer clearValidationLeaseOwner(d, ctx)
	params := make([]any, 0, 2+len(args))
	params = append(params, id, owner)
	params = append(params, args...)
	res, err := d.ExecContext(ctx, `UPDATE finding_validation_queue `+setClause+
		` WHERE id=$1 AND status='leased' AND lease_owner=$2`, params...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("检查验证队列行 %d 租约归属失败: %w", id, err)
	} else if n == 0 {
		return fmt.Errorf("验证队列行 %d 租约已失效（非 leased 或归属不为 %q），拒绝覆盖结果", id, owner)
	}
	return nil
}

// truncateValidationError 复用同包 utf8Clean 去掉 NUL 并把非法 UTF-8 归一为
// U+FFFD，再按 UTF-8 字符边界把失败原因截到 limit 字节以内。直接按字节切片会在
// 多字节汉字中间劈碎码点，PG（UTF8 编码）报 22021 invalid byte sequence，导致状态
// 迁移失败、行滞留在 leased（S3-22A P2-3）；上游错误文本自身含非法 UTF-8 即便未
// 触发截断同样会 22021（S3-23A 发现 3），NUL 虽是合法 UTF-8 却被 PG text 拒绝
// （S3-24B 发现 1/2），故入口必须先 utf8Clean。
func truncateValidationError(s string, limit int) string {
	s = utf8Clean(s)
	if limit <= 0 || len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// FinishValidation 收尾：ok → done；失败且还有重试预算 → queued+退避；
// 预算耗尽 → dead（死信，人工处理）。last_error 永远落最新原因。
// 兼容旧签名：不携带分类码时 code 记空串（成功后清空 reason_code）。
// owner 为可选租约归属；省略时按 resolveValidationOwner 解析并做归属 CAS。
func (d *DB) FinishValidation(ctx context.Context, id int64, ok bool, errMsg string, owner ...string) error {
	return d.FinishValidationWithCode(ctx, id, ok, "", errMsg, owner...)
}

// FinishValidationWithCode 与 FinishValidation 同语义，额外落机器可读 reason_code。
// 带 status='leased' AND lease_owner=$owner 归属 CAS（C-P2-1/C-P2-7）：租约过期
// 重租给别的 worker 后，旧 worker 的迟到收尾不再覆盖新租约的结果。
func (d *DB) FinishValidationWithCode(ctx context.Context, id int64, ok bool, code, errMsg string, owner ...string) error {
	code = utf8Clean(code)
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return err
	}
	curOwner := d.resolveValidationOwner(ctx, owner)
	if ok {
		if err := d.execValidationCAS(ctx, id, curOwner,
			`SET status='done', lease_owner='', lease_until=NULL, last_error='', reason_code=$3, updated_at=now()`,
			code); err != nil {
			return fmt.Errorf("验证收尾失败: %w", err)
		}
		return nil
	}
	errMsg = truncateValidationError(errMsg, 2000)
	// 退避 2^attempts 分钟封顶 32（attempts 在取租约时已 +1，首次失败 attempts=1 → 2 分钟）。
	if err := d.execValidationCAS(ctx, id, curOwner,
		`SET status=CASE WHEN attempts >= max_attempts THEN 'dead' ELSE 'queued' END,
     lease_owner='', lease_until=NULL, last_error=$3, reason_code=$4,
     next_run_at=now()+make_interval(mins=>LEAST(power(2, attempts)::int, 32)),
     updated_at=now()`, errMsg, code); err != nil {
		return fmt.Errorf("验证失败收尾失败: %w", err)
	}
	return nil
}

// AbandonValidation 把一行直接判死（不再自动重试）：用于「重试也不可能成功」的
// 确定性失败（RETEST-TASKLESS-1：finding 无任务身份时永远拿不到 SoD 任务
// 上下文）。attempts 不变，status='dead'，等待人工处理；同样受归属 CAS 约束。
func (d *DB) AbandonValidation(ctx context.Context, id int64, code, errMsg string, owner ...string) error {
	code = utf8Clean(code)
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return err
	}
	errMsg = truncateValidationError(errMsg, 2000)
	if err := d.execValidationCAS(ctx, id, d.resolveValidationOwner(ctx, owner),
		`SET status='dead', lease_owner='', lease_until=NULL, last_error=$3, reason_code=$4, updated_at=now()`,
		errMsg, code); err != nil {
		return fmt.Errorf("验证判死失败: %w", err)
	}
	return nil
}

// SetValidationRetest 记 spawn 的 retester 会话句柄（崩溃重租后靠它重新挂会话）。
// 行不在 leased（句柄已失效/被回收）或归属已切到新 worker 时必须报错，调用方据此
// 封口新会话避免僵尸。owner 为可选租约归属；省略时按 resolveValidationOwner 解析
// 并做与 FinishValidation/AbandonValidation 同口径的归属 CAS（S3-22A D1）。
func (d *DB) SetValidationRetest(ctx context.Context, id, retestID int64, owner ...string) error {
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return err
	}
	return d.execValidationCAS(ctx, id, d.resolveValidationOwner(ctx, owner),
		"SET retest_id=$3, updated_at=now()", retestID)
}

// FailValidationConflictWithCode 同 FailValidationConflict，额外落机器可读 reason_code。
// 冲突终态受归属 CAS 保护：已被任何 worker 租走的 leased 行必须精确匹配 $owner；
// 仅对 lease_owner=” 的无主 queued 行（退避中的旧失败行，无任何在途 worker）
// 兼容历史调用，避免误拒。RowsAffected==0 明确报租约失效。
func (d *DB) FailValidationConflictWithCode(ctx context.Context, id int64, code, reason string, owner ...string) error {
	// 不经 execValidationCAS，故在此单独清场（含错误路径）。
	defer clearValidationLeaseOwner(d, ctx)
	code = utf8Clean(code)
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return err
	}
	reason = truncateValidationError(reason, 2000)
	res, err := d.ExecContext(ctx, `UPDATE finding_validation_queue
 SET status='failed', lease_owner='', lease_until=NULL, last_error=$3, reason_code=$4, updated_at=now()
 WHERE id=$1 AND status IN ('leased','queued')
   AND (lease_owner=$2 OR (status='queued' AND lease_owner=''))`,
		id, d.resolveValidationOwner(ctx, owner), reason, code)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("检查验证队列行 %d 租约归属失败: %w", id, err)
	} else if n == 0 {
		return fmt.Errorf("验证队列行 %d 租约已失效（非 leased 或归属不匹配），拒绝覆盖结果", id)
	}
	return nil
}

// ListValidationQueue 队列读面（最新在前）。
func (d *DB) ListValidationQueue(ctx context.Context, limit int) ([]*QueuedValidation, error) {
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := d.QueryContext(ctx, `SELECT `+valqCols+` FROM finding_validation_queue ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("读验证队列失败: %w", err)
	}
	defer rows.Close()
	out := []*QueuedValidation{}
	for rows.Next() {
		v, err := scanValq(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ListActiveValidationQueue 只读活跃项（queued/leased），供后台收租循环使用；
// dead/failed/done 历史仍由 ListValidationQueue 供 UI 查询，语义不变。
func (d *DB) ListActiveValidationQueue(ctx context.Context, limit int) ([]*QueuedValidation, error) {
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := d.QueryContext(ctx, `SELECT `+valqCols+`
FROM finding_validation_queue
WHERE status IN ('queued','leased')
ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("读活跃验证队列失败: %w", err)
	}
	defer rows.Close()
	out := []*QueuedValidation{}
	for rows.Next() {
		v, err := scanValq(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// FindingReportGate 读取 reporter 门控所需的证据/报告版本三元组。
func (d *DB) FindingReportGate(findingID int64) (evidenceStatus string, evidenceVersion, reportVersion int64, hasReport bool, err error) {
	var report string
	err = d.QueryRow(`SELECT COALESCE(evidence_status,'na'),
	COALESCE(evidence_version,0), COALESCE(report_evidence_version,-1), COALESCE(report,'')
FROM findings WHERE id=$1`, findingID).Scan(&evidenceStatus, &evidenceVersion, &reportVersion, &report)
	return evidenceStatus, evidenceVersion, reportVersion, strings.TrimSpace(report) != "", err
}

// LatestValidationForFinding 一条 finding 的最新队列行（无行=nil，前端「验证状态」
// 列与执行器的崩溃恢复共用）。
func (d *DB) LatestValidationForFinding(ctx context.Context, findingID int64) (*QueuedValidation, error) {
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return nil, err
	}
	return scanValq(d.QueryRowContext(ctx, `SELECT `+valqCols+` FROM finding_validation_queue
 WHERE finding_id=$1 ORDER BY id DESC LIMIT 1`, findingID))
}

// EnqueueFindingValidationIfVerifiable（ExplorationStore 视角）把本探索刚落库的
// finding 送进自动验证队列——agent 的 report_finding 在 Record 成功后调用
// （E-05 入队点 1；入队点 2 是 SetFindingEvidenceStatus(verified) 的自动钩子）。
func (s *ExplorationStore) EnqueueFindingValidationIfVerifiable(ctx context.Context, findingID int64) error {
	return s.db.EnqueueFindingValidationIfVerifiable(ctx, findingID)
}
