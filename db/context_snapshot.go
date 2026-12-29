package db

// 上下文快照（H-12，0.15.209）—— 会话在任何时刻都能回到一个已知的良好状态：
// 误操作、坏压缩、坏路由都有回退点，且每次恢复都有审计记录。
//
// 语义（卡面）：
//   - kind 四类：manual 人工 / auto 每轮自动检查点 / pre_compact 压缩前（强制，
//     无快照不压缩）/ pre_promote 交接前（强制，无快照不交接）；
//   - 快照只增不改、恢复不删恢复点之后的快照（审计链可溯，可再回滚回来）；
//   - 每会话最多 20 个自动快照（kind='auto'），超量删最旧；manual/pre_compact/
//     pre_promote 永不自动删；
//   - 敏感段脱敏在【调用侧】（agent 导出 SanitizeMessages，db 不能 import agent
//     ——环）。本层是纯存储：messages 按调用方给的原样存取。
//
// 与既有「快照类能力」的关系（卡面明示）：SnapshotBizModel 是业务模型快照、
// finding_traffic 证据快照——对象都不是会话上下文，不复用，只新建表。

import (
	"bytes"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

//go:embed schema_context_snapshot.sql
var contextSnapshotSchemaSQL string

// contextSnapshotSchemaReady 记录某个连接已应用过本 DDL。
var contextSnapshotSchemaReady sync.Map

// jsonbNormalize turns arbitrary JSON bytes into what PostgreSQL jsonb accepts.
// Decoding with UseNumber and re-encoding repairs the byte-level defects jsonb
// rejects or silently mangles: invalid UTF-8 and lone surrogate escapes become
// U+FFFD, valid surrogate pairs become real UTF-8, and numbers keep their exact
// literal (no float64 rounding). The result then goes through jsonbClean, which
// removes the \u0000 escapes jsonb refuses. Trailing content after the first
// JSON value and syntactically invalid JSON are errors, so callers can fail
// before touching the database.
func jsonbNormalize(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("JSON 之后存在多余内容")
		}
		return nil, err
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return jsonbClean(out), nil
}

// EnsureContextSnapshotSchema 应用上下文快照 DDL（幂等）。
func (d *DB) EnsureContextSnapshotSchema() error {
	if _, ok := contextSnapshotSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(contextSnapshotSchemaSQL); err != nil {
		return fmt.Errorf("应用上下文快照 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	contextSnapshotSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ContextSnapshot 是一条会话上下文快照。
type ContextSnapshot struct {
	ID            int64           `json:"id"`
	SessionID     string          `json:"session_id"`
	Name          string          `json:"name"`
	Kind          string          `json:"kind"` // manual|auto|pre_compact|pre_promote
	Messages      json.RawMessage `json:"messages"`
	UnlockedTools []string        `json:"unlocked_tools"`
	UsageTokens   int64           `json:"usage_tokens"`
	CreatedBy     string          `json:"created_by"` // human|agent|system
	CreatedAt     time.Time       `json:"created_at"`
}

// SaveContextSnapshot 写快照（只增不改），返回快照 id。messages 应已由调用侧
// 脱敏（SanitizeMessages）；本层不二次判定（存储纯化，差异登记于台账）。
func (d *DB) SaveContextSnapshot(s *ContextSnapshot) (int64, error) {
	if d == nil || s == nil {
		return 0, fmt.Errorf("db/snapshot 为空")
	}
	if err := d.EnsureContextSnapshotSchema(); err != nil {
		return 0, err
	}
	if s.SessionID == "" {
		return 0, fmt.Errorf("session_id 为必填")
	}
	switch s.Kind {
	case "manual", "auto", "pre_compact", "pre_promote":
	default:
		return 0, fmt.Errorf("kind 非法: %q（manual|auto|pre_compact|pre_promote）", s.Kind)
	}
	switch s.CreatedBy {
	case "human", "agent", "system":
	default:
		return 0, fmt.Errorf("created_by 非法: %q（human|agent|system）", s.CreatedBy)
	}
	if len(s.Messages) == 0 {
		s.Messages = json.RawMessage("[]")
	}
	messages, err := jsonbNormalize(s.Messages)
	if err != nil {
		return 0, fmt.Errorf("messages 不是合法 JSON: %w", err)
	}
	unlocked := s.UnlockedTools
	if unlocked == nil {
		unlocked = []string{}
	}
	var id int64
	err = d.QueryRow(
		`INSERT INTO context_snapshots
		   (session_id, name, kind, messages, unlocked_tools, usage_tokens, created_by)
		 VALUES ($1,$2,$3,$4,$5::text[],$6,$7) RETURNING id`,
		s.SessionID, s.Name, s.Kind, messages, marshalStringArray(unlocked), s.UsageTokens, s.CreatedBy,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("写上下文快照失败: %w", err)
	}
	return id, nil
}

// RestoreContextSnapshot 读快照（恢复=按快照重建消息历史+解锁集；本函数只取数，
// 应用回活动会话的入口随 M-03 前端按钮；恢复审计由调用方记录）。
func (d *DB) RestoreContextSnapshot(id int64) (*ContextSnapshot, error) {
	if d == nil {
		return nil, fmt.Errorf("db 为空")
	}
	if err := d.EnsureContextSnapshotSchema(); err != nil {
		return nil, err
	}
	row := d.QueryRow(
		`SELECT id, session_id, name, kind, messages, unlocked_tools::text, usage_tokens, created_by, created_at
		   FROM context_snapshots WHERE id=$1`, id)
	var s ContextSnapshot
	var msgs []byte
	var unlockedRaw string
	err := row.Scan(&s.ID, &s.SessionID, &s.Name, &s.Kind, &msgs, &unlockedRaw, &s.UsageTokens, &s.CreatedBy, &s.CreatedAt)
	if err == nil {
		s.UnlockedTools = parseStringArray(unlockedRaw)
	}
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("快照不存在: %d", id)
	}
	if err != nil {
		return nil, fmt.Errorf("读上下文快照失败: %w", err)
	}
	s.Messages = json.RawMessage(msgs)
	return &s, nil
}

// ListContextSnapshots 列会话快照（created_at DESC；limit<=0 取 100）。
func (d *DB) ListContextSnapshots(sessionID string, limit int) ([]*ContextSnapshot, error) {
	if d == nil {
		return nil, fmt.Errorf("db 为空")
	}
	if err := d.EnsureContextSnapshotSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.Query(
		`SELECT id, session_id, name, kind, usage_tokens, created_by, created_at
		   FROM context_snapshots WHERE session_id=$1
		  ORDER BY created_at DESC, id DESC LIMIT $2`, sessionID, limit)
	if err != nil {
		return nil, fmt.Errorf("列上下文快照失败: %w", err)
	}
	defer rows.Close()
	var out []*ContextSnapshot
	for rows.Next() {
		var s ContextSnapshot
		if err := rows.Scan(&s.ID, &s.SessionID, &s.Name, &s.Kind, &s.UsageTokens, &s.CreatedBy, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// PruneAutoSnapshots 每会话最多保留 20 个自动快照（kind='auto'），超量删最旧；
// manual/pre_compact/pre_promote 永不自动删。
func (d *DB) PruneAutoSnapshots(sessionID string) error {
	if d == nil {
		return fmt.Errorf("db 为空")
	}
	if err := d.EnsureContextSnapshotSchema(); err != nil {
		return err
	}
	_, err := d.Exec(
		`DELETE FROM context_snapshots
		  WHERE session_id=$1 AND kind='auto'
		    AND id NOT IN (
		      SELECT id FROM context_snapshots
		       WHERE session_id=$1 AND kind='auto'
		       ORDER BY created_at DESC, id DESC LIMIT 20
		    )`, sessionID)
	if err != nil {
		return fmt.Errorf("清理自动快照失败: %w", err)
	}
	return nil
}

// parseStringArray 解析 PG text[] 字面量（{a,"b c"} 形态；空串/NULL 返回空表）。
// 工具名不含逗号/引号，这里仍按带引号项解析以保证健壮。
func parseStringArray(raw string) []string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "{")
	raw = strings.TrimSuffix(raw, "}")
	if raw == "" {
		return []string{}
	}
	var out []string
	var cur strings.Builder
	inQuote, escaped := false, false
	flush := func() {
		out = append(out, cur.String())
		cur.Reset()
	}
	for _, r := range raw {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case r == '"':
			inQuote = !inQuote
		case r == ',' && !inQuote:
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}
