package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ConvTokenSummary is one conversation's token total (sum of its kind='result'
// rows) with its profile + created_at, used to merge conversation usage into the
// dashboard's per-profile / daily token stats (which otherwise cover only tasks).
type ConvTokenSummary struct {
	LLMProfileID     *int64 `json:"llm_profile_id"`
	CreatedAt        string `json:"created_at"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
}

// ConversationTokenSummaries returns one row per conversation with its summed
// result-row token usage (0 for conversations with no completed run yet).
func (d *DB) ConversationTokenSummaries() ([]ConvTokenSummary, error) {
	rows, err := d.Query(`
SELECT c.llm_profile_id, c.created_at::text,
       COALESCE(sum(ca.input_tokens),0), COALESCE(sum(ca.output_tokens),0),
       COALESCE(sum(ca.cache_read_tokens),0), COALESCE(sum(ca.cache_write_tokens),0)
FROM conversations c
LEFT JOIN conversation_activities ca ON ca.conversation_id = c.id AND ca.kind = 'result'
GROUP BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConvTokenSummary{}
	for rows.Next() {
		var s ConvTokenSummary
		var pid sql.NullInt64
		if err := rows.Scan(&pid, &s.CreatedAt, &s.InputTokens, &s.OutputTokens, &s.CacheReadTokens, &s.CacheWriteTokens); err != nil {
			return nil, err
		}
		if pid.Valid {
			v := pid.Int64
			s.LLMProfileID = &v
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Conversation is one ChatGPT-style chat thread bound to an agent key. It lives
// independent of the pentest exploration graph — see schema.sql §I.
type Conversation struct {
	ID           int64      `json:"id"`
	AgentKey     string     `json:"agent_key"`
	Title        string     `json:"title"`
	LLMProfileID *int64     `json:"llm_profile_id,omitempty"`
	LLMModel     string     `json:"llm_model"` // E1：会话级模型选择；空=profile 默认
	Pinned       bool       `json:"pinned"`
	PinnedAt     *time.Time `json:"pinned_at,omitempty"`
	SingleLoop   string     `json:"single_loop"` // 0.15.44 #12：'on'=单循环硬锁（剥 spawn_task）；'off'
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// ConversationPatch updates only the fields whose pointers are non-nil.
type ConversationPatch struct {
	Title  *string
	Pinned *bool
}

const convCols = `id, agent_key, title, llm_profile_id, COALESCE(llm_model,''), pinned_at, created_at, updated_at, COALESCE(single_loop,'off')`

func scanConv(row interface{ Scan(...any) error }) (Conversation, error) {
	var c Conversation
	var pinnedAt sql.NullTime
	err := row.Scan(&c.ID, &c.AgentKey, &c.Title, &c.LLMProfileID, &c.LLMModel, &pinnedAt, &c.CreatedAt, &c.UpdatedAt, &c.SingleLoop)
	if pinnedAt.Valid {
		c.Pinned = true
		c.PinnedAt = &pinnedAt.Time
	}
	return c, err
}

// CreateConversation opens a new chat thread for agentKey with an initial title.
// llmProfileID may be nil to use the globally active profile.
// ConversationOrigin 是对话的来源词汇（方案 v3 缺陷 A1）：人发起的进侧边栏，
// 系统跑的不进（回填/列表都按它分）。
const (
	OriginHuman     = "human"      // 人发起（旧对话 / DraftChat 懒创建）
	OriginTrigger   = "trigger"    // P3 触发运行（合并触发/定时/事件）
	OriginSodReview = "sod_review" // SoD 复核线程
	OriginWake      = "wake"       // 会话唤醒 turn 的成员线程
	OriginHall      = "hall"       // 任务大厅（大厅会话 + 成员会话）
)

// CreateConversation 建一条旧对话（origin 默认 human —— 向后兼容）。
func (d *DB) CreateConversation(agentKey, title string, llmProfileID *int64) (*Conversation, error) {
	return d.CreateConversationOf(agentKey, title, llmProfileID, OriginHuman)
}

// CreateConversationOf 建一条带来源标记的对话（A1）：系统对话（trigger/
// sod_review/wake/hall）不进侧边栏、不被回填成正式会话。
func (d *DB) CreateConversationOf(agentKey, title string, llmProfileID *int64, origin string) (*Conversation, error) {
	if origin == "" {
		origin = OriginHuman
	}
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Insert the child without a profile first. The new row is exclusively owned
	// by this transaction before it takes a profile lock, matching DeleteProfile's
	// child-row -> profile-row protocol.
	c, err := scanConv(tx.QueryRow(`
INSERT INTO conversations(agent_key, title, llm_profile_id, origin) VALUES ($1, $2, NULL, $3)
RETURNING `+convCols, agentKey, title, origin))
	if err != nil {
		return nil, err
	}
	if err := lockLLMProfileForReference(tx, llmProfileID); err != nil {
		return nil, err
	}
	if llmProfileID != nil {
		c, err = scanConv(tx.QueryRow(`UPDATE conversations SET llm_profile_id=$2
WHERE id=$1 RETURNING `+convCols, c.ID, llmProfileID))
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &c, nil
}

// UpdateConversationModel 设置（或清空）会话级模型选择（E1）。空串=清除。
// 只在运行期校验（值必须在所选 profile 的 models 列表内），这里不做约束。
func (d *DB) UpdateConversationModel(id int64, model string) error {
	_, err := d.Exec(`UPDATE conversations SET llm_model=NULLIF($2,'') WHERE id=$1`, id, strings.TrimSpace(model))
	return err
}

// ConversationIDsByProfile lists the ids of conversations pinned to a profile.
// The delete handler reads it BEFORE DeleteProfileContext — the delete nulls the
// pin via FK ON DELETE SET NULL — so it can stop in-flight runs and leave a
// trace on each affected thread while the mapping is still known.
func (d *DB) ConversationIDsByProfile(profileID int64) ([]int64, error) {
	rows, err := d.Query(`SELECT id FROM conversations WHERE llm_profile_id=$1 ORDER BY id`, profileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// UpdateConversationProfile sets (or clears) the LLM profile override for a conversation.
func (d *DB) UpdateConversationProfile(id int64, llmProfileID *int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var lockedID int64
	if err := tx.QueryRow(`SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); err != nil {
		if err == sql.ErrNoRows {
			// Preserve the previous UPDATE semantics: an unknown id is a no-op.
			return tx.Commit()
		}
		return err
	}
	if err := lockLLMProfileForReference(tx, llmProfileID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE conversations SET llm_profile_id=$2 WHERE id=$1`, id, llmProfileID); err != nil {
		return err
	}
	return tx.Commit()
}

// ListConversations returns all threads, most-recently-updated first.
func (d *DB) ListConversations() ([]*Conversation, error) {
	rows, err := d.Query(`SELECT ` + convCols + ` FROM conversations
ORDER BY (pinned_at IS NOT NULL) DESC, pinned_at DESC NULLS LAST, updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Conversation{}
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// GetConversation returns one thread (nil, nil if absent).
func (d *DB) GetConversation(id int64) (*Conversation, error) {
	c, err := scanConv(d.QueryRow(`SELECT `+convCols+` FROM conversations WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// UpdateConversation applies a partial title/pin mutation and returns the updated
// row. Pinning an already-pinned conversation preserves its original pin order.
func (d *DB) UpdateConversation(id int64, patch ConversationPatch) (*Conversation, error) {
	c, err := scanConv(d.QueryRow(`UPDATE conversations SET
	title = CASE WHEN $2::boolean THEN $3 ELSE title END,
	pinned_at = CASE
		WHEN $4::boolean IS NULL THEN pinned_at
		WHEN $4::boolean THEN COALESCE(pinned_at, now())
		ELSE NULL
	END
WHERE id=$1
RETURNING `+convCols, id, patch.Title != nil, patch.Title, patch.Pinned))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// RenameConversation sets a thread's title. Kept for automatic first-message
// titles and compatibility with existing callers.
func (d *DB) RenameConversation(id int64, title string) error {
	_, err := d.UpdateConversation(id, ConversationPatch{Title: &title})
	return err
}

// TouchConversation bumps updated_at so the thread floats to the top of the list.
func (d *DB) TouchConversation(id int64) error {
	_, err := d.Exec(`UPDATE conversations SET updated_at=now() WHERE id=$1`, id)
	return err
}

// DeleteConversation removes a thread; its activities cascade via FK.
func (d *DB) DeleteConversation(id int64) error {
	_, err := d.Exec(`DELETE FROM conversations WHERE id=$1`, id)
	return err
}

// DeleteConversations removes existing threads in one statement and returns the
// ids that were actually present. Child activities and trigger runs cascade.
func (d *DB) DeleteConversations(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return []int64{}, nil
	}
	rows, err := d.Query(`DELETE FROM conversations WHERE id=ANY($1::bigint[]) RETURNING id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deleted := make([]int64, 0, len(ids))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	return deleted, rows.Err()
}

// AppendConvActivity records one step of a conversation (human message or an agent
// execution step) and returns its id. Mirrors ExplorationStore.AppendActivity but
// keyed by conversation_id. Reuses the Activity struct (NodeID is ignored here).
func (d *DB) AppendConvActivity(convID int64, a Activity) (int64, error) {
	var id int64
	err := d.QueryRow(`
INSERT INTO conversation_activities(conversation_id, worker, kind, tool, tool_use_id, is_error, summary, detail, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens)
VALUES ($1,NULLIF($2,''),NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),$6,NULLIF($7,''),NULLIF($8,''),$9,$10,$11,$12)
RETURNING id`, convID, utf8Clean(a.Worker), utf8Clean(a.Kind), utf8Clean(a.Tool), utf8Clean(a.ToolUseID), a.IsError,
		utf8Clean(a.Summary), utf8Clean(a.Detail), a.InputTokens, a.OutputTokens, a.CacheReadTokens, a.CacheWriteTokens).Scan(&id)
	return id, err
}

// ConvActivityList returns a conversation's steps after sinceID (exclusive) with
// the summary-only column set (detail is lazy-loaded via ConvActivityDetail).
func (d *DB) ConvActivityList(convID, sinceID int64, limit int) ([]Activity, int64, error) {
	if limit <= 0 {
		limit = 500
	}
	const cols = `id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(summary,''), created_at, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens`
	rows, err := d.Query(`SELECT `+cols+`
FROM conversation_activities WHERE conversation_id=$1 AND id>$2 ORDER BY id LIMIT $3`, convID, sinceID, limit)
	if err != nil {
		return nil, sinceID, err
	}
	defer rows.Close()
	out := []Activity{}
	cursor := sinceID
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.CreatedAt,
			&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens); err != nil {
			return nil, sinceID, err
		}
		if a.ID > cursor {
			cursor = a.ID
		}
		out = append(out, a)
	}
	return out, cursor, rows.Err()
}

// ConvActivityPage returns one page for reverse (newest-first) pagination: up to
// `limit` steps ending before id `before` (exclusive; before<=0 = the latest
// page), returned in ASCENDING id order. hasMore reports whether still-older steps
// exist before the returned window, so the client can stop loading earlier history
// on scroll-up. Summary-only columns (detail is lazy-loaded via ConvActivityDetail).
func (d *DB) ConvActivityPage(convID, before int64, limit int) ([]Activity, bool, error) {
	if limit <= 0 {
		limit = 200
	}
	const cols = `id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(summary,''), created_at, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens`
	// fetch one extra row to detect whether older history remains before this window.
	rows, err := d.Query(`SELECT `+cols+`
FROM conversation_activities
WHERE conversation_id=$1 AND ($2 <= 0 OR id < $2)
ORDER BY id DESC LIMIT $3`, convID, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	desc := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.CreatedAt,
			&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens); err != nil {
			return nil, false, err
		}
		desc = append(desc, a)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	// reverse the newest-first window into ascending id order for display.
	out := make([]Activity, len(desc))
	for i, a := range desc {
		out[len(desc)-1-i] = a
	}
	return out, hasMore, nil
}

// ConvActivityDetail lazily returns the full detail blob for one step.
func (d *DB) ConvActivityDetail(convID, id int64) (string, error) {
	var s sql.NullString
	err := d.QueryRow(`SELECT detail FROM conversation_activities WHERE id=$1 AND conversation_id=$2`, id, convID).Scan(&s)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return s.String, err
}

// AttachConversationToSession 把一条对话挂到会话名下（方案 v3 缺陷 A1 的挂靠步）：
// 带 taskID 的系统对话（触发运行/SoD 复核）挂到任务的绑定会话 ⇒ 变成任务的
// 子记录，在任务详情可回看，不再占侧边栏顶层。幂等（重复挂同值无害）。
func (d *DB) AttachConversationToSession(convID, sessionID int64) error {
	if convID <= 0 || sessionID <= 0 {
		return fmt.Errorf("convID/sessionID 必须为正")
	}
	_, err := d.Exec(`UPDATE conversations SET session_id=$2 WHERE id=$1 AND session_id IS NULL`, convID, sessionID)
	return err
}

// SetConversationTask 写下对话的任务身份（conversations.task_id，TASKCTX-1）：
// 会话→任务身份的直接来源，turn 解析（server 侧 resolveConversationTaskIdentity）
// 优先读它。幂等（重复写同值无副作用）；对话不存在报错。只碰 task_id 一列，
// updated_at 由 trg_conversations_upd 维护。
func (d *DB) SetConversationTask(conversationID, taskID int64) error {
	if conversationID <= 0 || taskID <= 0 {
		return fmt.Errorf("conversationID/taskID 必须为正")
	}
	if err := d.ensureSessionSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`UPDATE conversations SET task_id=$2 WHERE id=$1`, conversationID, taskID)
	if err != nil {
		return fmt.Errorf("写对话任务身份失败: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("对话 %d 不存在", conversationID)
	}
	return nil
}

// ResolveConversationTask 读对话的任务身份（conversations.task_id）：无绑定、
// 对话不存在或任务已（软）删除 ⇒ (0,false,nil)；只有基础设施故障返回 error。
// 软删除过滤与 hall/session 两条历史回落链同口径（都 JOIN tasks.deleted_at IS NULL）。
func (d *DB) ResolveConversationTask(conversationID int64) (taskID int64, ok bool, err error) {
	if conversationID <= 0 {
		return 0, false, nil
	}
	if err := d.ensureSessionSchema(); err != nil {
		return 0, false, err
	}
	var id sql.NullInt64
	err = d.QueryRow(`SELECT c.task_id FROM conversations c
JOIN tasks t ON t.id=c.task_id AND t.deleted_at IS NULL
WHERE c.id=$1 AND c.task_id IS NOT NULL`, conversationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("读对话任务身份失败: %w", err)
	}
	if !id.Valid || id.Int64 <= 0 {
		return 0, false, nil
	}
	return id.Int64, true, nil
}

// ListSystemRuns 是「系统运行」摘要列表（A3）：origin != human 的对话按时间
// 倒序，带步数/来源/任务归属。侧边栏默认折叠，点开看明细。
type SystemRun struct {
	ID        int64     `json:"id"`
	AgentKey  string    `json:"agent_key"`
	Title     string    `json:"title"`
	Origin    string    `json:"origin"`
	TaskID    *int64    `json:"task_id,omitempty"`
	SessionID *int64    `json:"session_id,omitempty"`
	Steps     int64     `json:"steps"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (d *DB) ListSystemRuns(origin string, limit int) ([]SystemRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q := `SELECT c.id, c.agent_key, c.title, c.origin, c.session_id,
COALESCE((SELECT count(*) FROM conversation_activities a WHERE a.conversation_id=c.id),0) AS steps,
c.created_at, c.updated_at
FROM conversations c WHERE c.origin <> 'human'`
	args := []any{}
	if origin != "" {
		q += ` AND c.origin=$1`
		args = append(args, origin)
	}
	q += fmt.Sprintf(` ORDER BY c.id DESC LIMIT %d`, limit)
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SystemRun{}
	for rows.Next() {
		var r SystemRun
		var sessID sql.NullInt64
		if err := rows.Scan(&r.ID, &r.AgentKey, &r.Title, &r.Origin, &sessID, &r.Steps, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		if sessID.Valid {
			v := sessID.Int64
			r.SessionID = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
