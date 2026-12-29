package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"
)

// 任务 1.6：任务级 reserve_budget 三段式 + 独立 10% 收尾缓冲池 + 全局二级扩展冻结。
//
// 与 db/quota.go 的分工：quota.go 管群组维度（foreign key 指 chat_groups），
// 本文件管任务/全局维度（与 token_budgets 同源，任务级优先、全局兜底）。
// 两者复用同一条不变量：**带守卫的单条 UPDATE 做原子预扣**（并发下不存在
// 先读后写窗口），结算按真实消耗退多补少、不裁剪超支，孤儿预扣 TTL 清扫。
//
// 池划分（口径唯一来源在此，quota.go / llmrec / server 共用）：
//
//	buffer = ceil(budget * 10%)        —— 独立收尾缓冲池，仅 purpose=finalization 可用
//	available = budget - buffer        —— 常规执行主池（90%）
//	全局可用池剩余 < 25% * available   —— 冻结二级扩展（派生新意图/子任务/联动）
//
// 未配置 token_budgets 限额时 ReserveTaskBudget 返回 (0, nil)：任务级闸门不启用，
// 不破坏既有「无配置部署」行为；一旦配置即按 fail-closed 执行预扣。
//
// P1-12 / P1-13 旧语义开关（仅显式开启）：恢复 0.18.522 之前口径——
// token_budgets 只告警不拦截、不另留 10% 终态缓冲、不做 25% 全局扩展冻结。
// 见 db/budget_legacy_gate.go；默认档位与非法值一律保持上述新语义。

const (
	QuotaPurposeExecution           = "execution"    // 常规执行（主池 90%）
	QuotaPurposeFinalization        = "finalization" // 收尾：终态总结 / 证据整理 / 报告导出（缓冲池 10%）
	TaskFinalizationBufferPercent   = 10
	ExpansionFreezeRemainingPercent = 25
)

var (
	ErrTaskBudgetNoBudget           = errors.New("任务未配置可用预算")
	ErrTaskBudgetExceeded           = errors.New("任务预算不足")
	ErrTaskBudgetDuplicateRequest   = errors.New("同一模型请求已预扣过任务预算")
	ErrTaskBudgetReservationNotHeld = errors.New("任务预算预扣记录不存在")
)

var taskBudgetSeq atomic.Uint64

const taskBudgetRequestIDMaxLen = 128

// normalizeTaskBudgetRequestID 对显式传入的 request_id 做 fail-closed 规范化：
// trim、限长 ≤128、仅安全字符 [A-Za-z0-9._:-]。非法值直接拒绝而不是回落随机——
// 回落随机会让调用方误以为请求幂等，实际却每次占一份新额度。
func normalizeTaskBudgetRequestID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", errors.New("显式传入的任务预算 request_id 不能为空")
	}
	if len(id) > taskBudgetRequestIDMaxLen {
		return "", fmt.Errorf("任务预算 request_id 超长（上限 %d）", taskBudgetRequestIDMaxLen)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':' {
			continue
		}
		return "", errors.New("任务预算 request_id 含非法字符")
	}
	return id, nil
}

// normalizeQuotaPurpose 把空/未知用途收敛成常规执行（fail-closed：未知不升级为缓冲）。
func normalizeQuotaPurpose(p string) string {
	if p == QuotaPurposeFinalization {
		return QuotaPurposeFinalization
	}
	return QuotaPurposeExecution
}

// FinalizationBuffer 返回 10% 收尾缓冲额度（向上取整，budget<10 时至少留 1）。
// 显式旧语义开关下返回 0：终态不另留缓冲，群组/任务执行池回归 100%。
func FinalizationBuffer(budget int64) int64 {
	if LegacyBudgetWarnOnly() {
		return 0
	}
	if budget <= 0 {
		return 0
	}
	return (budget + TaskFinalizationBufferPercent - 1) / TaskFinalizationBufferPercent
}

// AvailableBudget 返回扣掉 10% 收尾缓冲后可用于常规执行的池子。
func AvailableBudget(budget int64) int64 {
	if budget <= 0 {
		return 0
	}
	return budget - FinalizationBuffer(budget)
}

// ExpansionFreezeFloor 返回全局可用池的 25% 冻结线（向上取整）。
// 显式旧语义开关下返回 0（旧口径无 25% 二级扩展冻结线）。
func ExpansionFreezeFloor(available int64) int64 {
	if LegacyBudgetWarnOnly() {
		return 0
	}
	if available <= 0 {
		return 0
	}
	return (available*ExpansionFreezeRemainingPercent + 99) / 100
}

// BudgetThresholdLevels 统一 50%/80% 预警与 25% 冻结线的计算口径：
// 全部基于「扣 10% 缓冲后的可用池」，remaining 是 budget-consumed-reserved
// （含未用缓冲），因此先扣掉缓冲再算比例。
// 显式旧语义开关下回落到全量预算的 50%/80% 预警（无缓冲扣减、无 freeze 档）。
func BudgetThresholdLevels(budget, remaining int64) []string {
	if LegacyBudgetWarnOnly() {
		if budget <= 0 {
			return nil
		}
		if remaining < 0 {
			remaining = 0
		}
		levels := make([]string, 0, 2)
		if remaining*2 <= budget {
			levels = append(levels, "50")
		}
		if remaining*5 <= budget {
			levels = append(levels, "80")
		}
		return levels
	}
	avail := AvailableBudget(budget)
	if avail <= 0 {
		return nil
	}
	rem := remaining - FinalizationBuffer(budget)
	if rem < 0 {
		rem = 0
	}
	levels := make([]string, 0, 3)
	if rem < ExpansionFreezeFloor(avail) {
		levels = append(levels, "freeze")
	}
	if rem*2 <= avail {
		levels = append(levels, "50")
	}
	if rem*5 <= avail {
		levels = append(levels, "80")
	}
	return levels
}

// TaskBudgetSnapshot 是一次执行/结算后的任务预算快照。
type TaskBudgetSnapshot struct {
	TaskID                string
	PeriodKey             string
	BudgetTokens          int64
	ConsumedTokens        int64
	ReservedTokens        int64
	BufferTokens          int64
	BufferConsumedTokens  int64
	BufferReservedTokens  int64
	AvailableTokens       int64 // budget - buffer
	RemainingMainTokens   int64 // available - consumed - reserved
	RemainingBufferTokens int64 // buffer - buffer_consumed - buffer_reserved
}

// GlobalBudgetSnapshot 是全局可用池快照（二级扩展冻结判据）。
type GlobalBudgetSnapshot struct {
	Limit     int64
	Used      int64
	Buffer    int64
	Available int64
	Remaining int64
	Frozen    bool
}

// effectiveTaskBudget 解析任务生效预算（任务级优先、全局兜底，与 EvaluateTokenBudget 同源）。
func (d *DB) effectiveTaskBudget(taskID string) (*TokenBudget, error) {
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		return nil, err
	}
	return d.resolveTokenBudget(taskID, BudgetPeriodPerTask)
}

func taskBudgetPeriodKey(b *TokenBudget) string {
	if b != nil && b.Period == BudgetPeriodDaily {
		return QuotaPeriodKey(time.Now())
	}
	return BudgetPeriodPerTask
}

// ReserveTaskBudget 在高成本调用前原子预扣任务预算（reserve_budget(task_id, estimated_max)）。
//
// requestID 为向后兼容变参：不传时生成随机 id（沿用既有调用点）；显式传入时
// 做 fail-closed 规范化并作为幂等键——同一 request_id 再次预扣返回
// ErrTaskBudgetDuplicateRequest 且不重复占额（P1-17）。
//
// 返回 (0, nil) 表示未配置任务/全局 token_budgets 限额 ⇒ 本闸门不启用；
// 任何配置存在时的失败（额度不足/重复 request/DB 错）一律返回错误（fail closed）。
func (d *DB) ReserveTaskBudget(taskID string, estimatedMax int64, purpose string, requestID ...string) (int64, error) {
	if err := d.ensureQuotaSchema(); err != nil {
		return 0, err
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return 0, errors.New("任务预算预扣必须带 task_id")
	}
	if estimatedMax <= 0 {
		return 0, errors.New("预扣 token 数必须为正")
	}
	var reqID string
	switch len(requestID) {
	case 0:
		reqID = fmt.Sprintf("tb-%s-%d-%d", taskID, time.Now().UnixNano(), taskBudgetSeq.Add(1))
	case 1:
		var err error
		reqID, err = normalizeTaskBudgetRequestID(requestID[0])
		if err != nil {
			return 0, err
		}
	default:
		return 0, errors.New("任务预算预扣最多传入一个 request_id")
	}
	purpose = normalizeQuotaPurpose(purpose)
	b, err := d.effectiveTaskBudget(taskID)
	if err != nil {
		return 0, fmt.Errorf("读取任务预算配置失败: %w", err)
	}
	if b == nil || b.TokenLimit == nil || *b.TokenLimit <= 0 {
		return 0, nil // 未配置 ⇒ 不启用任务级预扣（不改变无预算部署）
	}
	if d.LegacyBudgetWarnOnly() {
		// P1-12 旧语义：token_budgets 只告警不拦截——不预扣、不改周期账本、
		// 不拒绝调用；仅记一条明确预警（G-06 的 EvaluateTokenBudget 告警作业照常）。
		log.Printf("[taskbudget] 旧语义预警（%s / settings.%s）：任务 %s token_budgets=%d，仅告警不拦截",
			LegacyBudgetWarnOnlyEnvKey, LegacyBudgetWarnOnlySettingKey, taskID, *b.TokenLimit)
		return 0, nil
	}
	budget := *b.TokenLimit
	buffer := FinalizationBuffer(budget)
	periodKey := taskBudgetPeriodKey(b)

	tx, err := d.Begin()
	if err != nil {
		return 0, fmt.Errorf("开启任务预算预扣事务失败: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// B-2：判重只针对在途 held 预扣（防止并发/重叠同一逻辑请求双扣）；
	// 已结算 settled 或 TTL 清扫释放 released 的行不再终身判重，后续重试/恢复/
	// 重跑可复用同一 request_id 行（唯一约束不因状态变化而永久锁死任务）。
	// 并发同 request_id 由下方 INSERT 的唯一约束兜住。
	var existingID int64
	err = tx.QueryRow(`SELECT id FROM task_budget_reservations WHERE request_id=$1 AND status='held'`, reqID).Scan(&existingID)
	if err == nil {
		return 0, ErrTaskBudgetDuplicateRequest
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("检查任务预扣请求去重失败: %w", err)
	}

	if _, err := tx.Exec(`
INSERT INTO task_budget_periods(task_id, period_key, budget_tokens, buffer_tokens)
VALUES ($1,$2,$3,$4)
ON CONFLICT (task_id, period_key) DO UPDATE SET
  budget_tokens = EXCLUDED.budget_tokens, buffer_tokens = EXCLUDED.buffer_tokens,
  updated_at = now()`, taskID, periodKey, budget, buffer); err != nil {
		return 0, fmt.Errorf("建立任务额度周期行失败: %w", err)
	}

	// 并发安全的核心：检查与扣减在同一条带守卫 UPDATE 内，EvalPlanQual 保证
	// 后到事务看到先到事务已提交的预留额，不可能两个调用一起越过池子上限。
	guard := "p.consumed_tokens + p.reserved_tokens + $3 <= p.budget_tokens - p.buffer_tokens"
	if purpose == QuotaPurposeFinalization {
		guard = "p.buffer_consumed_tokens + p.buffer_reserved_tokens + $3 <= p.buffer_tokens"
	}
	res, err := tx.Exec(`
UPDATE task_budget_periods p
   SET reserved_tokens = CASE WHEN $4 = 'execution' THEN p.reserved_tokens + $3 ELSE p.reserved_tokens END,
       buffer_reserved_tokens = CASE WHEN $4 = 'finalization' THEN p.buffer_reserved_tokens + $3 ELSE p.buffer_reserved_tokens END,
       updated_at = now()
 WHERE p.task_id = $1 AND p.period_key = $2 AND `+guard,
		taskID, periodKey, estimatedMax, purpose)
	if err != nil {
		return 0, fmt.Errorf("预扣任务预算失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取任务预算预扣结果失败: %w", err)
	}
	if n == 0 {
		return 0, ErrTaskBudgetExceeded
	}

	// SAVEPOINT：唯一约束冲突会把 PG 事务置为 aborted，必须回滚到插入前才能
	// 在同一事务里回收已结算/已释放的预留行（不重跑前面的额度守卫 UPDATE）。
	const sp = "sp_task_budget_reservation_insert"
	if _, err := tx.Exec(`SAVEPOINT ` + sp); err != nil {
		return 0, fmt.Errorf("建立任务预扣保存点失败: %w", err)
	}
	var resID int64
	err = tx.QueryRow(`
INSERT INTO task_budget_reservations(task_id, period_key, request_id, reserved_tokens, purpose, expires_at)
VALUES ($1,$2,$3,$4,$5, now() + $6::interval)
RETURNING id`, taskID, periodKey, reqID, estimatedMax, purpose, QuotaReservationTTL).Scan(&resID)
	if err != nil {
		if quotaUniqueViolation(err) {
			// request_id 唯一约束命中：回滚到保存点后，仅当该行已非 held
			//（settled/released）时回收复用；并发两个 held 请求仍判重（0 行命中）。
			if _, serr := tx.Exec(`ROLLBACK TO SAVEPOINT ` + sp); serr != nil {
				return 0, fmt.Errorf("回滚任务预扣保存点失败: %w", serr)
			}
			var recycledID int64
			rerr := tx.QueryRow(`
UPDATE task_budget_reservations
   SET status='held', period_key=$2, reserved_tokens=$3, purpose=$4,
       expires_at=now()+$5::interval, dispatched=false, settled_tokens=0
 WHERE request_id=$1 AND status IN ('settled','released')
 RETURNING id`, reqID, periodKey, estimatedMax, purpose, QuotaReservationTTL).Scan(&recycledID)
			if rerr == nil {
				resID = recycledID
			} else if errors.Is(rerr, sql.ErrNoRows) {
				return 0, ErrTaskBudgetDuplicateRequest
			} else {
				return 0, fmt.Errorf("复用已结算任务预扣记录失败: %w", rerr)
			}
		} else {
			return 0, fmt.Errorf("写任务预扣记录失败: %w", err)
		}
	}
	// 与群组预扣同走 TI-06 同事务事件入口（不写 audit_events）。
	payload, err := json.Marshal(map[string]any{
		"reservation_id": resID, "task_id": taskID, "request_id": reqID,
		"tokens": estimatedMax, "purpose": purpose, "period_key": periodKey,
	})
	if err != nil {
		return 0, fmt.Errorf("组装任务预扣事件失败: %w", err)
	}
	if _, _, err := d.EnqueueEventTx(tx, &DomainEventRecord{
		EventID: fmt.Sprintf("taskbudget:reserve:%s:%s", taskID, reqID),
		Type:    EventQuotaReserved,
		Payload: payload,
	}); err != nil {
		return 0, fmt.Errorf("写任务预扣事件失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交任务预扣事务失败: %w", err)
	}
	return resID, nil
}

// SettleTaskBudget 用真实消耗结算任务预扣（退多补少，超支照记不裁剪）。
// 幂等：已结算/已释放的预扣再次结算为 no-op。
func (d *DB) SettleTaskBudget(reservationID int64, actualTokens int64) error {
	if err := d.ensureQuotaSchema(); err != nil {
		return err
	}
	if actualTokens < 0 {
		return errors.New("结算 token 数不能为负")
	}
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("开启任务预算结算事务失败: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var taskID, periodKey, purpose, status string
	var reserved int64
	err = tx.QueryRow(`
SELECT task_id, period_key, purpose, status, reserved_tokens
FROM task_budget_reservations WHERE id=$1 FOR UPDATE`, reservationID).
		Scan(&taskID, &periodKey, &purpose, &status, &reserved)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTaskBudgetReservationNotHeld
		}
		return fmt.Errorf("读取任务预扣记录失败: %w", err)
	}
	if status != "held" {
		return tx.Commit()
	}
	if purpose == QuotaPurposeFinalization {
		_, err = tx.Exec(`
UPDATE task_budget_periods
   SET buffer_reserved_tokens = GREATEST(buffer_reserved_tokens - $3, 0),
       buffer_consumed_tokens = buffer_consumed_tokens + $4,
       updated_at = now()
 WHERE task_id = $1 AND period_key = $2`, taskID, periodKey, reserved, actualTokens)
	} else {
		_, err = tx.Exec(`
UPDATE task_budget_periods
   SET reserved_tokens = GREATEST(reserved_tokens - $3, 0),
       consumed_tokens = consumed_tokens + $4,
       updated_at = now()
 WHERE task_id = $1 AND period_key = $2`, taskID, periodKey, reserved, actualTokens)
	}
	if err != nil {
		return fmt.Errorf("结算任务额度周期计数失败: %w", err)
	}
	if _, err := tx.Exec(`
UPDATE task_budget_reservations
   SET status = 'settled', settled_tokens = $2
 WHERE id = $1`, reservationID, actualTokens); err != nil {
		return fmt.Errorf("标记任务预扣已结算失败: %w", err)
	}
	return tx.Commit()
}

// ReleaseTaskBudget 整块释放确定未花出去的任务预扣（幂等）。
func (d *DB) ReleaseTaskBudget(reservationID int64) error {
	if err := d.ensureQuotaSchema(); err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("开启任务预算释放事务失败: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var taskID, periodKey, purpose, status string
	var reserved int64
	err = tx.QueryRow(`
SELECT task_id, period_key, purpose, status, reserved_tokens
FROM task_budget_reservations WHERE id=$1 FOR UPDATE`, reservationID).
		Scan(&taskID, &periodKey, &purpose, &status, &reserved)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTaskBudgetReservationNotHeld
		}
		return fmt.Errorf("读取任务预扣记录失败: %w", err)
	}
	if status != "held" {
		return tx.Commit()
	}
	col := "reserved_tokens"
	if purpose == QuotaPurposeFinalization {
		col = "buffer_reserved_tokens"
	}
	if _, err := tx.Exec(`
UPDATE task_budget_periods
   SET `+col+` = GREATEST(`+col+` - $3, 0), updated_at = now()
 WHERE task_id = $1 AND period_key = $2`, taskID, periodKey, reserved); err != nil {
		return fmt.Errorf("释放任务额度周期计数失败: %w", err)
	}
	if _, err := tx.Exec(`UPDATE task_budget_reservations SET status='released' WHERE id=$1`,
		reservationID); err != nil {
		return fmt.Errorf("标记任务预扣已释放失败: %w", err)
	}
	return tx.Commit()
}

// MarkTaskBudgetDispatched 标记「请求已发出」，崩溃后清扫器据此按估算结算而非整块释放。
func (d *DB) MarkTaskBudgetDispatched(reservationID int64) (bool, error) {
	if err := d.ensureQuotaSchema(); err != nil {
		return false, err
	}
	res, err := d.Exec(`UPDATE task_budget_reservations SET dispatched=true WHERE id=$1 AND status='held'`,
		reservationID)
	if err != nil {
		return false, fmt.Errorf("标记任务预扣已发出失败: %w", err)
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0, err
}

// SweepExpiredTaskBudgetReservations 回收过期未结任务预扣（与群组清扫同口径）。
func (d *DB) SweepExpiredTaskBudgetReservations(now time.Time, limit int) (int, error) {
	var err error
	for attempt := 1; attempt <= quotaSweepMaxAttempts; attempt++ {
		var n int
		n, err = d.sweepExpiredTaskBudgetOnce(now, limit)
		if err == nil {
			return n, nil
		}
		log.Printf("[taskbudget] 过期预扣清扫第 %d/%d 次失败: %v", attempt, quotaSweepMaxAttempts, err)
		if attempt < quotaSweepMaxAttempts {
			time.Sleep(time.Duration(attempt) * quotaSweepRetryBaseWait)
		}
	}
	return 0, err
}

func (d *DB) sweepExpiredTaskBudgetOnce(now time.Time, limit int) (int, error) {
	if err := d.ensureQuotaSchema(); err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = 100
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, fmt.Errorf("开启任务预算清扫事务失败: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	rows, err := tx.Query(`
SELECT id, task_id, period_key, purpose, reserved_tokens, dispatched
FROM task_budget_reservations
WHERE status='held' AND expires_at <= $1
ORDER BY id ASC LIMIT $2 FOR UPDATE SKIP LOCKED`, now, limit)
	if err != nil {
		return 0, fmt.Errorf("查询过期任务预扣失败: %w", err)
	}
	type expired struct {
		id, reserved               int64
		taskID, periodKey, purpose string
		dispatched                 bool
	}
	batch := []expired{}
	for rows.Next() {
		var e expired
		if err := rows.Scan(&e.id, &e.taskID, &e.periodKey, &e.purpose, &e.reserved, &e.dispatched); err != nil {
			rows.Close()
			return 0, fmt.Errorf("读取过期任务预扣失败: %w", err)
		}
		batch = append(batch, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("读取过期任务预扣失败: %w", err)
	}

	for _, e := range batch {
		consumed := int64(0)
		if e.dispatched {
			consumed = e.reserved // 请求已发出但无 usage：按输入/预扣估算补记，不白嫖供应商计费
		}
		mainCol, consCol, status := "reserved_tokens", "consumed_tokens", "released"
		if e.purpose == QuotaPurposeFinalization {
			mainCol, consCol = "buffer_reserved_tokens", "buffer_consumed_tokens"
		}
		if e.dispatched {
			status = "settled"
		}
		if _, err := tx.Exec(`
UPDATE task_budget_periods
   SET `+mainCol+` = GREATEST(`+mainCol+` - $3, 0), `+consCol+` = `+consCol+` + $4, updated_at = now()
 WHERE task_id = $1 AND period_key = $2`, e.taskID, e.periodKey, e.reserved, consumed); err != nil {
			return 0, fmt.Errorf("清扫任务额度周期计数失败: %w", err)
		}
		if _, err := tx.Exec(`
UPDATE task_budget_reservations SET status=$2, settled_tokens=$3 WHERE id=$1`,
			e.id, status, consumed); err != nil {
			return 0, fmt.Errorf("标记过期任务预扣失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交任务预算清扫事务失败: %w", err)
	}
	return len(batch), nil
}

// TaskBudgetSnapshot 读回某任务当前周期的主池与收尾缓冲池快照。
func (d *DB) TaskBudgetSnapshot(taskID string) (TaskBudgetSnapshot, error) {
	var s TaskBudgetSnapshot
	if err := d.ensureQuotaSchema(); err != nil {
		return s, err
	}
	b, err := d.effectiveTaskBudget(taskID)
	if err != nil {
		return s, err
	}
	s.TaskID = strings.TrimSpace(taskID)
	if b == nil || b.TokenLimit == nil {
		return s, nil
	}
	s.PeriodKey = taskBudgetPeriodKey(b)
	s.BudgetTokens = *b.TokenLimit
	s.BufferTokens = FinalizationBuffer(s.BudgetTokens)
	s.AvailableTokens = AvailableBudget(s.BudgetTokens)
	err = d.QueryRow(`
SELECT consumed_tokens, reserved_tokens, buffer_consumed_tokens, buffer_reserved_tokens
FROM task_budget_periods WHERE task_id=$1 AND period_key=$2`, s.TaskID, s.PeriodKey).
		Scan(&s.ConsumedTokens, &s.ReservedTokens, &s.BufferConsumedTokens, &s.BufferReservedTokens)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s, fmt.Errorf("读取任务预算快照失败: %w", err)
	}
	s.RemainingMainTokens = s.AvailableTokens - s.ConsumedTokens - s.ReservedTokens
	if s.RemainingMainTokens < 0 {
		s.RemainingMainTokens = 0
	}
	s.RemainingBufferTokens = s.BufferTokens - s.BufferConsumedTokens - s.BufferReservedTokens
	if s.RemainingBufferTokens < 0 {
		s.RemainingBufferTokens = 0
	}
	return s, nil
}

// GlobalBudgetSnapshot 读全局可用池并给出二级扩展冻结判定。
func (d *DB) GlobalBudgetSnapshot() (GlobalBudgetSnapshot, error) {
	var g GlobalBudgetSnapshot
	if err := d.ensureQuotaSchema(); err != nil {
		return g, err
	}
	b, err := d.effectiveTaskBudget("")
	if err != nil {
		return g, err
	}
	if b == nil || b.TokenLimit == nil || *b.TokenLimit <= 0 {
		return g, nil // 未配置全局预算 ⇒ 不启用冻结
	}
	g.Limit = *b.TokenLimit
	g.Buffer = FinalizationBuffer(g.Limit)
	g.Available = AvailableBudget(g.Limit)
	periodKey := taskBudgetPeriodKey(b)
	// P2-46：全局冻结判定必须计入 10% 终态缓冲池用量，否则缓冲耗尽不冻结二级扩展。
	if err := d.QueryRow(`
SELECT COALESCE(SUM(consumed_tokens + reserved_tokens + buffer_consumed_tokens + buffer_reserved_tokens), 0)
FROM task_budget_periods WHERE period_key=$1`, periodKey).Scan(&g.Used); err != nil {
		return g, fmt.Errorf("聚合全局任务用量失败: %w", err)
	}
	g.Remaining = g.Available - g.Used
	if g.Remaining < 0 {
		g.Remaining = 0
	}
	g.Frozen = g.Remaining < ExpansionFreezeFloor(g.Available)
	return g, nil
}

// GlobalExpansionFrozen 是二级扩展（派生意图/子任务/联动）的确定性冻结闸。
func (d *DB) GlobalExpansionFrozen() (bool, error) {
	g, err := d.GlobalBudgetSnapshot()
	return g.Frozen, err
}
