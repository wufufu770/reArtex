package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// InterceptRule is one row of intercept_rules.
//
// ToolScope（A-10，0.15.76）：非空 = 规则只对列出的工具生效；空 = 全局（存量
// 语义不变）。条目支持组前缀约定 "前缀:*"。取值范围不校验——工具集随 MCP
// 注册动态变化，scope 里留有暂未注册的工具名不算错误（匹配时对不上即跳过）。
type InterceptRule struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`
	Enabled        bool      `json:"enabled"`
	Priority       int       `json:"priority"`
	MatchTarget    string    `json:"match_target"`
	MatchType      string    `json:"match_type"`
	Pattern        string    `json:"pattern"`
	Action         string    `json:"action"`
	Message        string    `json:"message"`
	TimeoutEnabled bool      `json:"timeout_enabled"`
	TimeoutSeconds int       `json:"timeout_seconds"`
	TimeoutAction  string    `json:"timeout_action"`
	ToolScope      []string  `json:"tool_scope"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// InterceptPending is one row of intercept_pending.
type InterceptPending struct {
	ID             int64           `json:"id"`
	RuleID         *int64          `json:"rule_id"`
	ConversationID *int64          `json:"conversation_id"`
	TaskID         *string         `json:"task_id"`
	AgentName      string          `json:"agent_name"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	Status         string          `json:"status"`
	DecisionSource string          `json:"decision_source"`
	// DecisionKind 是三档口径（L-01，0.15.239）：human 人工 / auto 自动执行 /
	// ai 模型裁决。pending 行与无法归属的历史行为空串。
	DecisionKind string     `json:"decision_kind"`
	Reason       string     `json:"reason"` // 规则 message 或模型判定理由(前缀 [模型])
	DecidedAt    *time.Time `json:"decided_at"`
	CreatedAt    time.Time  `json:"created_at"`
}

// interceptRuleCols 的 tool_scope 列经 array_to_json 转 JSON 文本读出：pgx
// stdlib 的 database/sql 层把 TEXT[] 当字符串给，直接 Scan 进 []string 不支持；
// JSON 形态对含逗号/引号的工具名也安全（转义由 JSON 语义保证）。别名在
// SELECT 与 RETURNING 两处都合法。
const interceptRuleCols = `id, name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action, array_to_json(tool_scope)::text AS tool_scope, created_at, updated_at`

func scanInterceptRule(row interface{ Scan(...any) error }) (InterceptRule, error) {
	var r InterceptRule
	var scopeJSON []byte
	err := row.Scan(&r.ID, &r.Name, &r.Enabled, &r.Priority,
		&r.MatchTarget, &r.MatchType, &r.Pattern, &r.Action, &r.Message,
		&r.TimeoutEnabled, &r.TimeoutSeconds, &r.TimeoutAction, &scopeJSON,
		&r.CreatedAt, &r.UpdatedAt)
	if err == nil && len(scopeJSON) > 0 {
		if uerr := json.Unmarshal(scopeJSON, &r.ToolScope); uerr != nil {
			return r, fmt.Errorf("解析 tool_scope 失败: %w", uerr)
		}
	}
	return r, err
}

// normalizeToolScope 保证 tool_scope 非 nil（nil slice 会被驱动编码成 SQL NULL，
// 违反 NOT NULL 约束）、去空串、去重。条目顺序保持原样（展示与测试的确定性）。
func normalizeToolScope(scope []string) []string {
	out := make([]string, 0, len(scope))
	seen := make(map[string]bool, len(scope))
	for _, s := range scope {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// ListInterceptRules returns all rules ordered by priority DESC then id.
// HasEnabledAskRule 报告是否存在启用中的 ask 规则（APPROVAL-2：存在 ask 规则时，
// 超时放行 allow 必须先有一次显式确认）。
func (d *DB) HasEnabledAskRule() (bool, error) {
	var exists bool
	err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM intercept_rules WHERE enabled AND action='ask')`).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}

func (d *DB) ListInterceptRules() ([]InterceptRule, error) {
	rows, err := d.Query(`SELECT ` + interceptRuleCols + ` FROM intercept_rules ORDER BY priority DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterceptRule
	for rows.Next() {
		r, err := scanInterceptRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CreateInterceptRule inserts a new rule.
// toolScope 非空 = 只对列出的工具生效（A-10）；nil/空 = 全局。
func (d *DB) CreateInterceptRule(name, matchTarget, matchType, pattern, action, message string, priority int, enabled bool, timeoutEnabled bool, timeoutSeconds int, timeoutAction string, toolScope []string) (InterceptRule, error) {
	row := d.QueryRow(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action, tool_scope)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING `+interceptRuleCols,
		name, enabled, priority, matchTarget, matchType, pattern, action, message, timeoutEnabled, timeoutSeconds, timeoutAction, normalizeToolScope(toolScope))
	return scanInterceptRule(row)
}

// UpdateInterceptRule replaces all editable fields of an existing rule.
// toolScope 非空 = 只对列出的工具生效（A-10）；nil/空 = 全局。
func (d *DB) UpdateInterceptRule(id int64, name, matchTarget, matchType, pattern, action, message string, priority int, enabled bool, timeoutEnabled bool, timeoutSeconds int, timeoutAction string, toolScope []string) (InterceptRule, error) {
	row := d.QueryRow(`
UPDATE intercept_rules
   SET name=$2, enabled=$3, priority=$4, match_target=$5,
       match_type=$6, pattern=$7, action=$8, message=$9,
       timeout_enabled=$10, timeout_seconds=$11, timeout_action=$12, tool_scope=$13
WHERE id=$1
RETURNING `+interceptRuleCols,
		id, name, enabled, priority, matchTarget, matchType, pattern, action, message, timeoutEnabled, timeoutSeconds, timeoutAction, normalizeToolScope(toolScope))
	return scanInterceptRule(row)
}

// DeleteInterceptRule removes a rule.
func (d *DB) DeleteInterceptRule(id int64) error {
	_, err := d.Exec(`DELETE FROM intercept_rules WHERE id=$1`, id)
	return err
}

// ToggleInterceptRule flips the enabled state of a rule.
func (d *DB) ToggleInterceptRule(id int64, enabled bool) error {
	_, err := d.Exec(`UPDATE intercept_rules SET enabled=$2 WHERE id=$1`, id, enabled)
	return err
}

// jsonSafeInput 把任意工具入参规整成「一定能写进 JSONB 列」的值。
//
// 为什么入库层还要再兜一层：intercept_pending.tool_input 是 JSONB，喂进非法
// JSON 时整条 INSERT 硬失败（SQLSTATE 22P02），而 HandleAsk 把写库失败当「未
// 批准」静默返回 false ⇒ 待审行、审计行、审批卡同时消失，调用方看到的是**瞬时
// 拒绝**。源头规整（合并闸把预览包成 JSON 信封）只覆盖一条通路，任何新调用方
// （外部通道/脚本/未来的 MCP 桥）再喂一次非 JSON 就又断一次 —— 唯一写库口是最后
// 一道能覆盖全部调用方的地方。
//
// 三档口径（与方案 §4.1 C2 一致）：
//   - 空 ⇒ `{}`（沿用现状，pending 行仍需一个合法 JSON 值）；
//   - 合法 JSON ⇒ 原样（零行为变化）；
//   - 非法 JSON / 非法 UTF-8 ⇒ 只落摘要信封（sha256 + 字节数），**绝不落任何原文
//     片段**：入库层不知道脱敏规则，落原文等于绕过脱敏（内部规范：原始载荷只以
//     摘要 + 脱敏预览入库，见 internal/sodpolicy 的 PayloadPreviewMaxBytes）。
//
// 非法 UTF-8 也走摘要档：json.Valid 只查语法、不看 UTF-8 合法性，而 PostgreSQL
// 的 text 协议拒绝非法字节（SQLSTATE 22021）—— 同样是「写不进」的一种。
func jsonSafeInput(input []byte) json.RawMessage {
	if len(input) == 0 {
		return json.RawMessage("{}")
	}
	if json.Valid(input) && utf8.Valid(input) {
		// 语法与 UTF-8 都合法，但 jsonb 还会拒 NUL 转义（22P05）与孤立代理项：
		// 再规整一次；规整失败就落摘要档，绝不把 jsonb 写不进的字节原样交出去。
		if cleaned, err := CleanJSONB(input); err == nil {
			return json.RawMessage(cleaned)
		}
	}
	sum := sha256.Sum256(input)
	out, err := json.Marshal(struct {
		InvalidJSON bool   `json:"_invalid_json"`
		SHA256      string `json:"_sha256"`
		Len         int    `json:"_len"`
		Note        string `json:"_note"`
	}{
		InvalidJSON: true,
		SHA256:      hex.EncodeToString(sum[:]),
		Len:         len(input),
		Note:        "入参不是合法 JSON（可能被截断或含非法字节），仅存摘要；原文不入库",
	})
	if err != nil {
		// 不可能发生（全是字符串/整数）；真出了也必须给 JSONB 一个合法值。
		return json.RawMessage("{}")
	}
	return json.RawMessage(out)
}

// CreateInterceptPending inserts a pending approval record and returns its ID.
// convID == 0 → conversation_id stored as NULL (background task).
// taskID == "" → task_id stored as NULL.
func (d *DB) CreateInterceptPending(ruleID, convID int64, taskID, agentName, toolName string, input []byte, reason string, audits ...*InterceptAudit) (int64, error) {
	raw := jsonSafeInput(input)
	// 写库前最后一道：jsonSafeInput 已规整，但任何调用方拿到的字节都必须能进 jsonb。
	cleaned, err := CleanJSONB(raw)
	if err != nil {
		return 0, fmt.Errorf("审批载荷清洗失败: %w", err)
	}
	raw = cleaned
	var convIDPtr *int64
	if convID != 0 {
		convIDPtr = &convID
	}
	var taskIDPtr *string
	if taskID != "" {
		taskIDPtr = &taskID
	}
	// ruleID == 0 → NULL: the LLM fallback judge has no owning rule.
	var ruleIDPtr *int64
	if ruleID != 0 {
		ruleIDPtr = &ruleID
	}
	var id int64
	// PENDING-REAP-1：pending 行落等待者身份与首个心跳（见 db/intercept_reap.go）。
	// owner 让回收器区分「本进程正在等」与「等待者已死」，heartbeat_at 让活实例
	// 能续期；两列可空（旧 archive 恢复会填 NULL）。
	err = d.QueryRow(`
INSERT INTO intercept_pending(rule_id, conversation_id, task_id, agent_name, tool_name, tool_input, reason, decision_source, audit, owner, heartbeat_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now()) RETURNING id`,
		ruleIDPtr, convIDPtr, taskIDPtr, agentName, toolName, raw, reason, interceptSource(ruleID, reason, audits), firstAudit(audits), PendingOwner()).Scan(&id)
	return id, err
}

// CreateDecidedIntercept inserts an intercept_pending row ALREADY in a final state
// (status = 'allowed' | 'denied'), decided_at stamped now. Used to log allow/deny
// rule matches for observability — they don't block and need no user action, so unlike
// CreateInterceptPending (which starts 'pending') this records the outcome directly.
func (d *DB) CreateDecidedIntercept(ruleID, convID int64, taskID, agentName, toolName string, input []byte, status, reason string, audits ...*InterceptAudit) (int64, error) {
	raw := jsonSafeInput(input)
	cleaned, err := CleanJSONB(raw)
	if err != nil {
		return 0, fmt.Errorf("审批载荷清洗失败: %w", err)
	}
	raw = cleaned
	var convIDPtr *int64
	if convID != 0 {
		convIDPtr = &convID
	}
	var taskIDPtr *string
	if taskID != "" {
		taskIDPtr = &taskID
	}
	// ruleID == 0 → NULL: the LLM fallback judge has no owning rule.
	var ruleIDPtr *int64
	if ruleID != 0 {
		ruleIDPtr = &ruleID
	}
	var id int64
	// decision_kind 三档口径（L-01）：自动裁决行按来源归并落档——rule/shortcircuit
	// → auto，模型兜底 → ai；unknown 不写档位（interceptKind 返回空串，不猜）。
	source := interceptSource(ruleID, reason, audits)
	err = d.QueryRow(`
INSERT INTO intercept_pending(rule_id, conversation_id, task_id, agent_name, tool_name, tool_input, status, reason, decided_at, decision_source, decision_kind, audit)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), $9, $10, $11) RETURNING id`,
		ruleIDPtr, convIDPtr, taskIDPtr, agentName, toolName, raw, status, reason, source, interceptKind(source), firstAudit(audits)).Scan(&id)
	return id, err
}

const interceptPendingCols = `id, rule_id, conversation_id, task_id, agent_name, tool_name, tool_input, status, reason, decided_at, created_at, decision_source, decision_kind`

func scanInterceptPending(s interface{ Scan(...any) error }, p *InterceptPending) error {
	return s.Scan(&p.ID, &p.RuleID, &p.ConversationID, &p.TaskID, &p.AgentName,
		&p.ToolName, &p.ToolInput, &p.Status, &p.Reason, &p.DecidedAt, &p.CreatedAt, &p.DecisionSource, &p.DecisionKind)
}

// ListPendingIntercepts returns all unresolved approval requests, newest first.
func (d *DB) ListPendingIntercepts() ([]InterceptPending, error) {
	rows, err := d.Query(`SELECT ` + interceptPendingCols + ` FROM intercept_pending WHERE status='pending' ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterceptPending
	for rows.Next() {
		var p InterceptPending
		if err := scanInterceptPending(rows, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetInterceptPending returns one pending record (nil if absent).
func (d *DB) GetInterceptPending(id int64) (*InterceptPending, error) {
	var p InterceptPending
	err := scanInterceptPending(
		d.QueryRow(`SELECT `+interceptPendingCols+` FROM intercept_pending WHERE id=$1`, id),
		&p,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &p, err
}

// InterceptApprovalRow is intercept_pending enriched with conversation and rule info.
type InterceptApprovalRow struct {
	InterceptPending
	ConvTitle    string `json:"conv_title"`
	ConvAgentKey string `json:"conv_agent_key"`
	RuleName     string `json:"rule_name"`
}

func scanInterceptApprovalRow(rows interface{ Scan(...any) error }, r *InterceptApprovalRow) error {
	return rows.Scan(
		&r.ID, &r.RuleID, &r.ConversationID, &r.TaskID, &r.AgentName,
		&r.ToolName, &r.ToolInput, &r.Status, &r.Reason, &r.DecidedAt, &r.CreatedAt,
		&r.DecisionSource, &r.DecisionKind, &r.ConvTitle, &r.ConvAgentKey, &r.RuleName,
	)
}

// Keep legacy rows without decision_source consistent with their displayed source.
const approvalDecisionSource = `COALESCE(NULLIF(ip.decision_source,''), CASE
 WHEN ip.rule_id IS NOT NULL THEN 'rule'
 WHEN ip.reason LIKE '[模型]%' THEN 'model' ELSE 'unknown' END)`

const approvalRowColumns = `ip.id, ip.rule_id, ip.conversation_id, ip.task_id, ip.agent_name,
       ip.tool_name, ip.tool_input, ip.status, ip.reason, ip.decided_at, ip.created_at, ` + approvalDecisionSource + `,
       ip.decision_kind,
       COALESCE(c.title,'') AS conv_title,
       COALESCE(c.agent_key,'') AS conv_agent_key,
       COALESCE(ir.name,'') AS rule_name`

const approvalRowJoins = `
FROM intercept_pending ip
LEFT JOIN conversations c ON c.id = ip.conversation_id
LEFT JOIN intercept_rules ir ON ir.id = ip.rule_id`

const approvalRowSelect = `SELECT ` + approvalRowColumns + approvalRowJoins
const approvalRowSelectWithAudit = `SELECT ` + approvalRowColumns + `, ip.audit` + approvalRowJoins

// interceptSource 判定一条拦截记录的来源标签。
//
// 三种来源：DB 规则（rule）、模型兜底审批（model）、代码常量短路表
// （shortcircuit）。短路表的判定没有 rule_id（它不是一条 DB 规则），
// 靠 audit 里的 RuleName 前缀识别 —— 前缀是代码常量短路表的约定标记
// （见 guard/shortcircuit.go）。
func interceptSource(ruleID int64, reason string, audits []*InterceptAudit) string {
	if ruleID != 0 {
		return "rule"
	}
	if strings.HasPrefix(reason, "[模型]") {
		return "model"
	}
	if len(audits) > 0 && audits[0] != nil && strings.HasPrefix(audits[0].RuleName, "[代码常量]") {
		return "shortcircuit"
	}
	return "unknown"
}

func firstAudit(audits []*InterceptAudit) any {
	if len(audits) == 0 || audits[0] == nil {
		return nil
	}
	raw, err := json.Marshal(audits[0])
	if err != nil {
		return nil
	}
	return raw
}

// ListInterceptsByStatus 按状态列拦截/审批记录（方案 v3 缺陷 F1——审批历史
// 黑洞的库层补口：resolved 行此前只有 history 入口能翻到）。
// status 为空 ⇒ 等价 ListAllIntercepts 语义（全部，上限 limit）。
func (d *DB) ListInterceptsByStatus(status string, limit int) ([]InterceptApprovalRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := approvalRowSelect
	args := []any{}
	if status != "" {
		q += ` WHERE ip.status=$1`
		args = append(args, status)
	}
	q += fmt.Sprintf(` ORDER BY ip.created_at DESC LIMIT %d`, limit)
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterceptApprovalRow
	for rows.Next() {
		var r InterceptApprovalRow
		if err := scanInterceptApprovalRow(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAllIntercepts returns up to limit intercept_pending rows (newest first)
// joined with conversation and rule info.
func (d *DB) ListAllIntercepts(limit int) ([]InterceptApprovalRow, error) {
	rows, err := d.Query(approvalRowSelect+` ORDER BY ip.created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterceptApprovalRow
	for rows.Next() {
		var r InterceptApprovalRow
		if err := scanInterceptApprovalRow(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountRecentInterceptAsks 统计某 agent 在 since 之后对某工具发起过多少次
// 「待人工审批」的请求。
//
// 只数「真正问过人」的请求：decision_source='shortcircuit'（代码常量短路表
// 发起的那一档）且状态不是 denied（被拒的行从没问过人）。本函数是 A-08 之前的
// 单来源口径，保留给既有调用方；三档口径见 CountRecentInterceptAsksBySource。
//
// 数据源就是 intercept_pending 本身：进程重启不丢，且与审批历史页是同一份数据。
func (d *DB) CountRecentInterceptAsks(agentName, toolName string, since time.Time) (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM intercept_pending
		WHERE agent_name=$1 AND tool_name=$2 AND created_at >= $3
		  AND decision_source='shortcircuit' AND status <> 'denied'`,
		agentName, toolName, since).Scan(&n)
	return n, err
}

// CountRecentInterceptAsksBySource 是 A-08 的三档口径：按 decision_source 分别
// 计数（shortcircuit=短路表 / rule=DB 规则 / model=模型判官），取值以
// intercept_pending 表现有值为准（interceptSource 的产出），不新增魔法值。
// 原单来源函数保留——既有调用方语义不变。
func (d *DB) CountRecentInterceptAsksBySource(agentName, toolName, source string, since time.Time) (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM intercept_pending
		WHERE agent_name=$1 AND tool_name=$2 AND created_at >= $3
		  AND decision_source=$4 AND status <> 'denied'`,
		agentName, toolName, since, source).Scan(&n)
	return n, err
}

// InterceptApprovalFilter combines exact status, decision-source and
// decision-kind (三档口径) filters. Empty fields include all values.
type InterceptApprovalFilter struct {
	Status         string
	DecisionSource string
	DecisionKind   string // human | auto | ai（L-01）；空 = 全部档位
}

// ListAllInterceptsPage returns one 1-based page and the total matching count.
func (d *DB) ListAllInterceptsPage(page, size int, filter InterceptApprovalFilter) ([]InterceptApprovalRow, int, error) {
	return d.listInterceptsPage("", page, size, filter)
}

// ListTaskIntercepts returns all intercept_pending rows for a specific task (newest first).
func (d *DB) ListTaskIntercepts(taskID string) ([]InterceptApprovalRow, error) {
	rows, err := d.Query(approvalRowSelect+` WHERE ip.task_id=$1 ORDER BY ip.created_at DESC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterceptApprovalRow
	for rows.Next() {
		var r InterceptApprovalRow
		if err := scanInterceptApprovalRow(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListTaskInterceptsPage is the paginated variant of ListTaskIntercepts.
func (d *DB) ListTaskInterceptsPage(taskID string, page, size int, filter InterceptApprovalFilter) ([]InterceptApprovalRow, int, error) {
	return d.listInterceptsPage(taskID, page, size, filter)
}

func (d *DB) listInterceptsPage(taskID string, page, size int, filter InterceptApprovalFilter) ([]InterceptApprovalRow, int, error) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	offset := (page - 1) * size

	conditions := []string{}
	args := []any{}
	add := func(column, value string) {
		if value != "" {
			args = append(args, value)
			conditions = append(conditions, column+"=$"+fmt.Sprint(len(args)))
		}
	}
	add("ip.task_id", taskID)
	add("ip.status", filter.Status)
	add(approvalDecisionSource, filter.DecisionSource)
	// 三档口径过滤（L-01）：decision_kind 是落库实值列（写点已三分流+回填兜底），
	// 直接等值过滤；与 decision_source 细分过滤可叠加。
	add("ip.decision_kind", filter.DecisionKind)
	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}
	var total int
	if err := d.QueryRow("SELECT COUNT(*) FROM intercept_pending ip"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limitArg := len(args) + 1
	offsetArg := limitArg + 1
	dataQ := approvalRowSelect + where +
		" ORDER BY ip.created_at DESC, ip.id DESC LIMIT $" + fmt.Sprint(limitArg) +
		" OFFSET $" + fmt.Sprint(offsetArg)
	args = append(args, size, offset)
	rows, err := d.Query(dataQ, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []InterceptApprovalRow{}
	for rows.Next() {
		var r InterceptApprovalRow
		if err := scanInterceptApprovalRow(rows, &r); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}
