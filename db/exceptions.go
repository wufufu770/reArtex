package db

// 异常登记访问层（D-12-W1，0.15.150）——Exception Center 的数据面。
//
// 分工与纪律：
//   - 本文件只做【登记与状态机】（Raise/Resolve/OpenByTask），不做处置语义
//     （七类自动恢复处置、超时自动处置、触发点接线都在 AUTO-30 改造后的
//     server/exception_center.go）——表层与处置层分离，处置动作一律走既有
//     方法（Pause/SetTaskStatusGuarded 等），本文件不重新发明权限。
//   - 【白名单之外不立案】：Raise 白名单是第一道（返回显式错误，不静默），
//     schema CHECK 是数据库兜底。「第七类」不是一个值，是「白名单外的一切」。
//   - 【llm-proposal 不得直接 open】：raised_by=llm-proposal 的立案初始
//     status=pending_review，等 Supervisor 复核（D-01-W2 接线后才置 open）
//     ——防模型用立案通道制造人工打扰（卡面安全要求）。
//   - 处置（Resolve）落审计链一条（HMAC 链 AppendAuditEvent——resolution 是
//     人工裁决事实，必须可回放；开始前核对确认的写接口）。
//   - 全部参数化查询；task_id 与 explorations 外键绑定（任务删除级联清账，
//     不留孤儿异常）。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

var (
	//go:embed schema_exceptions.sql
	exceptionsSchemaSQL string
	// 每 *sql.DB 幂等一次（与 health/run_profile/graph_snapshot 同款）。
	exceptionsSchemaReady sync.Map
)

// 七类异常常量（D-12-W1 五类 + AUTO-30 第六类 + G3-a 第七类）。语义边界：
//
//	env_failure        —— 执行环境失败（工具/网络/依赖环境不可用；AUTO-30：
//	                        自动恢复——有限重试后标记 blocked，任务继续其他分支）；
//	evidence_conflict  —— 证据相互冲突（AUTO-30：自动恢复——标记 unresolved，
//	                        绝不伪造 confirmed）；
//	budget_exhausted   —— 预算耗尽（AUTO-30：冻结新调用 + 收尾 partial，
//	                        终态不冒充 goal_met）；
//	goal_changed       —— 任务目标被人工修改（NotifyGoalEdited 区触发；
//	                        AUTO-30：同 scope 描述性变化自动重规划记录，scope
//	                        扩张由动作级判定面直接拒绝——无人工放行快捷按钮）；
//	cannot_judge_safely —— 无法安全判断（含 D-11-W3 adjudicator 的 escalate
//	                        升级——D-11-W4 的升级载体复用本类，exception id
//	                        即 escalation_id；AUTO-30：动作维持拒绝，任务继续
//	                        其他分支，不再默认停世界等人）；
//	delete_action      —— AUTO-30（0.17.33）新增、人工类之一：删除动作的处置
//	                        不在异常队列——转 delete_approvals 专账一次性人工
//	                        确认（用户确认/拒绝/超时），异常通道只留记录，
//	                        不混淆异常与审批（卡面明文）；
//	goal_unreachable   —— G3-a（0.18.59）新增、人工类之一：某目标在当前条件下
//	                        不可达（goal 节点 blocked_reason 落库为人工给出的
//	                        原因）。任务只暂停等人工裁定，异常侧永不自动处置、
//	                        不自动结算（避免「不可达」被自动洗白成 resolved）。
const (
	ExceptionEnvFailure        = "env_failure"
	ExceptionEvidenceConflict  = "evidence_conflict"
	ExceptionBudgetExhausted   = "budget_exhausted"
	ExceptionGoalChanged       = "goal_changed"
	ExceptionCannotJudgeSafely = "cannot_judge_safely"
	// ExceptionDeleteAction 是第六类、人工类之一（AUTO-30；处置在 delete_approvals 专账）。
	ExceptionDeleteAction = "delete_action"
	// ExceptionGoalUnreachable 是第七类、人工类之一（G3-a，0.18.59）：目标在当前
	// 条件下不可达——任务只暂停等人工裁定，异常侧永不自动处置、不自动结算。
	ExceptionGoalUnreachable = "goal_unreachable"
)

// RaiseBy 是立案来源的约定值。llm-proposal 是保留字面量：模型提议的立案走
// pending_review 形态（见 RaiseException），人工/确定性触发源直接 open。
const (
	// RaiseByLLMProposal 是模型提议立案的 raised_by 字面量（保留值）。
	RaiseByLLMProposal = "llm-proposal"
)

// 异常状态四值。
const (
	// ExceptionStatusPendingReview 待复核（llm-proposal 专属初始态）。
	ExceptionStatusPendingReview = "pending_review"
	// ExceptionStatusOpen 待处置（人工/确定性立案的初始态；角标计数的口径）。
	ExceptionStatusOpen = "open"
	// ExceptionStatusResolved 已处置（有处置动作与 resolution 三件套）。
	ExceptionStatusResolved = "resolved"
	// ExceptionStatusDismissed 已驳回（复核拒绝/误报关单，无处置动作）。
	ExceptionStatusDismissed = "dismissed"
)

// ValidExceptionKind 报告 kind 是否在七类白名单内（白名单外的一切都拒绝立案）。
func ValidExceptionKind(kind string) bool {
	switch kind {
	case ExceptionEnvFailure, ExceptionEvidenceConflict, ExceptionBudgetExhausted,
		ExceptionGoalChanged, ExceptionCannotJudgeSafely, ExceptionDeleteAction,
		ExceptionGoalUnreachable:
		return true
	}
	return false
}

// Exception 是一行异常登记。
type Exception struct {
	ID         int64           `json:"id"`
	TaskID     int64           `json:"task_id"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	Payload    json.RawMessage `json:"payload"`
	RaisedBy   string          `json:"raised_by"`
	Resolution string          `json:"resolution"`
	ResolvedBy string          `json:"resolved_by"`
	ResolvedAt sql.NullTime    `json:"resolved_at,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

// EnsureExceptionsSchema 应用 exceptions 的幂等 DDL。启动期由 db.Open 调用
// （db/db.go 一行接线，0.15.128 纪律：漏接启动期会让第一次立案报 42P01）；
// 测试直连也可先调它。
func (d *DB) EnsureExceptionsSchema() error {
	if _, ok := exceptionsSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(exceptionsSchemaSQL); err != nil {
		return fmt.Errorf("应用 exceptions schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	exceptionsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// RaiseException 立案：kind 白名单外拒绝立案（返回错误不静默）；raised_by=
// llm-proposal 初始 pending_review（复核后才 open——复核接线在 D-01-W2），
// 其余来源初始 open。payload 必须是合法 JSON（空串按 {} 处理）。
// 返回立案 id（D-11-W4 的 escalation_id 即本 id）。
func (d *DB) RaiseException(taskID int64, kind string, payload json.RawMessage, raisedBy string) (int64, error) {
	if d == nil || d.DB == nil {
		return 0, fmt.Errorf("数据库未装配")
	}
	if !ValidExceptionKind(kind) {
		// 白名单外拒绝立案：不静默改写、不落库、不降级成日志——立案通道的
		// 语义就是「白名单之外不立案」（卡面安全要求）。
		return 0, fmt.Errorf("异常类型 %q 不在七类白名单内，拒绝立案（env_failure/evidence_conflict/budget_exhausted/goal_changed/cannot_judge_safely/delete_action/goal_unreachable）", kind)
	}
	if taskID <= 0 {
		return 0, fmt.Errorf("task_id 非法（%d）", taskID)
	}
	if raisedBy == "" {
		return 0, fmt.Errorf("raised_by 不能为空（立案必须留来源）")
	}
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	if !json.Valid(payload) {
		return 0, fmt.Errorf("payload 不是合法 JSON")
	}
	status := ExceptionStatusOpen
	if raisedBy == RaiseByLLMProposal {
		// 模型提议立案：pending_review 形态，复核后才 open（防滥用打扰人）。
		status = ExceptionStatusPendingReview
	}
	var id int64
	err := d.QueryRow(
		`INSERT INTO exceptions (task_id, kind, status, payload, raised_by) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		taskID, kind, status, []byte(payload), raisedBy,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("立案落库失败: %w", err)
	}
	return id, nil
}

// ResolveException 处置一条异常：写 resolution 三件套（resolution/resolved_by/
// resolved_at）并置 status=resolved；同步落审计链一条（exception.resolved，
// payload 带 exception_id/task_id/kind——审计计数按 payload 过滤）。
// 不存在或已终态（resolved/dismissed）⇒ 报错（处置不可重复、不可追溯丢失）。
func (d *DB) ResolveException(id int64, resolution, resolvedBy string) error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("数据库未装配")
	}
	if id <= 0 {
		return fmt.Errorf("exception id 非法（%d）", id)
	}
	if resolvedBy == "" {
		return fmt.Errorf("resolved_by 不能为空（处置必须留人）")
	}
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("开异常处置事务失败: %w", err)
	}
	defer tx.Rollback()
	var taskID int64
	var kind string
	err = tx.QueryRow(
		`UPDATE exceptions SET resolution=$2, resolved_by=$3, resolved_at=now(), status=$4
		  WHERE id=$1 AND status IN ($5,$6)
		  RETURNING task_id, kind`,
		id, resolution, resolvedBy, ExceptionStatusResolved,
		ExceptionStatusOpen, ExceptionStatusPendingReview,
	).Scan(&taskID, &kind)
	if err == sql.ErrNoRows {
		return fmt.Errorf("异常 #%d 不存在或已终态（处置不可重复）", id)
	}
	if err != nil {
		return fmt.Errorf("处置落库失败: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{
		"exception_id": id, "task_id": taskID, "kind": kind,
	})
	// 处置与审计同事务：审计写失败一并回滚，重试不会留下「已处置但永久缺审计」的行。
	if _, aerr := d.AppendAuditEventTx(tx, AuditEvent{
		Actor: resolvedBy, ToolName: "exception", Action: "exception.resolved",
		Reason: resolution, Payload: payload, Source: "exception_center",
	}); aerr != nil {
		return fmt.Errorf("处置写审计链失败（已回滚处置，可重试）: %w", aerr)
	}
	return tx.Commit()
}

// OpenByTask 读任务的 open 异常（角标数=open 计数的来源；pending_review 不算
// ——未复核不打扰人；resolved/dismissed 是历史不是待办）。按 id 降序（最新
// 立案在前）。任务无异常返回空切片（不是 nil——调用方 range 安全）。
func (d *DB) OpenByTask(taskID int64) ([]Exception, error) {
	if d == nil || d.DB == nil {
		return nil, fmt.Errorf("数据库未装配")
	}
	rows, err := d.Query(
		`SELECT id, task_id, kind, status, payload, raised_by, resolution, resolved_by, resolved_at, created_at
		  FROM exceptions WHERE task_id=$1 AND status=$2 ORDER BY id DESC`,
		taskID, ExceptionStatusOpen,
	)
	if err != nil {
		return nil, fmt.Errorf("读任务异常失败: %w", err)
	}
	defer rows.Close()
	out := []Exception{}
	for rows.Next() {
		var e Exception
		if err := rows.Scan(&e.ID, &e.TaskID, &e.Kind, &e.Status, &e.Payload, &e.RaisedBy,
			&e.Resolution, &e.ResolvedBy, &e.ResolvedAt, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描异常行失败: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历异常行失败: %w", err)
	}
	return out, nil
}

// ExceptionByID 读单条（复核/详情面用；不存在返回 nil, nil）。
func (d *DB) ExceptionByID(id int64) (*Exception, error) {
	if d == nil || d.DB == nil {
		return nil, fmt.Errorf("数据库未装配")
	}
	var e Exception
	err := d.QueryRow(
		`SELECT id, task_id, kind, status, payload, raised_by, resolution, resolved_by, resolved_at, created_at
		  FROM exceptions WHERE id=$1`, id,
	).Scan(&e.ID, &e.TaskID, &e.Kind, &e.Status, &e.Payload, &e.RaisedBy,
		&e.Resolution, &e.ResolvedBy, &e.ResolvedAt, &e.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读异常失败: %w", err)
	}
	return &e, nil
}
