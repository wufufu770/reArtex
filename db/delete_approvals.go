package db

// 删除审批台账访问层（任务包 reartex-agent-task-pack-v1 §7.5 / 卡 AUTO-25）。
//
// 分工（与 AUTO-23 决策核 DeleteApprovalStore 接口面严格对齐）：
//   - CreateDeleteApproval：为一次精确删除请求建 pending 审批（action_payload
//     经 redactSecrets 递归脱敏后落库；审批仅对这一条 action_digest 生效）；
//   - ApproveDelete / DenyDelete：人工通道，仅 pending 可裁决，裁决留痕
//     （approved_by/approved_at；deny 理由进 result_summary）；
//   - ConsumeDeleteApproval：宿主回放时一次性核销——事务内 SELECT ... FOR
//     UPDATE，验证 status=approved、未过期、digest 完全一致、task 匹配后，
//     原子改为 consumed。重复消费、参数变化、过期、跨 task 使用一律失败；
//   - ExpireDeleteApprovals：把过期 pending 批量翻 expired；
//   - ListDeleteApprovals：人工 UI 的台账读取（按状态过滤）。
//
// 卡面差异登记：ConsumeDeleteApproval 增加 taskID 参数（卡面签名草图只有
// (ctx,id,digest)），原因是卡面同段明文要求「跨 task 使用一律失败」——不验
// task 就兑现不了该条款，按条款优先于签名草图处理。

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

	"github.com/google/uuid"
)

//go:embed schema_delete_approvals.sql
var deleteApprovalsSchemaSQL string

// deleteApprovalsSchemaReady 按连接池标记 DDL 已就位（与 EnsureLoopSchema 同款）。
var deleteApprovalsSchemaReady sync.Map

// EnsureDeleteApprovalsSchema 幂等补上删除审批台账 DDL。启动期用迁移连接调用。
func (d *DB) EnsureDeleteApprovalsSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := deleteApprovalsSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(deleteApprovalsSchemaSQL); err != nil {
		return fmt.Errorf("应用删除审批 schema 失败: %w", err)
	}
	deleteApprovalsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// DeleteApprovalStatus 是审批状态流五值。
type DeleteApprovalStatus string

const (
	DeleteApprovalPending  DeleteApprovalStatus = "pending"
	DeleteApprovalApproved DeleteApprovalStatus = "approved"
	DeleteApprovalDenied   DeleteApprovalStatus = "denied"
	DeleteApprovalExpired  DeleteApprovalStatus = "expired"
	DeleteApprovalConsumed DeleteApprovalStatus = "consumed"
)

// DeleteApprovalDefaultTTL 是 pending 审批的默认有效期（零值请求时的兜底；
// 审批不是永久 allowlist，过期未裁即作废）。
const DeleteApprovalDefaultTTL = 15 * time.Minute

// A-08 审批防疲劳（AUTO-31，卡面 8.4-④）双参：同任务在
// DeleteApprovalBurstWindow 窗口内在途（pending）删除审批达到
// DeleteApprovalBurstLimit 张时拒绝建新单（闸侧 fail-closed 拒绝该次删除
// 申请）；同一 task+digest 的在途单合并复用。防疲劳只对 delete approvals 做
// ——普通非删除动作没有审批 pending 行（管道闸零审批面），本就不产生打扰。
const (
	DeleteApprovalBurstWindow = 10 * time.Minute
	DeleteApprovalBurstLimit  = 5
)

// ErrDeleteApprovalInvalid 标记业务性失败（不存在/状态不符/digest 失配/
// 过期/跨任务）：闸门侧适配层把它映射为凭证无效（ok=false），基础设施错误
// 才透传为 err。
var ErrDeleteApprovalInvalid = errors.New("delete approval 凭证无效（不存在/状态不符/参数失配/过期/跨任务）")

// DeleteApproval 是一行审批台账。
type DeleteApproval struct {
	ID            string          `json:"id"`
	TaskID        int64           `json:"task_id"`
	SessionID     string          `json:"session_id"`
	ToolName      string          `json:"tool_name"`
	TargetRefs    []string        `json:"target_refs"`
	ActionPayload json.RawMessage `json:"action_payload"`
	ActionDigest  string          `json:"action_digest"`
	Reason        string          `json:"reason"`
	Status        string          `json:"status"`
	RequestedAt   time.Time       `json:"requested_at"`
	ExpiresAt     time.Time       `json:"expires_at"`
	ApprovedBy    string          `json:"approved_by"`
	ApprovedAt    *time.Time      `json:"approved_at"`
	ConsumedAt    *time.Time      `json:"consumed_at"`
	ResultSummary string          `json:"result_summary"`
}

// DeleteApprovalRequest 是建审批的入参。
type DeleteApprovalRequest struct {
	TaskID     int64
	SessionID  string
	ToolName   string
	TargetRefs []string
	// Payload 是执行所需的最小参数（原始入参投影）。写库前经 redactSecrets
	// 递归脱敏，secret 形键值以 [REDACTED] 占位、原值不落库。
	Payload json.RawMessage
	// Digest 是精确入参摘要（闸门侧 InputDigest 产出）；审批仅对这一条生效。
	Digest string
	Reason string
	// ExpiresIn 是有效期；<=0 时取 DeleteApprovalDefaultTTL。
	ExpiresIn time.Duration
}

// ValidDeleteApprovalStatus 报告 s 是否状态流五值之一（空串不合法）。
func ValidDeleteApprovalStatus(s string) bool {
	switch DeleteApprovalStatus(s) {
	case DeleteApprovalPending, DeleteApprovalApproved, DeleteApprovalDenied,
		DeleteApprovalExpired, DeleteApprovalConsumed:
		return true
	}
	return false
}

// CreateDeleteApproval 建一条 pending 审批。task_id 必须是真实任务行
// （FK 兜底）；payload 先脱敏再落库。
func (d *DB) CreateDeleteApproval(ctx context.Context, req DeleteApprovalRequest) (*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	if req.TaskID <= 0 {
		return nil, errors.New("delete approval 需要 task_id（删除审批是任务作用域面）")
	}
	if strings.TrimSpace(req.ToolName) == "" {
		return nil, errors.New("delete approval 需要 tool_name")
	}
	if strings.TrimSpace(req.Digest) == "" {
		return nil, errors.New("delete approval 需要 action digest（一次一议）")
	}
	payload, err := redactSecrets(req.Payload)
	if err != nil {
		return nil, fmt.Errorf("payload 脱敏失败: %w", err)
	}
	ttl := req.ExpiresIn
	if ttl == 0 {
		ttl = DeleteApprovalDefaultTTL // 零值兜底；负值=显式已过期（过期流测试用）
	}
	// A-08 防疲劳（AUTO-31）：先合并（同 task+digest 在途 pending 复用同一单
	// ——一个在途 digest 恰一张单，一次一议不变；已裁决行不合并，拒绝后重新
	// 申请照常新开），再限速（窗口内待审超限拒绝建单）。
	if existing, err := d.pendingDeleteApprovalByDigest(ctx, req.TaskID, req.Digest); err != nil {
		return nil, fmt.Errorf("查在途同 digest 审批: %w", err)
	} else if existing != nil {
		return existing, nil
	}
	if n, err := d.countPendingDeleteApprovalsSince(ctx, req.TaskID, time.Now().Add(-DeleteApprovalBurstWindow)); err != nil {
		return nil, fmt.Errorf("查审批防疲劳窗口: %w", err)
	} else if n >= DeleteApprovalBurstLimit {
		return nil, fmt.Errorf("删除审批防疲劳：任务 %d 在 %s 窗口内待审删除已达 %d 张，拒绝新单（请等待既有审批裁决或换非删除路径）",
			req.TaskID, DeleteApprovalBurstWindow, n)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("生成审批 id: %w", err)
	}
	targets, err := json.Marshal(orEmptySlice(req.TargetRefs))
	if err != nil {
		return nil, fmt.Errorf("序列化目标引用: %w", err)
	}
	expires := time.Now().Add(ttl)
	row := &DeleteApproval{
		ID:            id.String(),
		TaskID:        req.TaskID,
		SessionID:     req.SessionID,
		ToolName:      req.ToolName,
		TargetRefs:    orEmptySlice(req.TargetRefs),
		ActionPayload: payload,
		ActionDigest:  req.Digest,
		Reason:        req.Reason,
		Status:        string(DeleteApprovalPending),
		ExpiresAt:     expires,
	}
	if _, err := d.ExecContext(ctx,
		`INSERT INTO delete_approvals
		   (id, task_id, session_id, tool_name, target_refs, action_payload,
		    action_digest, reason, status, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		row.ID, row.TaskID, row.SessionID, row.ToolName, targets,
		payload, row.ActionDigest, row.Reason, row.Status, row.ExpiresAt); err != nil {
		return nil, fmt.Errorf("写入删除审批: %w", err)
	}
	return row, nil
}

// pendingDeleteApprovalByDigest 读同 task+digest 的在途 pending 单（防疲劳合并
// 用；不存在返回 nil, nil）。
func (d *DB) pendingDeleteApprovalByDigest(ctx context.Context, taskID int64, digest string) (*DeleteApproval, error) {
	row := &DeleteApproval{}
	var targetRefs, payload []byte
	err := d.QueryRowContext(ctx, `SELECT id, task_id, session_id, tool_name, target_refs, action_payload,
		       action_digest, reason, status, requested_at, expires_at,
		       approved_by, approved_at, consumed_at, result_summary
		  FROM delete_approvals WHERE task_id=$1 AND action_digest=$2 AND status='pending'
		  ORDER BY requested_at DESC LIMIT 1`, taskID, digest).
		Scan(&row.ID, &row.TaskID, &row.SessionID, &row.ToolName, &targetRefs, &payload,
			&row.ActionDigest, &row.Reason, &row.Status, &row.RequestedAt, &row.ExpiresAt,
			&row.ApprovedBy, &row.ApprovedAt, &row.ConsumedAt, &row.ResultSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.TargetRefs = scanStringSlice(targetRefs)
	row.ActionPayload = payload
	return row, nil
}

// countPendingDeleteApprovalsSince 统计任务自 since 起的在途 pending 单数
// （防疲劳限速窗口计数）。
func (d *DB) countPendingDeleteApprovalsSince(ctx context.Context, taskID int64, since time.Time) (int, error) {
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM delete_approvals WHERE task_id=$1 AND status='pending' AND requested_at >= $2`,
		taskID, since).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// ApproveDelete 把一条 pending 审批裁决为 approved（人工通道留痕）。
func (d *DB) ApproveDelete(ctx context.Context, id, humanActor string) error {
	if strings.TrimSpace(humanActor) == "" {
		return errors.New("审批必须留痕操作人（humanActor 必填）")
	}
	res, err := d.ExecContext(ctx,
		`UPDATE delete_approvals
		    SET status='approved', approved_by=$2, approved_at=now()
		  WHERE id=$1 AND status='pending'`,
		id, humanActor)
	if err != nil {
		return fmt.Errorf("批准删除审批: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrDeleteApprovalInvalid
	}
	return nil
}

// DenyDelete 把一条 pending 审批裁决为 denied（理由进 result_summary 留痕）。
func (d *DB) DenyDelete(ctx context.Context, id, humanActor, reason string) error {
	if strings.TrimSpace(humanActor) == "" {
		return errors.New("驳回必须留痕操作人（humanActor 必填）")
	}
	res, err := d.ExecContext(ctx,
		`UPDATE delete_approvals
		    SET status='denied', approved_by=$2, approved_at=now(),
		        result_summary=$3
		  WHERE id=$1 AND status='pending'`,
		id, humanActor, reason)
	if err != nil {
		return fmt.Errorf("驳回删除审批: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrDeleteApprovalInvalid
	}
	return nil
}

// ConsumeDeleteApproval 宿主回放时一次性核销：事务内 FOR UPDATE 锁行，验证
// status=approved、未过期、digest 完全一致、task 匹配后原子翻 consumed。
// 业务失败（重复消费/参数变化/过期/跨任务/状态不符）返回包装的
// ErrDeleteApprovalInvalid；基础设施错误原样透传。
func (d *DB) ConsumeDeleteApproval(ctx context.Context, id, digest string, taskID int64) (*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启核销事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := &DeleteApproval{}
	var targetRefs, payload []byte
	err = tx.QueryRowContext(ctx,
		`SELECT id, task_id, session_id, tool_name, target_refs, action_payload,
		        action_digest, reason, status, requested_at, expires_at,
		        approved_by, approved_at, consumed_at, result_summary
		   FROM delete_approvals WHERE id=$1 FOR UPDATE`, id).
		Scan(&row.ID, &row.TaskID, &row.SessionID, &row.ToolName, &targetRefs, &payload,
			&row.ActionDigest, &row.Reason, &row.Status, &row.RequestedAt, &row.ExpiresAt,
			&row.ApprovedBy, &row.ApprovedAt, &row.ConsumedAt, &row.ResultSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: 审批不存在", ErrDeleteApprovalInvalid)
	}
	if err != nil {
		return nil, fmt.Errorf("锁定审批行: %w", err)
	}
	if row.TaskID != taskID {
		return nil, fmt.Errorf("%w: 跨任务使用", ErrDeleteApprovalInvalid)
	}
	if row.ActionDigest != digest {
		return nil, fmt.Errorf("%w: 参数摘要失配（审批仅对这一条 digest 生效）", ErrDeleteApprovalInvalid)
	}
	if row.Status != string(DeleteApprovalApproved) {
		return nil, fmt.Errorf("%w: 状态=%s 非 approved", ErrDeleteApprovalInvalid, row.Status)
	}
	if time.Now().After(row.ExpiresAt) {
		return nil, fmt.Errorf("%w: 已过期", ErrDeleteApprovalInvalid)
	}
	consumedAt := time.Now()
	if _, err := tx.ExecContext(ctx,
		`UPDATE delete_approvals SET status='consumed', consumed_at=$2 WHERE id=$1`, id, consumedAt); err != nil {
		return nil, fmt.Errorf("核销审批: %w", err)
	}
	row.TargetRefs = scanStringSlice(targetRefs)
	row.ActionPayload = payload
	row.Status = string(DeleteApprovalConsumed)
	row.ConsumedAt = &consumedAt
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交核销事务: %w", err)
	}
	return row, nil
}

// ExpireDeleteApprovals 把过期 pending 批量翻 expired，返回翻面行数。
func (d *DB) ExpireDeleteApprovals(ctx context.Context, now time.Time) (int, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return 0, err
	}
	res, err := d.ExecContext(ctx,
		`UPDATE delete_approvals SET status='expired'
		  WHERE status='pending' AND expires_at <= $1`, now)
	if err != nil {
		return 0, fmt.Errorf("翻面过期审批: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读翻面行数: %w", err)
	}
	return int(n), nil
}

// ListDeleteApprovals 按状态列出审批台账（空串=全部；非法状态报错）。
func (d *DB) ListDeleteApprovals(ctx context.Context, status string) ([]*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	if status != "" && !ValidDeleteApprovalStatus(status) {
		return nil, fmt.Errorf("非法状态过滤值 %q", status)
	}
	q := `SELECT id, task_id, session_id, tool_name, target_refs, action_payload,
	             action_digest, reason, status, requested_at, expires_at,
	             approved_by, approved_at, consumed_at, result_summary
	        FROM delete_approvals`
	args := []any{}
	if status != "" {
		q += ` WHERE status=$1 ORDER BY requested_at DESC LIMIT 200`
		args = append(args, status)
	} else {
		q += ` ORDER BY requested_at DESC LIMIT 200`
	}
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("查询删除审批: %w", err)
	}
	defer rows.Close()
	var out []*DeleteApproval
	for rows.Next() {
		row := &DeleteApproval{}
		var targetRefs, payload []byte
		if err := rows.Scan(&row.ID, &row.TaskID, &row.SessionID, &row.ToolName, &targetRefs, &payload,
			&row.ActionDigest, &row.Reason, &row.Status, &row.RequestedAt, &row.ExpiresAt,
			&row.ApprovedBy, &row.ApprovedAt, &row.ConsumedAt, &row.ResultSummary); err != nil {
			return nil, fmt.Errorf("扫描审批行: %w", err)
		}
		row.TargetRefs = scanStringSlice(targetRefs)
		row.ActionPayload = payload
		out = append(out, row)
	}
	return out, rows.Err()
}

// DeleteApprovalByID 读单条审批（AUTO-26 的 DELETE_DENIED 通知面用：deny 后
// 取 task/tool/目标构造会话镜像播报；不存在返回 nil, nil——ExceptionByID 同款）。
func (d *DB) DeleteApprovalByID(ctx context.Context, id string) (*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	row := &DeleteApproval{}
	var targetRefs, payload []byte
	err := d.QueryRowContext(ctx, `SELECT id, task_id, session_id, tool_name, target_refs, action_payload,
	             action_digest, reason, status, requested_at, expires_at,
	             approved_by, approved_at, consumed_at, result_summary
	        FROM delete_approvals WHERE id=$1`, id).
		Scan(&row.ID, &row.TaskID, &row.SessionID, &row.ToolName, &targetRefs, &payload,
			&row.ActionDigest, &row.Reason, &row.Status, &row.RequestedAt, &row.ExpiresAt,
			&row.ApprovedBy, &row.ApprovedAt, &row.ConsumedAt, &row.ResultSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读删除审批: %w", err)
	}
	row.TargetRefs = scanStringSlice(targetRefs)
	row.ActionPayload = payload
	return row, nil
}

// ensureDeleteApprovalsSchema 是访问层的幂等入口。
func (d *DB) ensureDeleteApprovalsSchema() error { return d.EnsureDeleteApprovalsSchema() }

// orEmptySlice 把 nil 切片折成空切片（JSONB 列落 '[]' 而非 NULL）。
func orEmptySlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// scanStringSlice 把 JSONB 数组字节流解成 []string（NULL/空 → 空切片）。
func scanStringSlice(b []byte) []string {
	out := []string{}
	if len(b) == 0 {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

// redactSecrets 递归走 JSON 值，把 secret 形键（键名含敏感词，大小写不
// 敏感）的值替换为 [REDACTED]；数组逐项处理；非对象/数组原样返回；解析
// 失败原样返回（payload 本应最小化，脱敏是纵深防御不是唯一防线）。
func redactSecrets(input json.RawMessage) (json.RawMessage, error) {
	if len(input) == 0 {
		return input, nil
	}
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return input, nil
	}
	out, err := json.Marshal(redactValue(v))
	if err != nil {
		return input, nil
	}
	return out, nil
}

// secretKeyMarkers 是 secret 形键的标记词（键名小写化后包含即命中——宁可
// 多脱不漏脱）。
var secretKeyMarkers = []string{
	"password", "passwd", "secret", "token", "api_key", "apikey",
	"authorization", "cookie", "private_key", "credential", "auth",
}

// redactValue 是 redactSecrets 的递归体。
func redactValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isSecretKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = redactValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = redactValue(item)
		}
		return out
	default:
		return v
	}
}

// isSecretKey 判定键名是否 secret 形。
func isSecretKey(k string) bool {
	lk := strings.ToLower(k)
	for _, m := range secretKeyMarkers {
		if strings.Contains(lk, m) {
			return true
		}
	}
	return false
}
