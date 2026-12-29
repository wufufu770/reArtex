package db

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrIntentStateConflict marks a failed compare-and-set transition. Callers use
// it to distinguish an expected control race (HTTP 409) from a storage failure.
var ErrIntentStateConflict = errors.New("intent state changed concurrently")

// 锚点写入的两类拒绝。与兄弟单元的 ErrFindingOutOfScope 同一套约定：
// 「目标不存在」与「目标存在但不在范围内」共用一句文案 —— 拒绝本身不该变成
// 一个存在性探测器，否则调用方可以靠「报错文案不同」把别人的资产 id 探出来。
var (
	// ErrAnchorOutOfScope 表示资产不在调用者的任务范围内。
	ErrAnchorOutOfScope = errors.New("资产不存在或不在当前任务范围内")
	// ErrAnchorNoTaskContext 表示锚点写入缺少任务上下文。
	ErrAnchorNoTaskContext = errors.New("缺少任务上下文：写入锚点必须绑定到具体任务")
)

// utf8Clean makes a string safe for a PostgreSQL text column. It (1) replaces
// invalid UTF-8 byte sequences with U+FFFD and (2) strips NUL (0x00) bytes.
// Tool output (nmap/curl/… stdout) can carry raw/truncated bytes that PostgreSQL's
// UTF8 encoding rejects ("invalid byte sequence for encoding UTF8"); without this
// the INSERT fails and the activity record is silently lost. NUL is *valid* UTF-8
// (U+0000) so ToValidUTF8 leaves it in place, yet PostgreSQL text still rejects it
// (SQLSTATE 22021) — so it must be removed separately. JSONB columns need the
// separate jsonbClean below: json.Marshal encodes a NUL as the escape backslash-u-0000,
// which the text-type json accepts but jsonb rejects (SQLSTATE 22P05).
func utf8Clean(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	return strings.ToValidUTF8(s, "�")
}

// jsonbClean makes marshaled JSON safe for a PostgreSQL jsonb column. json.Marshal
// faithfully encodes a NUL byte (U+0000) as the 6-byte escape sequence \u0000; the
// json type stores it, but jsonb rejects it with "unsupported Unicode escape
// sequence" (SQLSTATE 22P05). Captured HTTP/tool bytes can carry NULs, so drop the
// escape — this also covers NULs nested inside json.RawMessage fields, which are
// copied verbatim into the output. Only a *real* escape is stripped: a \u0000 is
// genuine when preceded by an even number of backslashes, so an escaped-backslash
// run such as \\u0000 (the literal text u0000) is left intact.
func jsonbClean(b []byte) []byte {
	if !bytes.Contains(b, []byte("\\u0000")) {
		return b
	}
	out := make([]byte, 0, len(b))
	bs := 0 // consecutive backslashes already emitted before position i
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && bs%2 == 0 && i+5 < len(b) &&
			b[i+1] == 'u' && b[i+2] == '0' && b[i+3] == '0' && b[i+4] == '0' && b[i+5] == '0' {
			i += 5 // skip the whole \u0000
			bs = 0
			continue
		}
		if b[i] == '\\' {
			bs++
		} else {
			bs = 0
		}
		out = append(out, b[i])
	}
	return out
}

// ErrJSONBInvalid marks a payload that is still not writable to a jsonb column
// after CleanJSONB repaired everything it knows how to repair.
var ErrJSONBInvalid = errors.New("jsonb: 载荷清洗后仍不可写")

// CleanJSONB turns raw JSON bytes into what PostgreSQL jsonb accepts, without
// decoding and re-encoding (that would rewrite numbers, whitespace, key order
// and duplicate keys). In order, every step behind a fast path:
//
//  1. invalid UTF-8 → U+FFFD (PostgreSQL's text protocol rejects it, 22021);
//  2. NUL: bare 0x00 bytes first, then real \u0000 escapes with the same
//     even/odd backslash rule as jsonbClean (jsonb rejects the escape, 22P05).
//     The order matters: deleting a bare NUL can join a backslash with a
//     trailing "u0000" into a new escape that then must also be removed;
//  3. lone surrogate escapes \uD800-\uDFFF → \uFFFD (jsonb rejects them);
//     a high surrogate directly followed by a low surrogate is a genuine pair
//     and is kept verbatim; literal text such as \\uD800 is not an escape and
//     is left alone;
//  4. a final syntax check; anything still invalid is ErrJSONBInvalid.
//
// It is idempotent: cleaning a cleaned payload returns it unchanged.
func CleanJSONB(raw []byte) ([]byte, error) {
	out := raw
	if !utf8.Valid(out) {
		out = bytes.ToValidUTF8(out, []byte("\uFFFD"))
	}
	if bytes.IndexByte(out, 0) >= 0 {
		out = bytes.ReplaceAll(out, []byte{0}, nil)
	}
	out = jsonbClean(out)
	if bytes.Contains(out, []byte(`\u`)) {
		out = jsonbFixSurrogates(out)
	}
	if err := json.Unmarshal(out, new(json.RawMessage)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrJSONBInvalid, err)
	}
	return out, nil
}

// jsonbFixSurrogates rewrites lone UTF-16 surrogate escapes to \uFFFD. Pairs
// (\uD800-\uDBFF immediately followed by \uDC00-\uDFFF) are preserved, and the
// even/odd backslash rule keeps literal text such as \\uD800 untouched.
func jsonbFixSurrogates(b []byte) []byte {
	out := make([]byte, 0, len(b))
	bs := 0 // consecutive backslashes already emitted before position i
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && bs%2 == 0 && i+5 < len(b) && b[i+1] == 'u' {
			if cp, ok := jsonHex4(b[i+2 : i+6]); ok && cp >= 0xD800 && cp <= 0xDFFF {
				if cp <= 0xDBFF && i+11 < len(b) && b[i+6] == '\\' && b[i+7] == 'u' {
					if lo, ok := jsonHex4(b[i+8 : i+12]); ok && lo >= 0xDC00 && lo <= 0xDFFF {
						out = append(out, b[i:i+12]...) // genuine pair
						i += 11
						bs = 0
						continue
					}
				}
				out = append(out, `\uFFFD`...)
				i += 5
				bs = 0
				continue
			}
		}
		if b[i] == '\\' {
			bs++
		} else {
			bs = 0
		}
		out = append(out, b[i])
	}
	return out
}

// jsonHex4 parses exactly four hexadecimal digits (either case).
func jsonHex4(b []byte) (int, bool) {
	if len(b) < 4 {
		return 0, false
	}
	v := 0
	for _, c := range b[:4] {
		var d int
		switch {
		case c >= '0' && c <= '9':
			d = int(c - '0')
		case c >= 'a' && c <= 'f':
			d = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = int(c-'A') + 10
		default:
			return 0, false
		}
		v = v*16 + d
	}
	return v, true
}

// Node is a typed reasoning node (= old task_nodes). kind ∈ goal|intent|finding|hint.
type Node struct {
	FindingID     int64           `json:"finding_id,omitempty"` // populated by finding-aware reads; never inferred from ID
	FindingNodeID int64           `json:"finding_node_id,omitempty"`
	TrafficCount  int             `json:"traffic_count,omitempty"`
	ID            int64           `json:"id"`
	Kind          string          `json:"kind"`
	Payload       json.RawMessage `json:"payload"`
	Priority      int             `json:"priority"`
	State         string          `json:"state"`
	Origin        string          `json:"origin,omitempty"`
	Owner         string          `json:"owner,omitempty"`
	BlockedReason string          `json:"blocked_reason,omitempty"`
	DeleteReason  string          `json:"delete_reason,omitempty"` // 仅意图假删除(state='deleted')时非空
	Anchors       []int64         `json:"anchors,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	SourceTaskID  int64           `json:"source_task_id,omitempty"`
	Inherited     bool            `json:"inherited,omitempty"`
}

// Activity is one worker execution step (= old task_activity).
type Activity struct {
	ID        int64           `json:"id"`
	NodeID    *int64          `json:"node_id,omitempty"`
	Worker    string          `json:"worker,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	IsError   bool            `json:"is_error"`
	Summary   string          `json:"summary,omitempty"`
	Detail    string          `json:"-"` // full blob; lazy-loaded, omitted from list payloads
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	// Token usage — set only on the terminal kind='result' record; nil elsewhere.
	InputTokens      *int  `json:"input_tokens,omitempty"`
	OutputTokens     *int  `json:"output_tokens,omitempty"`
	CacheReadTokens  *int  `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int  `json:"cache_write_tokens,omitempty"`
	SourceTaskID     int64 `json:"source_task_id,omitempty"`
	Inherited        bool  `json:"inherited,omitempty"`
	// MainSeg is the main-agent conversation segment (nil for non-mainagent rows;
	// nil/0 == the original session). Lets the UI route a mainagent row to its segment.
	MainSeg *int `json:"main_seg,omitempty"`
}

// TokenUsage is a per-worker token aggregate (TokenStatsByWorker).
type TokenUsage struct {
	Worker           string `json:"worker"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
}

// SessionTokenUsage is the authoritative completed-run total for one task UI
// session. Worker sessions are keyed by intent rather than the reusable work#N
// executor name, so retries and reassignment remain attached to the same row.
type SessionTokenUsage struct {
	Session          string `json:"session"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
}

// DailyTokenBucket is one day's global token aggregate across all tasks.
type DailyTokenBucket struct {
	Day             string `json:"day"` // "YYYY-MM-DD"
	InputTokens     int    `json:"input_tokens"`
	OutputTokens    int    `json:"output_tokens"`
	CacheReadTokens int    `json:"cache_read_tokens"`
}

// TokenDailyAll aggregates token consumption by calendar day (UTC) for the
// past `days` days across all explorations. Only kind='result' rows carry token
// counts (the terminal per-run summary), so there is no double-counting.
func (d *DB) TokenDailyAll(days int) ([]DailyTokenBucket, error) {
	if days <= 0 {
		days = 30
	}
	rows, err := d.Query(`
		SELECT TO_CHAR(DATE_TRUNC('day', created_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD') AS day,
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0)
		FROM activity
		WHERE kind = 'result'
		  AND created_at >= NOW() - ($1 * INTERVAL '1 day')
		GROUP BY day
		ORDER BY day`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyTokenBucket
	for rows.Next() {
		var b DailyTokenBucket
		if err := rows.Scan(&b.Day, &b.InputTokens, &b.OutputTokens, &b.CacheReadTokens); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ExplorationStore is a handle onto one exploration's reasoning graph + activity.
type ExplorationStore struct {
	db    *DB
	expID int64
}

// CreateExploration creates a new exploration root and returns its id.
func (d *DB) CreateExploration(description, goal string) (int64, error) {
	var id int64
	err := d.QueryRow(`INSERT INTO explorations(description, goal) VALUES ($1, $2) RETURNING id`, description, goal).Scan(&id)
	return id, err
}

// Exploration returns a handle bound to an exploration id.
func (d *DB) Exploration(id int64) *ExplorationStore { return &ExplorationStore{db: d, expID: id} }

func (s *ExplorationStore) ID() int64 { return s.expID }

// TaskResourceFields 现读这条探索对应任务的难度和资源模式覆盖。
// 空 execution_mode 表示跟随难度。读失败交给调用方保持原行为，不在这里改写。
func (s *ExplorationStore) TaskResourceFields() (difficulty, executionMode string, err error) {
	if s == nil || s.db == nil {
		return "", "", errors.New("探索存储未装配")
	}
	err = s.db.QueryRow(`SELECT COALESCE(difficulty,'medium'), COALESCE(execution_mode,'')
FROM tasks WHERE exploration_id=$1 AND deleted_at IS NULL
ORDER BY id DESC LIMIT 1`, s.expID).Scan(&difficulty, &executionMode)
	return difficulty, executionMode, err
}

// Root returns the exploration's description and goal.
func (s *ExplorationStore) Root() (description, goal string, err error) {
	var d sql.NullString
	err = s.db.QueryRow(`SELECT description, goal FROM explorations WHERE id=$1`, s.expID).Scan(&d, &goal)
	return d.String, goal, err
}

// AddNode writes a typed reasoning node with optional anchors to asset ids.
func (s *ExplorationStore) AddNode(kind string, payload map[string]any, priority int, state, origin string, anchors []int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := s.insertNodeTx(tx, kind, payload, priority, state, origin, anchors)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// insertNodeTx 是节点写入的事务内内核（AddNode 与 AddIntentInScopeWithCreatorTx
// 共用；调用方持有事务与提交/回滚）。
func (s *ExplorationStore) insertNodeTx(tx *sql.Tx, kind string, payload map[string]any, priority int, state, origin string, anchors []int64) (int64, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	raw, err = CleanJSONB(raw)
	if err != nil {
		return 0, fmt.Errorf("节点 payload 清洗失败: %w", err)
	}
	var id int64
	if err := tx.QueryRow(`
INSERT INTO exploration_nodes(exploration_id, kind, payload, priority, state, origin)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		s.expID, kind, string(raw), priority, state, origin).Scan(&id); err != nil {
		return 0, err
	}
	// ANCHOR-BATCH-1：多条锚点合并为单条 INSERT ... SELECT unnest（同事务内），
	// ON CONFLICT DO NOTHING 幂等语义逐字不变。
	if len(anchors) > 0 {
		if _, err := tx.Exec(`INSERT INTO exploration_anchors(node_id, asset_id)
			SELECT $1, unnest($2::bigint[]) ON CONFLICT DO NOTHING`, id, anchors); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// AddNodeInScope writes a typed reasoning node with optional anchors, but only
// after every anchored asset has been judged inside the caller's scope.
//
// 这是 agent / 子任务可达的那条节点写路径。AddNode 本身是宿主/UI 的显式入口
// （平台操作者可信），它不判范围；agent 能用的只有本函数。
//
// 为什么锚点写入前必须判范围（而不只是读侧过滤）：
//   - 锚点既是血缘，也是【范围读的授权边】：一个节点只有在它锚定的每一个资产都
//     落在调用者范围内时才可见（见 scopedNodeVisibility）。所以把范围外的资产
//     锚上去，等于让本任务自己的这个节点在范围读里整体消失（半截保留才是泄露）。
//   - 范围外的资产 id 一旦落进共享图，它就成了图里的一个可被别处读到的引用。
//
// 拒绝策略与 AnchorInScope / RecordFindingTx 完全一致：整单拒绝（一个字节都不写），
// 错误文案不区分「不存在」与「不在范围内」，因此拒绝不构成存在性探测器。
//
// 没有任务上下文（taskID<=0）而又要写锚点 ⇒ ErrAnchorNoTaskContext：没有授权边
// 就不能建边，也绝不退回「全局资产池」。不写锚点（anchors 为空）的节点不受影响
// —— 它不指向任何资产（例如 goal 节点），判范围对它没有意义。
//
// Idempotent（锚点写入本身幂等）。
func (s *ExplorationStore) AddNodeInScope(taskID int64, kind string, payload map[string]any, priority int, state, origin string, anchors []int64) (int64, error) {
	if len(anchors) > 0 {
		if taskID <= 0 {
			return 0, ErrAnchorNoTaskContext
		}
		if err := s.db.anchorAssetsInScope(taskID, anchors); err != nil {
			return 0, err
		}
	}
	return s.AddNode(kind, payload, priority, state, origin, anchors)
}

// AddIntent is a convenience: an open intent.
//
// ⚠️ 这是【宿主/UI 的显式入口】：它不判锚点范围。agent / 子任务可达的那条写路径
// 必须用 AddIntentInScope（锚点先判范围，见该函数的说明）。
func (s *ExplorationStore) AddIntent(payload map[string]any, priority int, anchors []int64, origin string) (int64, error) {
	if origin == "" {
		origin = "planner"
	}
	return s.AddNode("intent", payload, priority, "open", origin, anchors)
}

// AddIntentInScope is AddIntent 的 agent 可达版本：锚点先判范围，越界即整单拒绝。
func (s *ExplorationStore) AddIntentInScope(taskID int64, payload map[string]any, priority int, anchors []int64, origin string) (int64, error) {
	if origin == "" {
		origin = "planner"
	}
	return s.AddNodeInScope(taskID, "intent", payload, priority, "open", origin, anchors)
}

// NormalizeIntentSummary 归一化意图摘要，供去重比较。
//
// 为什么必须归一化：两个成员各自注意到同一个线索时，用词与空白几乎不可能逐字相同
// （"Test  SQL Injection  in /api/user" vs "test sql injection in /api/user"）。
// 不归一化的话，去重只在【逐字相同】时生效 —— 而逐字相同恰恰是最不可能发生的那种。
//
// 口径：转小写 + 首尾空白裁掉 + 连续空白折叠成单个空格。
//
// 为什么是代码常量（而不是配置项）：归一化口径变了 = 去重的判定变了，
// 属于安全边界的语义，必须写在代码里。
func NormalizeIntentSummary(summary string) string {
	s := strings.ToLower(strings.TrimSpace(summary))
	s = strings.Join(strings.Fields(s), " ")
	return s
}

// FindOpenIntentBySummary 找出本任务里与给定摘要（归一化后）相同的 open 意图。
//
// 它是成员意图的去重探针：两个成员各自注意到同一个线索，是自治变成重复劳动的
// 最常见方式 —— 没有这道闸门，frontier 会被同一条线索的多个副本淹掉，
// 规划者的主路线被挤到后面。
//
// 为什么比较【归一化后】的摘要：见 NormalizeIntentSummary。
//
// 为什么 SQL 粗筛 + Go 复核两道：SQL 侧用与 Go 侧同一套口径做粗筛（去空白 + 小写），
// 它是【超集】（宁可多给候选，不会漏）；Go 侧再用 NormalizeIntentSummary 复核原始
// 摘要，判定只在这一处 —— 两端口径漂移时最多多扫几行，不会漏判。
func (s *ExplorationStore) FindOpenIntentBySummary(summary string) (int64, bool, error) {
	norm := NormalizeIntentSummary(summary)
	if norm == "" {
		return 0, false, nil
	}
	rows, err := s.db.Query(`
SELECT id, coalesce(payload->>'summary','') FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='open'
  AND regexp_replace(lower(coalesce(payload->>'summary','')), '[[:space:]]+', '', 'g') = $2
ORDER BY id ASC`, s.expID, strings.ReplaceAll(norm, " ", ""))
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return 0, false, err
		}
		if NormalizeIntentSummary(raw) == norm {
			return id, true, nil
		}
	}
	return 0, false, rows.Err()
}

// ActiveIntentSummary 是一条【在途意图】的轻量候选行（id + 摘要 + 状态），
// 供 planner 的同语义去重/重派上限闸门在 Go 侧做归一化比对。
type ActiveIntentSummary struct {
	ID      int64
	Summary string
	State   string
}

// ListActiveIntentSummaries 取本探索图内全部在途意图（state IN open/running/paused）
// 的 id / 原始摘要 / 状态。
//
// 为什么不在 SQL 里做 lower()/regexp_replace/ILIKE：PG 的 lower()/正则字符类受
// locale/ctype 影响，同一条摘要在不同部署上可能粗筛出不同结果；这里只按结构化
// 条件取候选，归一化与精确相等判定全部交给 Go 侧 NormalizeIntentSummary，消除
// locale 依赖（候选量级是单探索图的在途意图数，扫描成本可控）。
//
// 状态范围刻意包含 paused（与 HasActiveIntent 只数 open/running 的口径不同：
// paused 意图仍可恢复，继续派同语义会叠加重复劳动）；done/stopped/deleted 等
// 终态不在候选里。
func (s *ExplorationStore) ListActiveIntentSummaries() ([]ActiveIntentSummary, error) {
	rows, err := s.db.Query(`
SELECT id, coalesce(payload->>'summary',''), state FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running','paused')
ORDER BY id ASC`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActiveIntentSummary
	for rows.Next() {
		var row ActiveIntentSummary
		if err := rows.Scan(&row.ID, &row.Summary, &row.State); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// HasActiveEdgeIntent 报本探索图上是否还有【在飞的偏锋假设意图】（payload 带
// edge_cell 键且 state ∈ open/running/paused）。
//
// 0.15.53 停滞熔断的在飞守卫：假设还在 worker 手里验证 ⇒ 判据在等结果，
// 不是停滞——停滞计数不得在在飞窗口累积（否则格点全部下发、验证未归的
// 空窗期会被 criterion_stalled 误杀）。
func (s *ExplorationStore) HasActiveEdgeIntent() (bool, error) {
	var one int
	err := s.db.QueryRow(`
SELECT 1 FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running','paused')
  AND payload ? 'edge_cell' LIMIT 1`, s.expID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// HasActiveEdgeCellIntent 报某个格点是否有【在飞的假设意图】（payload
// edge_cell=cellID 且 state ∈ open/running/paused），返回其意图 id。
//
// 0.15.54 下发门：同格点同时只允许一条假设在飞——复投必须等上一条验证落定。
// 此前没有这道门，控制器对着还在飞的格点连投，尝试数被瞬间烧到封顶、格点全被
// 判 disproven（实测 task 6 一轮下来 20 格全灭，判据成色全失）。
func (s *ExplorationStore) HasActiveEdgeCellIntent(cellID string) (int64, bool, error) {
	if strings.TrimSpace(cellID) == "" {
		return 0, false, nil
	}
	var id int64
	err := s.db.QueryRow(`
SELECT id FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running','paused')
  AND payload->>'edge_cell' = $2 LIMIT 1`, s.expID, cellID).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// CountActiveIntents 数本探索图的【在途意图】（state ∈ open/running/paused）。
// 0.15.55 软截止收尾完成（意图清零）的判据口径。
func (s *ExplorationStore) CountActiveIntents() (int, error) {
	var n int
	err := s.db.QueryRow(`
SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running','paused')`, s.expID).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// CountOpenIntentsByCreator 数这个创建者名下【在途】（state='open'）的意图条数。
//
// 创建者存在 payload->>'created_by'（不是 owner：owner 是【归属】，
// ClaimIntent 认领时把它覆盖成认领者的名字，创建者与归属是两件事）。
//
// 「在途」= open：意图被认领（running）或收尾（done）之后就不再占用配额 ——
// 配额限的是【同时挂着多少条没接手的提案】，不是历史累计。
func (s *ExplorationStore) CountOpenIntentsByCreator(creator string) (int, error) {
	if creator == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRow(`
SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='open'
  AND payload->>'created_by' = $2`, s.expID, creator).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// markIntentCreator 把创建者写进 payload，返回同一个 map。
//
// 为什么创建者不写进 owner 列：owner 是归属，ClaimIntent 认领时把它写成认领者的
// 名字（work#N）—— 创建者被覆盖之后就查不出「这条意图是谁提的」，配额也就无从算起。
//
// 为什么不复制一份 map：payload 由调用方现造、随即被序列化进节点，就地写最少一次分配；
// 复制反而会让「写完之后 payload 里有没有 created_by」在两处行为不一致。
func markIntentCreator(payload map[string]any, creator string) map[string]any {
	if creator != "" {
		payload["created_by"] = creator
	}
	return payload
}

// AddIntentWithCreator 写一条 open 意图，并记录创建者。
//
// ⚠️ 这是【宿主/UI 的显式入口】：与 AddIntent 同一套语义（不判锚点范围）。
// agent / 子任务可达的那条写路径必须用 AddIntentInScopeWithCreator
// （锚点先判范围，见该函数的说明）—— 否则范围外资产 id 会落进共享图。
func (s *ExplorationStore) AddIntentWithCreator(payload map[string]any, priority int, anchors []int64, origin, creator string) (int64, error) {
	return s.AddIntent(markIntentCreator(payload, creator), priority, anchors, origin)
}

// AddIntentInScopeWithCreator 是 AddIntentWithCreator 的 agent 可达版本：
// 锚点先判范围（共享判定），越界即整单拒绝；创建者记在 payload->>'created_by'。
func (s *ExplorationStore) AddIntentInScopeWithCreator(taskID int64, payload map[string]any, priority int, anchors []int64, origin, creator string) (int64, error) {
	return s.AddIntentInScope(taskID, markIntentCreator(payload, creator), priority, anchors, origin)
}

// AddIntentInScopeWithCreatorTx 是 AddIntentInScopeWithCreator 的事务内版本：
// 复用调用方事务写入意图与锚点（与格点下发记账同事务提交/回滚）。
//
// 前置条件：调用方必须在 Begin 之前完成锚点范围判定（CheckAnchorsInScope）——
// 范围判定走独立连接池，不能在持有写事务时再取连接（连接池自锁风险）。这里
// 只保留「有锚点必须有任务上下文」这一条不依赖池的校验。
func (s *ExplorationStore) AddIntentInScopeWithCreatorTx(tx *sql.Tx, taskID int64, payload map[string]any, priority int, anchors []int64, origin, creator string) (int64, error) {
	if tx == nil {
		return 0, fmt.Errorf("add intent tx: nil tx")
	}
	if origin == "" {
		origin = "planner"
	}
	if len(anchors) > 0 && taskID <= 0 {
		return 0, ErrAnchorNoTaskContext
	}
	return s.insertNodeTx(tx, "intent", markIntentCreator(payload, creator), priority, "open", origin, anchors)
}

// CheckAnchorsInScope 暴露锚点范围判定，供事务化写路径在 Begin 之前预检
// （判定走独立连接池；成功返回 nil，越界/无任务上下文/不存在均为拒绝）。
func (s *ExplorationStore) CheckAnchorsInScope(taskID int64, anchors []int64) error {
	if len(anchors) == 0 {
		return nil
	}
	if taskID <= 0 {
		return ErrAnchorNoTaskContext
	}
	return s.db.anchorAssetsInScope(taskID, anchors)
}

// HasActiveEdgeCellIntentTx 是 HasActiveEdgeCellIntent 的事务内版本（下发事务
// 锁住格点行后复检，堵住「两个并发下发都过了早期门」的窗口）。
func (s *ExplorationStore) HasActiveEdgeCellIntentTx(tx *sql.Tx, cellID string) (int64, bool, error) {
	if tx == nil {
		return 0, false, nil
	}
	if strings.TrimSpace(cellID) == "" {
		return 0, false, nil
	}
	var id int64
	err := tx.QueryRow(`
SELECT id FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running','paused')
  AND payload->>'edge_cell' = $2 LIMIT 1`, s.expID, cellID).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// AddGoal writes a goal node (state open).
func (s *ExplorationStore) AddGoal(payload map[string]any, origin string) (int64, error) {
	return s.AddNode("goal", payload, 0, "open", origin, nil)
}

// OriginFactID returns this exploration's root fact id — the KindFact node with
// state='origin' seeded at task creation (the task root). Every intent traces
// back to it. Returns 0 (no error) when none exists (legacy explorations created
// under the old 'begin' root, or none yet).
func (s *ExplorationStore) OriginFactID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM exploration_nodes WHERE exploration_id=$1 AND kind='fact' AND state='origin' ORDER BY id LIMIT 1`, s.expID).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

// Anchor records a node→asset reference edge (many-to-many): it captures which
// assets an exploration node touched, as lineage/provenance. The asset graph
// itself stays global and shared — but anchoring is ALSO the authorization edge
// of the scoped graph read: a node reaches a caller only when every asset it is
// anchored to is inside that caller's scope (see ListByKindScoped /
// scopedNodeVisibility). So an anchored node that touches an out-of-scope asset
// is filtered out, and a node with no anchors at all is invisible to a scoped
// read (fail-closed) — "touched nothing" cannot be shown to mean "touched
// nothing out of scope".
//
// ⚠️ 这是【宿主/UI 的显式入口】（平台操作者可信）：它【不做范围判定】。agent /
// 子任务可达的写路径一律走 AnchorInScope —— 范围外的资产一旦被锚定，既把别人的
// 资产 id 写进共享图，也会让本任务自己的节点在范围读里整体消失。
//
// Idempotent.
func (s *ExplorationStore) Anchor(nodeID, assetID int64) error {
	if nodeID <= 0 || assetID <= 0 {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO exploration_anchors(node_id, asset_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, nodeID, assetID)
	return err
}

// AnchorInScope records a node→asset edge, but only when the asset is inside
// the caller's scope —— 这是 agent 可达的那条锚点写路径。
//
// 范围判定只走平台唯一的判定入口（AssetStore.ScopedAssetIDs → ScopeFragmentFor），
// 这里不重写任何范围 SQL：范围规则只有一处，工具面与平台 API 面不会漂移。
//
// 拒绝策略：整条边不写，返回 ErrAnchorOutOfScope。为什么不是「跳过这一个越界
// 资产、其余照写」：同一个越界 id 会同时落进 findings.asset_ids 与推送事件的
// payload，逐处过滤漏一处就是泄露；不写则零泄露。错误文案不区分「不存在」与
// 「不在范围内」，因此拒绝不构成存在性探测器（与 ErrFindingOutOfScope 同一套
// 约定）。
//
// 没有任务上下文（taskID<=0）⇒ 没有授权边 ⇒ 一律不写（ErrAnchorNoTaskContext）：
// 没有边可判时不能退回到「全局资产池」那种无边界的行为。
//
// Idempotent.
func (s *ExplorationStore) AnchorInScope(taskID, nodeID, assetID int64) error {
	if taskID <= 0 {
		return ErrAnchorNoTaskContext
	}
	if nodeID <= 0 || assetID <= 0 {
		return nil
	}
	if err := s.db.anchorAssetsInScope(taskID, []int64{assetID}); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO exploration_anchors(node_id, asset_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, nodeID, assetID)
	return err
}

// anchorAssetsInScope 判定这组资产 id 是否【全部】落在 taskID 的范围内。
//
// 判定只走平台唯一的范围入口（AssetStore.ScopedAssetIDs）：范围内 ⇒ nil；
// 任何一个 id 不在范围内（或根本不存在）⇒ ErrAnchorOutOfScope。
//
// 「不存在」与「不在范围内」返回同一个错误：拒绝不能变成存在性探测器 ——
// 否则调用方可以靠「报错文案不同」把别人的资产 id 一个个探出来。
func (d *DB) anchorAssetsInScope(taskID int64, assetIDs []int64) error {
	if len(assetIDs) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(assetIDs))
	seen := make(map[int64]bool, len(assetIDs))
	for _, id := range assetIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	allowed, err := d.Assets().ScopedAssetIDs(taskID, ids)
	if err != nil {
		return err
	}
	if len(allowed) != len(ids) {
		return ErrAnchorOutOfScope
	}
	return nil
}

// Link adds a typed exploration edge (idempotent).
func (s *ExplorationStore) Link(from int64, rel string, to int64) error {
	_, err := s.db.Exec(`
INSERT INTO exploration_edges(exploration_id, src_id, rel, dst_id) VALUES ($1,$2,$3,$4)
ON CONFLICT (exploration_id, src_id, rel, dst_id) DO NOTHING`, s.expID, from, rel, to)
	return err
}

// SetNodeState updates any node's state (never deletes). content_version bumps
// so a folded member's state flip invalidates its digest's cached body (§5.3).
func (s *ExplorationStore) SetNodeState(id int64, state string) error {
	_, err := s.db.Exec(`UPDATE exploration_nodes SET state=$1, blocked_reason=NULL, content_version=content_version+1 WHERE id=$2 AND exploration_id=$3`, state, id, s.expID)
	return err
}

// StopNonTerminalIntentsReturning 任务收尾时把残留的非终态意图（open/blocked）
// 一次原子 UPDATE 置 stopped，并用 RETURNING id 拿到被清理的意图 id，供调用方
// 逐条 fan-out 终态侧效（DAG 镜像 / 格点回写等）。旧 StopNonTerminalIntents
// 变薄包装保留原签名/返回类型。
func (s *ExplorationStore) StopNonTerminalIntentsReturning(reason string) ([]int64, error) {
	rows, err := s.db.Query(`UPDATE exploration_nodes SET state='stopped', blocked_reason=$2, content_version=content_version+1, completed_at=now()
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','blocked')
RETURNING id`, s.expID, reason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// StopNonTerminalIntents 任务收尾时把残留的非终态意图统一置 stopped（方案 v9
// 批次1⑦：终态必须是终态——done 任务不再携带 open/blocked 尾巴污染监督快照
// 与 rerun 队列）。返回清理条数。
func (s *ExplorationStore) StopNonTerminalIntents(reason string) (int64, error) {
	ids, err := s.StopNonTerminalIntentsReturning(reason)
	return int64(len(ids)), err
}

// UpdateGoalPayload rewrites a goal node's text (and optional vulnclass).
// scoped to kind='goal' so it can never mutate an intent/fact by id. Returns an
// error if no such goal exists in this exploration.
//
// 其它 payload 键保留：判定标准 criteria、达成时写入的 evidence_id / evidence_reason
// 不能因为改了一句话就被整包替换抹掉。vulnclass 传空则删掉该键（与旧行为一致）。
func (s *ExplorationStore) UpdateGoalPayload(id int64, text, vulnclass string) error {
	var raw []byte
	err := s.db.QueryRow(`SELECT payload FROM exploration_nodes WHERE id=$1 AND exploration_id=$2 AND kind='goal'`, id, s.expID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("目标不存在")
	}
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			return fmt.Errorf("目标 payload 无法解析: %w", err)
		}
	}
	payload["text"] = text
	if strings.TrimSpace(vulnclass) != "" {
		payload["vulnclass"] = strings.TrimSpace(vulnclass)
	} else {
		delete(payload, "vulnclass")
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	out, err = CleanJSONB(out)
	if err != nil {
		return fmt.Errorf("目标 payload 清洗失败: %w", err)
	}
	res, err := s.db.Exec(`UPDATE exploration_nodes SET payload=$1 WHERE id=$2 AND exploration_id=$3 AND kind='goal'`, string(out), id, s.expID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查目标更新影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("目标不存在")
	}
	return nil
}

// UnmetGoalReason 是「还没达成」的固定原因。查询只返回状态不是 met、也不是 abandoned 的目标。
const UnmetGoalReason = "未标记达成（met），也未放弃（abandoned）"

// UnmetGoal 是一条收尾时仍未达成的目标。Text / Criteria 来自 goal 节点 payload。
// Reason 不落库，每次查询填同一句，避免调用方各写各的。
type UnmetGoal struct {
	NodeID   int64  `json:"node_id"`
	Text     string `json:"text"`
	Criteria string `json:"criteria"`
	Reason   string `json:"reason"`
}

// UnmetGoals 返回这个探索里还没了结的目标（kind=goal 且 state 不是 met / abandoned）。
// 没有未达成目标时返回空切片，不是 nil。不存在的探索也是空切片。
func (d *DB) UnmetGoals(explorationID int64) ([]UnmetGoal, error) {
	rows, err := d.Query(`
SELECT id, COALESCE(payload->>'text',''), COALESCE(payload->>'criteria','')
FROM exploration_nodes
WHERE exploration_id=$1 AND kind='goal' AND state NOT IN ('met','abandoned')
ORDER BY id`, explorationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UnmetGoal, 0)
	for rows.Next() {
		var g UnmetGoal
		if err := rows.Scan(&g.NodeID, &g.Text, &g.Criteria); err != nil {
			return nil, err
		}
		g.Reason = UnmetGoalReason
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UnmetGoalsByTask 按任务读未达成目标。任务不存在或已删除时返回 sql.ErrNoRows。
func (d *DB) UnmetGoalsByTask(taskID int64) ([]UnmetGoal, error) {
	var expID int64
	err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&expID)
	if err != nil {
		return nil, err
	}
	return d.UnmetGoals(expID)
}

// MarkGoalMet 把本探索的一条目标标成 met，并把证据节点 id 和理由写进 payload。
// evidenceID 是 fact 或 finding 的探索节点 id（与 prove_goal 的 evidence_id 同一口径），不是 findings 表主键。
// 不存在、不是 goal、或不属于本探索时返回错误，不改任何行。
func (s *ExplorationStore) MarkGoalMet(goalID, evidenceID int64, reason string) error {
	if goalID <= 0 || evidenceID <= 0 {
		return fmt.Errorf("goal_id 和 evidence_id 必填")
	}
	res, err := s.db.Exec(`
UPDATE exploration_nodes
SET state='met',
    payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('evidence_id', $1::bigint, 'evidence_reason', $2::text),
    content_version = content_version + 1,
    blocked_reason = NULL
WHERE id=$3 AND exploration_id=$4 AND kind='goal'`, evidenceID, strings.TrimSpace(reason), goalID, s.expID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查目标达成更新影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("目标不存在")
	}
	return nil
}

// SetGoalBlockedReason 标记/解除一个 goal 的「不可达原因」（G3-a，0.18.59）。
// blocked_reason 是 kind 无关的通用列；这里只动 kind='goal' 且 state='open' 的行，
// 不会触碰意图（意图侧 SQL 全带 kind='intent' 约束，不会被误解锁/误读）。
// reason 去空白后为空 ⇒ 写 NULL（解除标记）；非空 ⇒ 写该值。
// 不改 state、不碰 completed_at；content_version 自增（与既有写路径同口径，
// digest 缓存失效）。不存在 / 不是 goal / 不在本探索 / 非 open 状态 ⇒ 报错不改行。
func (s *ExplorationStore) SetGoalBlockedReason(goalID int64, reason string) error {
	if goalID <= 0 {
		return fmt.Errorf("目标不存在或不是 open 状态")
	}
	var val any
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		val = trimmed
	}
	res, err := s.db.Exec(`
UPDATE exploration_nodes
SET blocked_reason = $1,
    content_version = content_version + 1
WHERE id=$2 AND exploration_id=$3 AND kind='goal' AND state='open'`, val, goalID, s.expID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查目标阻塞原因更新影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("目标不存在或不是 open 状态")
	}
	return nil
}

// DeleteGoal hard-deletes a goal node; scoped to kind='goal' so it can never drop
// an intent/fact by id. The edges (spawns) and anchors reference it with ON DELETE
// CASCADE, so they go with it; activity.node_id is ON DELETE SET NULL. Returns an
// error if no such goal exists in this exploration.
func (s *ExplorationStore) DeleteGoal(id int64) error {
	res, err := s.db.Exec(`DELETE FROM exploration_nodes WHERE id=$1 AND exploration_id=$2 AND kind='goal'`, id, s.expID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查目标删除影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("目标不存在")
	}
	return nil
}

// SetIntentState updates an intent node's state.
// ResetRunningIntents returns any intent left in 'running' back to 'open' so it
// is re-claimed. Called on startup: a 'running' intent with no live worker (a
// backend restart or crashed worker goroutine left it stuck) would otherwise spin
// forever in the UI. Workers resume from their transcript, so reopening is safe.
func (s *ExplorationStore) ResetRunningIntents() (int64, error) {
	res, err := s.db.Exec(`UPDATE exploration_nodes SET state='open', completed_at=NULL, blocked_reason=NULL
WHERE exploration_id=$1 AND kind='intent' AND state='running'`, s.expID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取重置 running 意图影响行数: %w", err)
	}
	return n, nil
}

// ReopenIntent flips ONE not-successfully-finished intent (blocked/exhausted/stopped)
// back to 'open' so a worker re-claims it (graph writes it already produced stay).
// The worker resumes from its prior LLM transcript instead of restarting from scratch.
// done/open/running are left untouched. Returns whether a row changed. Used by "重跑".
func (s *ExplorationStore) ReopenIntent(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE exploration_nodes
SET state='open', completed_at=NULL, blocked_reason=NULL
WHERE id=$1 AND exploration_id=$2 AND kind='intent'
  AND state IN ('blocked','exhausted','stopped')`, id, s.expID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取重开意图影响行数: %w", err)
	}
	return n > 0, nil
}

// ReopenBlockedIntents flips EVERY 'blocked' intent in this exploration back to 'open'
// (batch rerun after e.g. an LLM/network outage that blocked many at once). Returns the
// number reopened. Workers resume from their transcripts; kept graph writes remain.
func (s *ExplorationStore) ReopenBlockedIntents() (int64, error) {
	res, err := s.db.Exec(`UPDATE exploration_nodes SET state='open', completed_at=NULL, blocked_reason=NULL
WHERE exploration_id=$1 AND kind='intent' AND state='blocked'`, s.expID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取批量重开意图影响行数: %w", err)
	}
	return n, nil
}

// CountIntentsInState counts intent nodes in one state (方案 v9.2 §3.5-F1：
// 任务 resume 时统计 blocked 意图数，让 UI 提示「是否一并重跑」——否则恢复后
// planner 只派新方向、blocked 尾巴原地不动，任务看似在跑实则空转）。
func (s *ExplorationStore) CountIntentsInState(state string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state=$2`, s.expID, state).Scan(&n)
	return n, err
}

// IntentState reads one intent node's current state (F2 finalize 幂等读回用).
func (s *ExplorationStore) IntentState(id int64) (string, error) {
	var state string
	err := s.db.QueryRow(`SELECT state FROM exploration_nodes
WHERE id=$1 AND exploration_id=$2 AND kind='intent'`, id, s.expID).Scan(&state)
	return state, err
}

// IntentSettlementMeta 是意图结算所需的只读元数据：状态、认领计数（幂等键
// intent_attempts）与所挂偏锋格点。
type IntentSettlementMeta struct {
	IntentID int64
	State    string
	Attempts int
	EdgeCell string
}

// IntentSettlementMeta 读一条意图的结算元数据（不存在返回 nil, nil）。
func (s *ExplorationStore) IntentSettlementMeta(id int64) (*IntentSettlementMeta, error) {
	m := &IntentSettlementMeta{IntentID: id}
	err := s.db.QueryRow(`SELECT state, attempts, COALESCE(payload->>'edge_cell','')
FROM exploration_nodes WHERE id=$1 AND exploration_id=$2 AND kind='intent'`, id, s.expID).
		Scan(&m.State, &m.Attempts, &m.EdgeCell)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (s *ExplorationStore) SetIntentState(id int64, state string) error {
	// terminal states stamp completed_at; reopening (back to open/running) clears it.
	terminal := state == "done" || state == "blocked" || state == "exhausted" || state == "stopped"
	_, err := s.db.Exec(`UPDATE exploration_nodes
SET state=$1, blocked_reason=NULL, content_version=content_version+1, completed_at = CASE WHEN $4 THEN now() ELSE NULL END,
    outcomes = CASE WHEN $4 THEN COALESCE(outcomes,'[]'::jsonb) || jsonb_build_array($1::text) ELSE outcomes END
WHERE id=$2 AND exploration_id=$3 AND kind='intent'`, state, id, s.expID, terminal)
	return err
}

// CompareAndSetIntentState transitions one local intent only when its current
// state still matches expected. It is the state boundary used by pause/resume and
// worker settlement, so a stale API read cannot overwrite a concurrent finish.
// 状态跃迁与 EventIntentStateChanged 入队在同事务完成（事件落库 = 状态已提交）。
func (s *ExplorationStore) CompareAndSetIntentState(id int64, expected, state string) (bool, error) {
	return s.compareAndSetIntentState(id, expected, state, "", false)
}

// IntentContentVersion 返回意图行的 content_version（每次 CAS 状态迁移严格 +1）。
// 用作自愈 requeue 的「结算纪元」：同一次结算的重复回调命中同一版本，
// 而新一轮 open→running→blocked 结算必得更高版本，避免 RATE_LIMITED（不计
// retries_used）路径下幂等键塌缩、二次真实限流被误判为重复结算。
func (s *ExplorationStore) IntentContentVersion(nodeID int64) (int64, error) {
	var v int64
	err := s.db.QueryRow(`SELECT content_version FROM exploration_nodes
WHERE id=$1 AND exploration_id=$2 AND kind='intent'`, nodeID, s.expID).Scan(&v)
	return v, err
}

// CompareAndSetIntentStateOwned 与 CompareAndSetIntentState 同语义，但额外要求
// 认领归属未变（claimed_by IS NOT DISTINCT FROM owner）——B2（0.18.9）。
//
// 为什么需要它：意图被回收器 CAS 回 open、再被另一个 worker 认领后，state 又是
// running，只比 state 的 CAS 仍会命中——旧 worker 的「running → done」会把新主人
// 的意图改写掉（终态写错人，产出与状态对不上）。归属条件让「谁认领谁结算」成为
// 状态边界的一部分。
//
// owner 为空串时只匹配 claimed_by IS NULL 的行（严格等价，**不做**「空 = 不校验」）：
// 免得调用方把「没传 owner」误当成放行。不经过认领的路径（detached 人工消息、调度器
// 租约回收、pause/resume API、自愈、治理重开）继续用无归属版本。
//
// 已知残留：同一 worker 名字在回收后重新认领同一条意图时 claimed_by 不变，旧
// goroutine 的结算仍会命中——本卡只闭合「换了主人」这一面（见 CHANGELOG 差异登记）。
func (s *ExplorationStore) CompareAndSetIntentStateOwned(id int64, expected, state, owner string) (bool, error) {
	return s.compareAndSetIntentState(id, expected, state, owner, true)
}

// compareAndSetIntentState 是两条 CAS 入口的共同实现：UPDATE + 同事务
// EnqueueEventTx 原子提交。event_id 由 (node_id, 新 content_version) 确定性
// 构成——同一跃迁重试幂等，而重开后再次发生相同 from→to 也不会撞去重键。
// 事件经 EnqueueEventTx 强制走 SanitizeEventPayload / CleanJSONB，绝不写
// audit_events（后者是独立的安全判定哈希链）。
func (s *ExplorationStore) compareAndSetIntentState(id int64, expected, state, owner string, checkOwner bool) (bool, error) {
	terminal := state == "done" || state == "blocked" || state == "exhausted" || state == "stopped"
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck

	where := `WHERE id=$2 AND exploration_id=$3 AND kind='intent' AND state=$4`
	args := []any{state, id, s.expID, expected, terminal}
	if checkOwner {
		where += ` AND claimed_by IS NOT DISTINCT FROM NULLIF($6, '')`
		args = append(args, owner)
	}
	var newVersion int64
	err = tx.QueryRow(`UPDATE exploration_nodes
SET state=$1, blocked_reason=NULL, content_version=content_version+1, completed_at = CASE WHEN $5 THEN now() ELSE NULL END,
    outcomes = CASE WHEN $5 THEN COALESCE(outcomes,'[]'::jsonb) || jsonb_build_array($1::text) ELSE outcomes END
`+where+`
RETURNING content_version`, args...).Scan(&newVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var taskID int64
	if err := tx.QueryRow(`SELECT id FROM tasks WHERE exploration_id=$1 ORDER BY id LIMIT 1`, s.expID).
		Scan(&taskID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	payload, err := json.Marshal(map[string]any{
		"node_id": id, "exploration_id": s.expID, "task_id": taskID,
		"from": expected, "to": state, "content_version": newVersion, "owner": owner,
	})
	if err != nil {
		return false, err
	}
	if _, _, err := s.db.EnqueueEventTx(tx, &DomainEventRecord{
		EventID: fmt.Sprintf("intent:state:%d:v%d", id, newVersion),
		Type:    EventIntentStateChanged,
		TaskID:  taskID,
		Payload: payload,
	}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// IntentClaimedAt 读意图当前租约的起算点（H-05 意图预算窗口的起点，0.15.201）。
// claimed_at 为 NULL（未认领）或行不存在时回退 created_at——认领前 created_at
// 是唯一可靠的时间锚点。注意 claimed_at 在 pause→resume 重认领时会刷新（租约
// 语义），暂停前的用量不计入新一轮窗口——软预算偏松比偏紧安全，差异已登记。
func (s *ExplorationStore) IntentClaimedAt(nodeID int64) (time.Time, error) {
	var t time.Time
	err := s.db.QueryRow(
		`SELECT COALESCE(claimed_at, created_at) FROM exploration_nodes WHERE id=$1 AND exploration_id=$2 AND kind='intent'`,
		nodeID, s.expID).Scan(&t)
	return t, err
}

// IntentCleanup summarizes the blackboard records removed when a user cancels
// one worker intent. Global assets and traffic are deliberately not part of this
// operation; exploration anchors disappear only because their owning nodes do.
type IntentCleanup struct {
	Intents    int64 `json:"intents"`
	Facts      int64 `json:"facts"`
	Findings   int64 `json:"findings"`
	Activities int64 `json:"activities"`
}

// SoftDeleteIntent 假删除一个待领/运行中/已暂停的意图:置 state='deleted' 并把用户填写的
// 删除原因记入 delete_reason 字段,保留意图节点及其全部产出/血缘(不再像旧实现那样在图上
// 另挂一条 fact)。返回删除前意图的 summary,供 planner 通知使用。副会话随删除态一并清理。
// 调用方须先停掉运行中的 worker,避免其后续写入。
func (s *ExplorationStore) SoftDeleteIntent(id int64, reason string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var state string
	var rawPayload []byte
	if err := tx.QueryRow(`SELECT state, payload FROM exploration_nodes
		WHERE id=$1 AND exploration_id=$2 AND kind='intent' FOR UPDATE`, id, s.expID).Scan(&state, &rawPayload); err != nil {
		if err == sql.ErrNoRows {
			return "", fmt.Errorf("intent not found")
		}
		return "", err
	}
	if state != "running" && state != "paused" && state != "open" {
		return "", fmt.Errorf("%w: intent state %s cannot be deleted", ErrIntentStateConflict, state)
	}
	if _, err := tx.Exec(`UPDATE exploration_nodes
		SET state='deleted', delete_reason=$3, blocked_reason=NULL,
		    content_version=content_version+1, completed_at=now()
		WHERE id=$1 AND exploration_id=$2`, id, s.expID, reason); err != nil {
		return "", err
	}
	// 主意图审计轨迹保留,但副问答会话随删除态原子清理(延迟快照会拒绝它)。
	if _, err := tx.Exec(`DELETE FROM side_question_sessions WHERE intent_id=$1`, id); err != nil {
		return "", err
	}
	var summary string
	var p map[string]any
	if json.Unmarshal(rawPayload, &p) == nil {
		if sm, ok := p["summary"].(string); ok {
			summary = sm
		}
	}
	return summary, tx.Commit()
}

// CancelIntent 物理删除一个意图,以及"仅由该意图支撑"的全部独占子孙节点——从该意图沿
// yields/derived_from 向下可达、且所有父节点(所有指向它的边的源)都落在删除集内的节点。
// goal 与 origin fact 永不删除;还被删除集之外的意图/digest 引用的共享节点也保留,以免破坏
// 其它分支、产生断链。被删的每个 intent 先做 token rollup(保留不可逆计量)并清理其 activity
// 与副会话;被删的 finding 先删 findings 表行(node_id FK 为 ON DELETE SET NULL,否则留孤儿)。
// 边随节点 CASCADE 清理,整个清理保持在一个事务内。调用方须先停掉运行中的 worker 防止其后续写入。
func (s *ExplorationStore) CancelIntent(id int64) (IntentCleanup, error) {
	var out IntentCleanup
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()

	// P2-I：统一锁序 findings → exploration_nodes（与 ApplyFindingLevels 一致），
	// 先按 id 升序锁住本探索下的 finding 行，再锁意图节点，避免 AB-BA 40P01 死锁。
	rows, err := tx.Query(`SELECT id FROM findings
		WHERE node_id IN (SELECT id FROM exploration_nodes WHERE exploration_id=$1)
		ORDER BY id FOR UPDATE`, s.expID)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var fid int64
		if err := rows.Scan(&fid); err != nil {
			rows.Close()
			return out, err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// 锁定意图行确认存在(幂等:已删则 not found)。状态不校验——真删除对任何状态成立,
	// running 的 worker 由调用方先停。
	if err := tx.QueryRow(`SELECT 1 FROM exploration_nodes
		WHERE id=$1 AND exploration_id=$2 AND kind='intent' FOR UPDATE`, id, s.expID).Scan(new(int)); err != nil {
		if err == sql.ErrNoRows {
			return out, fmt.Errorf("intent not found")
		}
		return out, err
	}

	// 载入全图节点(判 protected)与边(算向下可达 + 父集)。图规模对真实任务很小。
	kind := map[int64]string{}
	protected := map[int64]bool{}
	nrows, err := tx.Query(`SELECT id, kind, state FROM exploration_nodes WHERE exploration_id=$1`, s.expID)
	if err != nil {
		return out, err
	}
	for nrows.Next() {
		var nid int64
		var k, st string
		if err := nrows.Scan(&nid, &k, &st); err != nil {
			nrows.Close()
			return out, err
		}
		kind[nid] = k
		if k == KindGoal || (k == KindFact && st == StateOrigin) {
			protected[nid] = true // 目标与任务根事实永不随意图删除
		}
	}
	nrows.Close()
	if err := nrows.Err(); err != nil {
		return out, err
	}

	parentsOf := map[int64][]int64{} // dst -> 所有指向它的边的 src(任意 rel,含 covers:被 digest 覆盖的成员因此有 digest 父而被保留)
	downOf := map[int64][]int64{}    // src -> 沿 yields/derived_from 的向下邻居
	erows, err := tx.Query(`SELECT src_id, rel, dst_id FROM exploration_edges WHERE exploration_id=$1`, s.expID)
	if err != nil {
		return out, err
	}
	for erows.Next() {
		var src, dst int64
		var rel string
		if err := erows.Scan(&src, &rel, &dst); err != nil {
			erows.Close()
			return out, err
		}
		parentsOf[dst] = append(parentsOf[dst], src)
		if rel == RelYields || rel == RelDerivedFrom {
			downOf[src] = append(downOf[src], dst)
		}
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return out, err
	}

	// 独占级联:从意图向下扩展,一个节点入删除集当且仅当它未被保护、且它的每个父都已在集内
	// (即除了经过被删节点外再无来路)。迭代到不动点。
	del := map[int64]bool{id: true}
	for changed := true; changed; {
		changed = false
		for src := range del {
			for _, dst := range downOf[src] {
				if del[dst] || protected[dst] {
					continue
				}
				exclusive := true
				for _, p := range parentsOf[dst] {
					if !del[p] {
						exclusive = false
						break
					}
				}
				if exclusive {
					del[dst] = true
					changed = true
				}
			}
		}
	}

	// 按类型分桶。
	var ids, intentIDs, findingIDs []int64
	for nid := range del {
		ids = append(ids, nid)
		switch kind[nid] {
		case KindIntent:
			intentIDs = append(intentIDs, nid)
			out.Intents++
		case KindFact:
			out.Facts++
		case KindFinding:
			findingIDs = append(findingIDs, nid)
			out.Findings++
		}
	}

	// 每个被删意图:token rollup(保留不可逆计量)后清 activity。rollup 行 node_id 为 NULL,
	// 不会被下面按 node_id 的删除命中。
	for _, iid := range intentIDs {
		tokenBuckets, err := intentTokenRollup(tx, s.expID, iid)
		if err != nil {
			return out, err
		}
		res, err := tx.Exec(`DELETE FROM activity WHERE exploration_id=$1 AND node_id=$2`, s.expID, iid)
		if err != nil {
			return out, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return out, fmt.Errorf("读取 activity 清理影响行数: %w", err)
		}
		if n > 0 {
			out.Activities += n
		}
		for _, bucket := range tokenBuckets {
			metadata, _ := json.Marshal(map[string]any{
				"cancelled_intent_id": iid,
				"token_day":           bucket.Day.Format(time.DateOnly),
				"token_rollup":        true,
			})
			if cleaned, err := CleanJSONB(metadata); err != nil {
				log.Printf("[exploration] token rollup activity metadata 不可写，降级 {}: %v", err)
				metadata = []byte(`{}`)
			} else {
				metadata = cleaned
			}
			if _, err := tx.Exec(`INSERT INTO activity(
				exploration_id, worker, kind, summary, metadata,
				input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, created_at)
				VALUES ($1,'token-ledger','result',$2,$3,$4,$5,$6,$7,$8)`,
				s.expID, fmt.Sprintf("已取消意图 #%d 的 Token 计量", iid), metadata,
				bucket.Usage.InputTokens, bucket.Usage.OutputTokens,
				bucket.Usage.CacheReadTokens, bucket.Usage.CacheWriteTokens, bucket.Day); err != nil {
				return out, err
			}
		}
		if _, err := tx.Exec(`DELETE FROM side_question_sessions WHERE intent_id=$1`, iid); err != nil {
			return out, err
		}
	}

	// finding 节点删除前先删 findings 表行(否则留 node_id=NULL 的孤儿)。
	for _, fid := range findingIDs {
		if _, err := tx.Exec(`DELETE FROM findings WHERE node_id=$1`, fid); err != nil {
			return out, err
		}
	}

	// 删节点(边随 CASCADE 清理)。逐个删并核对行数,防并发改动。
	var removed int64
	for _, nid := range ids {
		res, err := tx.Exec(`DELETE FROM exploration_nodes WHERE id=$1 AND exploration_id=$2`, nid, s.expID)
		if err != nil {
			return out, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return out, fmt.Errorf("读取节点删除影响行数: %w", err)
		}
		if n > 0 {
			removed += n
		}
	}
	if removed != int64(len(ids)) {
		return out, fmt.Errorf("intent cleanup changed concurrently")
	}
	return out, tx.Commit()
}

type tokenUsageBucket struct {
	Day   time.Time
	Usage TokenUsage
}

// intentTokenRollup returns exactly-once usage grouped by its original UTC day.
// Each result terminates one run. A result carrying usage is authoritative; an
// older error/cancel result without usage falls back to the latest cumulative
// usage frame since the previous result. A trailing frame represents a run that
// was interrupted before its terminal result could be persisted.
func intentTokenRollup(tx *sql.Tx, explorationID, intentID int64) ([]tokenUsageBucket, error) {
	rows, err := tx.Query(`SELECT kind, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, created_at
		FROM activity
		WHERE exploration_id=$1 AND node_id=$2 AND kind IN ('usage','result')
		ORDER BY id`, explorationID, intentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byDay := make(map[time.Time]TokenUsage)
	add := func(at time.Time, usage TokenUsage) {
		if usage.InputTokens == 0 && usage.OutputTokens == 0 &&
			usage.CacheReadTokens == 0 && usage.CacheWriteTokens == 0 {
			return
		}
		utc := at.UTC()
		day := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
		total := byDay[day]
		total.add(usage)
		byDay[day] = total
	}

	var pending TokenUsage
	var pendingAt time.Time
	hasPending := false
	for rows.Next() {
		var kind string
		var input, output, read, write sql.NullInt64
		var createdAt time.Time
		if err := rows.Scan(&kind, &input, &output, &read, &write, &createdAt); err != nil {
			return nil, err
		}
		current := TokenUsage{
			InputTokens:      int(input.Int64),
			OutputTokens:     int(output.Int64),
			CacheReadTokens:  int(read.Int64),
			CacheWriteTokens: int(write.Int64),
		}
		hasCurrent := input.Valid || output.Valid || read.Valid || write.Valid
		if kind == "usage" {
			if hasCurrent {
				pending, pendingAt, hasPending = current, createdAt, true
			}
			continue
		}

		if hasCurrent {
			// Preserve a partially populated legacy terminal row by filling only its
			// missing dimensions from the latest cumulative usage frame.
			if hasPending {
				if !input.Valid {
					current.InputTokens = pending.InputTokens
				}
				if !output.Valid {
					current.OutputTokens = pending.OutputTokens
				}
				if !read.Valid {
					current.CacheReadTokens = pending.CacheReadTokens
				}
				if !write.Valid {
					current.CacheWriteTokens = pending.CacheWriteTokens
				}
			}
			add(createdAt, current)
		} else if hasPending {
			add(createdAt, pending)
		}
		pending, pendingAt, hasPending = TokenUsage{}, time.Time{}, false
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if hasPending {
		add(pendingAt, pending)
	}

	buckets := make([]tokenUsageBucket, 0, len(byDay))
	for day, usage := range byDay {
		buckets = append(buckets, tokenUsageBucket{Day: day, Usage: usage})
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Day.Before(buckets[j].Day) })
	return buckets, nil
}

func (u *TokenUsage) add(other TokenUsage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
}

const nodeCols = `id, kind, payload, priority, state, COALESCE(origin,''), COALESCE(owner,''), COALESCE(blocked_reason,''), COALESCE(delete_reason,''), created_at`

func scanNode(sc interface{ Scan(...any) error }) (*Node, error) {
	var n Node
	var payload []byte
	if err := sc.Scan(&n.ID, &n.Kind, &payload, &n.Priority, &n.State, &n.Origin, &n.Owner, &n.BlockedReason, &n.DeleteReason, &n.CreatedAt); err != nil {
		return nil, err
	}
	n.Payload = json.RawMessage(payload)
	return &n, nil
}

func scanNodes(rows *sql.Rows) ([]*Node, error) {
	defer rows.Close() // Scan 出错提前返回时连接只能等 GC 终结器
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ListByKind lists nodes of a kind (newest first).
//
// ⚠️ 这是【无范围约束】的图读：它是宿主/UI 的「给我全部」入口，因此必须显式调用。
// agent / 子任务可达的读接口一律走 ListByKindScoped —— 「这次调用到底有没有范围」
// 不能靠调用点自觉，那正是范围外侦察结论漏出去的地方。
func (s *ExplorationStore) ListByKind(kind string, limit int) ([]*Node, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes
WHERE exploration_id=$1 AND kind=$2 ORDER BY id DESC LIMIT $3`, s.expID, kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// scopedNodeVisibility bounds a graph read by the caller's asset scope.
//
// 语义（为什么是这两条 EXISTS，而不是一条）：
//   - 节点必须【至少】锚在一个范围内资产上 —— 没有任何锚点的节点对范围读不可见。
//     节点的 payload 是它接触过的资产的侦察结论，锚点就是它与资产的全部联系；
//     「什么都没接触」无法被证明成「只接触了范围内的资产」，故按 fail-closed 处理
//     （宁可少看见，不可越权）。
//   - 节点【不能】锚到任何范围外资产 —— 只要有一个范围外锚点，整个节点被过滤掉。
//     一个节点可以同时谈多个资产，它的 payload 是这些资产的合并结论，过滤掉节点
//     时范围外那部分也一起没了；半截保留才是真正的泄露。
const scopedNodeVisibility = `EXISTS (
    SELECT 1 FROM exploration_anchors ea
    WHERE ea.node_id = exploration_nodes.id AND ea.asset_id IN (SELECT id FROM target)
  )
  AND NOT EXISTS (
    SELECT 1 FROM exploration_anchors ea
    WHERE ea.node_id = exploration_nodes.id AND ea.asset_id NOT IN (SELECT id FROM target)
  )`

// scopedNodeVisibilityNoOutOfScope 是【agent 可达读面】的节点可见性关系：
//
//	节点锚到了范围外的资产 ⇒ 不可见（整条挡掉）。
//	节点没有锚点 ⇒ 可见。
//
// 它与 scopedNodeVisibility 只差「一个锚点都没有」这一档，后者把无锚点节点也判为
// 不可见（fail-closed：无法证明它只接触了范围内的资产）。两者不能互相替换，理由：
//
//   - 无锚点的节点并不指向任何资产，范围判定对它【没有对象】。图里这类节点很多：
//     任务起点 fact（db/tasks.go 建任务时自己写的，从不带锚点）、没填 asset_ids
//     的事实/漏洞（asset_ids 在 record_fact / report_finding 的 schema 里是可选的，
//     worker 的提示词也不要求填）、以及全部 goal / hint / intent。
//   - 按锚点判可见性会把它们整体清空：任务起点从规划者视野里消失、没填 asset_ids
//     的结论凭空消失 —— 那是把范围隔离做成了功能阉割，比泄露本身更糟。
//
// 而【锚到范围外资产的节点】必须整条挡掉：节点的正文是它接触过的那些资产的合并
// 结论，留下半截就是泄露（设计文档 R5：「anchor 为空的节点不按 scope 过滤；只过滤
// anchor 命中范围外的」）。
//
// 范围判定仍然只走 ScopeFragmentFor（全平台唯一入口）：target 关系物化「范围内
// 资产」，这条关系只拿它做差集，不自己写任何范围 SQL。
const scopedNodeVisibilityNoOutOfScope = `NOT EXISTS (
    SELECT 1 FROM exploration_anchors ea
    WHERE ea.node_id = exploration_nodes.id AND ea.asset_id NOT IN (SELECT id FROM target)
  )`

// ListByKindScoped lists this exploration's nodes of a kind (newest first),
// bounded by the caller's asset scope.
//
// taskID > 0  → 该任务（及其直接来源任务）声明的范围。
// taskID <= 0 → 平台范围（scopepolicy.Policy.PlatformScopeMode），默认空 ⇒ 什么都看不到：
// 没有任务上下文就没有授权边，不得回退到全局图。
//
// 可见性关系见 scopedNodeVisibility：锚点全部落在范围内的节点可见；锚到范围外
// 资产的节点、以及没有锚点的节点，都不可见。
//
// 范围判定只走 db/scope.go 的 ScopeFragmentFor（全平台唯一判定入口）：scope CTE 把
// 范围内资产物化成 target 关系，节点可见性再用锚点关系与它相交 —— 判定与取数在
// 同一条 SQL 里发生，不存在「先读后判」的窗口。
//
// 这与 ListByKind（宿主/UI 的「给我全部」入口）是两件事：agent 可达的读接口走这里。
//
// ⚠️ 与 ListByKindVisible 是【两条不同的可见性关系】：本函数更严（无锚点节点也
// 不可见，fail-closed 口径），ListByKindVisible 是 agent 读面的口径（只挡掉锚到
// 范围外资产的节点）。两者不能互相替换，理由见 scopedNodeVisibilityNoOutOfScope。
func (s *ExplorationStore) ListByKindScoped(taskID int64, kind string, limit int) ([]*Node, error) {
	if limit <= 0 {
		limit = 500
	}
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return nil, err
	}
	// CTE 占用 $1..$n（任务 id），本查询自己的参数从 $n+1 起。
	args := append([]any{}, fragment.Args...)
	args = append(args, s.expID)
	expPos := len(args)
	args = append(args, kind)
	kindPos := len(args)
	args = append(args, limit)
	limitPos := len(args)

	q := `WITH ` + fragment.CTE + `
SELECT ` + nodeCols + ` FROM exploration_nodes
WHERE exploration_id = $` + strconv.Itoa(expPos) + ` AND kind = $` + strconv.Itoa(kindPos) + `
  AND ` + scopedNodeVisibility + `
ORDER BY id DESC LIMIT $` + strconv.Itoa(limitPos)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListByKindWithSourcesScoped is ListByKindScoped 的继承版：本探索的节点 + 每个直接
// 来源任务的节点，全部按【调用者】的范围过滤。
//
// 为什么用调用者的范围而不是来源任务自己的范围：授权边界是「调用者能看什么」。
// 继承只是把来源任务的图搬到调用者面前，搬进来的节点仍要过调用者的范围。
// 与 ListByKindWithSources 一样，继承来的非终态 intent 不进入结果（来源任务的
// 在飞工作不是继承内容）。
func (s *ExplorationStore) ListByKindWithSourcesScoped(taskID int64, kind string, limit int) ([]*Node, error) {
	out, err := s.ListByKindScoped(taskID, kind, limit)
	if err != nil {
		return nil, err
	}
	sources, err := s.DirectSourceStores()
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		nodes, err := source.Store.ListByKindScoped(taskID, kind, limit)
		if err != nil {
			return nil, err
		}
		for _, node := range nodes {
			if kind == KindIntent && !inheritedIntentTerminal(node.State) {
				continue
			}
			out = append(out, markInheritedNode(node, source.Task.TaskID))
		}
	}
	return out, nil
}

// listByKindPageFilteredVisible is listByKindPageFiltered 的范围版：分页与关键词
// 过滤语义完全不变，只是节点可见性改由 scopedNodeVisibilityNoOutOfScope 决定
// （锚到了范围外资产的节点整条挡掉）。范围判定仍只走 ScopeFragmentFor 这一个入口。
func (s *ExplorationStore) listByKindPageFilteredVisible(taskID int64, kind string, before int64, limit int, q string) ([]*Node, error) {
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return nil, err
	}
	args := append([]any{}, fragment.Args...)
	args = append(args, s.expID)
	expPos := len(args)
	args = append(args, kind)
	kindPos := len(args)
	args = append(args, before)
	beforePos := len(args)
	where := fmt.Sprintf("exploration_id = $%d AND kind = $%d AND ($%d <= 0 OR id < $%d)", expPos, kindPos, beforePos, beforePos)
	if q != "" {
		args = append(args, "%"+q+"%")
		where += fmt.Sprintf(" AND payload->>'summary' ILIKE $%d", len(args))
	}
	args = append(args, limit+1)
	limitPos := len(args)
	query := `WITH ` + fragment.CTE + `
SELECT ` + nodeCols + ` FROM exploration_nodes
WHERE ` + where + `
  AND ` + scopedNodeVisibilityNoOutOfScope + `
ORDER BY id DESC LIMIT $` + strconv.Itoa(limitPos)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// countByKindFilteredVisible is countByKindFiltered 的范围版：只数【范围内可见】的节点。
func (s *ExplorationStore) countByKindFilteredVisible(taskID int64, kind, q string) (int, error) {
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return 0, err
	}
	args := append([]any{}, fragment.Args...)
	args = append(args, s.expID)
	expPos := len(args)
	args = append(args, kind)
	kindPos := len(args)
	where := fmt.Sprintf("exploration_id = $%d AND kind = $%d", expPos, kindPos)
	if q != "" {
		args = append(args, "%"+q+"%")
		where += fmt.Sprintf(" AND payload->>'summary' ILIKE $%d", len(args))
	}
	query := `WITH ` + fragment.CTE + `
SELECT COUNT(*) FROM exploration_nodes
WHERE ` + where + `
  AND ` + scopedNodeVisibilityNoOutOfScope
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// OutOfScopeAnchoredNodeIDs 返回给定节点里【锚到了范围外资产】的那些节点 id。
//
// 它是 scopedNodeVisibilityNoOutOfScope 的批量形式：一次查询回答「这批节点里哪些
// 不能给调用者看」。批量形态存在的理由是 digest 那条读面 —— 一个 digest 的正文是
// 它所有成员摘要的合并文本，判定必须【整块】做：只要有一个成员不可见，这个 digest
// 就整体不能给（半截保留才是泄露），所以那里需要的是「这批里哪些被挡了」，而不是
// 逐个节点判。
//
// 范围判定仍只走 ScopeFragmentFor（全平台唯一入口）。
func (s *ExplorationStore) OutOfScopeAnchoredNodeIDs(taskID int64, nodeIDs []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	if len(nodeIDs) == 0 {
		return out, nil
	}
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return nil, err
	}
	args := append([]any{}, fragment.Args...)
	args = append(args, nodeIDs)
	idsPos := len(args)
	query := `WITH ` + fragment.CTE + `
SELECT DISTINCT ea.node_id FROM exploration_anchors ea
WHERE ea.node_id = ANY($` + strconv.Itoa(idsPos) + `::bigint[])
  AND ea.asset_id NOT IN (SELECT id FROM target)`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ListByKindVisible lists this exploration's nodes of a kind (newest first) that are
// visible to the caller's scope.
//
// ⚠️ 这与 ListByKindScoped 是【两条不同的可见性关系】，不能互相替换：
//   - ListByKindScoped（scopedNodeVisibility）：节点必须【至少】锚一个范围内资产，
//     且不得锚任何范围外资产 —— 无锚点节点不可见（db 层那条更严的 fail-closed 口径）。
//   - 本函数（scopedNodeVisibilityNoOutOfScope）：只有【锚到了范围外资产】的节点被
//     挡掉；无锚点节点（任务起点 fact、没填 asset_ids 的事实/漏洞）仍可见 ——
//     agent 读面的口径，否则规划者的视图会被清空。理由见该常量的注释。
//
// agent / 子任务可达的读接口一律走本函数；宿主/UI 的「给我全部」入口走 ListByKind。
func (s *ExplorationStore) ListByKindVisible(taskID int64, kind string, limit int) ([]*Node, error) {
	if limit <= 0 {
		limit = 500
	}
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return nil, err
	}
	args := append([]any{}, fragment.Args...)
	args = append(args, s.expID)
	expPos := len(args)
	args = append(args, kind)
	kindPos := len(args)
	args = append(args, limit)
	limitPos := len(args)
	query := `WITH ` + fragment.CTE + `
SELECT ` + nodeCols + ` FROM exploration_nodes
WHERE exploration_id = $` + strconv.Itoa(expPos) + ` AND kind = $` + strconv.Itoa(kindPos) + `
  AND ` + scopedNodeVisibilityNoOutOfScope + `
ORDER BY id DESC LIMIT $` + strconv.Itoa(limitPos)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// ListByKindWithSourcesVisible is ListByKindVisible 的继承版：本探索的节点 + 每个
// 直接来源任务的节点，全部按【调用者】的范围过滤。
//
// 为什么用调用者的范围而不是来源任务自己的范围：授权边界是「调用者能看什么」。
// 继承只是把来源任务的图搬到调用者面前，搬进来的节点仍要过调用者的范围 ——
// 否则「继承」就成了绕过范围的后门。
//
// 与 ListByKindWithSources 一样，继承来的非终态 intent 不进入结果（来源任务的
// 在飞工作不是继承内容）。
func (s *ExplorationStore) ListByKindWithSourcesVisible(taskID int64, kind string, limit int) ([]*Node, error) {
	out, err := s.ListByKindVisible(taskID, kind, limit)
	if err != nil {
		return nil, err
	}
	sources, err := s.DirectSourceStores()
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		nodes, err := source.Store.ListByKindVisible(taskID, kind, limit)
		if err != nil {
			return nil, err
		}
		for _, node := range nodes {
			if kind == KindIntent && !inheritedIntentTerminal(node.State) {
				continue
			}
			out = append(out, markInheritedNode(node, source.Task.TaskID))
		}
	}
	return out, nil
}

// ListByKindPageWithSourcesVisible is ListByKindPageWithSources 的范围版：本探索的
// 节点 + 每个直接来源任务的节点，全部按【调用者】的范围过滤。
//
// 与 ListByKindPageWithSources 一样，继承来的非终态 intent 不进入结果（来源任务的
// 在飞工作不是继承内容）。与 ListByKindWithSourcesVisible 一样，继承来的节点仍要过
// 【调用者】的范围：授权边界是「调用者能看什么」，不是「来源任务能看什么」。
func (s *ExplorationStore) ListByKindPageWithSourcesVisible(taskID int64, kind string, before int64, limit int, q string) (nodes []*Node, hasMore bool, total int, err error) {
	if limit <= 0 {
		limit = 20
	}
	own, err := s.listByKindPageFilteredVisible(taskID, kind, before, limit, q)
	if err != nil {
		return nil, false, 0, err
	}
	merged := own
	total, err = s.countByKindFilteredVisible(taskID, kind, q)
	if err != nil {
		return nil, false, 0, err
	}
	sources, err := s.DirectSourceStores()
	if err != nil {
		return nil, false, 0, err
	}
	for _, source := range sources {
		page, err := source.Store.listByKindPageFilteredVisible(taskID, kind, before, limit, q)
		if err != nil {
			return nil, false, 0, err
		}
		for _, n := range page {
			merged = append(merged, markInheritedNode(n, source.Task.TaskID))
		}
		cnt, err := source.Store.countByKindFilteredVisible(taskID, kind, q)
		if err != nil {
			return nil, false, 0, err
		}
		total += cnt
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].ID > merged[j].ID })
	hasMore = len(merged) > limit
	if hasMore {
		merged = merged[:limit]
	}
	return merged, hasMore, total, nil
}

// CountByKindVisible counts this exploration's nodes of a kind that are visible to
// the caller's scope —— 与 ListByKindVisible 同一套可见性关系。
//
// 有了它，界面/工具就不必用「未过滤的总数 - 过滤后的条数」去猜被范围挡掉了多少：
// 那个减法本身就会把范围外的结论数量报出去。
func (s *ExplorationStore) CountByKindVisible(taskID int64, kind string) (int, error) {
	return s.countByKindFilteredVisible(taskID, kind, "")
}

// CountConfirmedFindingsVisible 统计本探索里【仍成立】的发现节点数（排除
// dismissed/refuted），可见性与 CountByKindVisible/ListByKindVisible 同一套。
//
// findings_total 走 CountByKindVisible，WHERE 只有 kind 与范围可见性，被驳回/证伪的
// 发现也会计入；验收型目标的 confirmed_findings 指标需要独立口径，不能复用它。
func (s *ExplorationStore) CountConfirmedFindingsVisible(taskID int64) (int, error) {
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return 0, err
	}
	args := append([]any{}, fragment.Args...)
	args = append(args, s.expID)
	expPos := len(args)
	args = append(args, KindFinding)
	kindPos := len(args)
	query := `WITH ` + fragment.CTE + `
SELECT COUNT(*) FROM exploration_nodes
WHERE exploration_id = $` + strconv.Itoa(expPos) + ` AND kind = $` + strconv.Itoa(kindPos) + `
  AND state NOT IN ('dismissed','refuted')
  AND ` + scopedNodeVisibilityNoOutOfScope
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountKindsUnscoped 统计本探索图上给定 kind 的节点总数——【不做】scope 可见性
// 过滤。
//
// 为什么不过滤：调用方（engine 的 goalless 零产出守卫）要的是「图上有没有产出」
// 这一客观事实，不是「某个视角能看见多少」——scope 过滤在未配置范围的任务上会把
// 资产锚定节点滤成 0，让守卫在「真有产出」时误判，或因资产库不可用而整体失效。
func (s *ExplorationStore) CountKindsUnscoped(kinds ...string) (int, error) {
	if len(kinds) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(kinds))
	args := make([]any, 0, len(kinds)+1)
	args = append(args, s.expID)
	for i, k := range kinds {
		placeholders[i] = fmt.Sprintf("$%d", i+2)
		args = append(args, k)
	}
	// 排除 origin 根节点（CreateTask 建图时自带的那个 fact）——它是图的地基不是
	// 「产出」；不算排除的话守卫在零产出任务上恒不触发。
	exclude := " AND id <> $%d"
	if origin, oerr := s.OriginFactID(); oerr == nil && origin > 0 {
		args = append(args, origin)
		exclude = fmt.Sprintf(exclude, len(args))
	} else {
		exclude = ""
	}
	var n int
	err := s.db.QueryRow(
		`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind IN (`+strings.Join(placeholders, ",")+`)`+exclude,
		args...).Scan(&n)
	return n, err
}

// nodeVisibleInScope 判断一个节点对 taskID 的调用者是否可见。
//
// 图里有两种节点，两种可见性 —— 这是范围隔离里最容易搞混的一处：
//   - 任务自有节点（goal / hint / intent）：不锚资产，可见性由【探索归属】决定
//     （本探索的节点对本任务可见；直接来源任务的节点只读继承）。
//   - 资产锚定节点（fact / finding）：payload 是它接触过的资产的侦察结论，可见性
//     由【锚点】决定：锚到了范围外资产的节点不可见（见 scopedNodeVisibilityNoOutOfScope）。
//
// 两种可见性都【不是】"有没有锚点"这一条判据的同义词：任务自有节点没有锚点，
// 照样可见；资产锚定节点一旦锚到范围外资产，就不可见。
func (s *ExplorationStore) nodeVisibleInScope(taskID int64, n *Node) (bool, error) {
	if n == nil {
		return false, nil
	}
	switch n.Kind {
	case KindFact, KindFinding:
		return s.nodeOutOfScopeAnchorFree(taskID, n.ID)
	}
	return true, nil
}

// nodeOutOfScopeAnchorFree 判断一个【资产锚定】节点有没有锚到范围外的资产。
//
// 它与 ListByKindVisible 用的是同一条可见性关系（scopedNodeVisibilityNoOutOfScope），
// 只是作用在单个节点上：按 id 取节点的读路径（node_detail）不能因为「按 id 取」
// 就绕过范围。
func (s *ExplorationStore) nodeOutOfScopeAnchorFree(taskID int64, nodeID int64) (bool, error) {
	fragment, err := s.db.Assets().ScopeFragmentFor(taskID)
	if err != nil {
		return false, err
	}
	args := append([]any{}, fragment.Args...)
	args = append(args, nodeID)
	nodePos := len(args)
	query := `WITH ` + fragment.CTE + `
SELECT EXISTS(SELECT 1 FROM exploration_nodes
WHERE exploration_nodes.id = $` + strconv.Itoa(nodePos) + ` AND ` + scopedNodeVisibilityNoOutOfScope + `)`
	var visible bool
	if err := s.db.QueryRow(query, args...).Scan(&visible); err != nil {
		return false, err
	}
	return visible, nil
}

// GetNodeWithSourcesVisible reads a node only when it belongs to this exploration
// or one of its direct sources AND it is visible to the caller's scope.
//
// 与 GetNodeWithSources 的区别只有一条：资产锚定节点（fact / finding）额外要过
// 范围判定 —— 锚到了范围外资产的节点取不到。任务自有节点（goal / hint / intent）
// 的可见性仍由探索归属决定（把它们也按锚点过滤会清空规划者的视图，见
// nodeVisibleInScope）。
//
// 取不到时返回 (nil, nil)：范围外的节点与不存在的节点【无法区分】，因此按 id
// 探测不能变成存在性探测器。
func (s *ExplorationStore) GetNodeWithSourcesVisible(taskID int64, id int64) (*Node, error) {
	node, err := s.GetNode(id)
	if err != nil {
		return nil, err
	}
	if node != nil {
		visible, err := s.nodeVisibleInScope(taskID, node)
		if err != nil {
			return nil, err
		}
		if !visible {
			return nil, nil
		}
		return node, nil
	}
	sources, err := s.DirectSourceStores()
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		node, err = source.Store.GetNode(id)
		if err != nil {
			return nil, err
		}
		if node != nil {
			if node.Kind == KindIntent && !inheritedIntentTerminal(node.State) {
				continue
			}
			visible, err := source.Store.nodeVisibleInScope(taskID, node)
			if err != nil {
				return nil, err
			}
			if !visible {
				continue
			}
			return markInheritedNode(node, source.Task.TaskID), nil
		}
	}
	return nil, nil
}

// ListByKindPage returns one newest-first page of nodes of a kind for reverse
// pagination: up to `limit` nodes with id < `before` (before<=0 = the newest page).
// hasMore reports whether still-older nodes exist, so a client (e.g. the worker
// session list) can page past the old fixed cap instead of losing older intents.
func (s *ExplorationStore) ListByKindPage(kind string, before int64, limit int) ([]*Node, bool, error) {
	if limit <= 0 {
		limit = 300
	}
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes
WHERE exploration_id=$1 AND kind=$2 AND ($3 <= 0 OR id < $3)
ORDER BY id DESC LIMIT $4`, s.expID, kind, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	nodes, err := scanNodes(rows)
	if err != nil {
		return nil, false, err
	}
	hasMore := len(nodes) > limit
	if hasMore {
		nodes = nodes[:limit]
	}
	return nodes, hasMore, nil
}

// listByKindPageFiltered is ListByKindPage with an optional summary keyword
// filter (payload->>'summary' ILIKE %q%). Fetches one extra row so the caller can
// probe hasMore. Empty q = no filter. Newest-first by id.
func (s *ExplorationStore) listByKindPageFiltered(kind string, before int64, limit int, q string) ([]*Node, error) {
	where := `exploration_id=$1 AND kind=$2 AND ($3 <= 0 OR id < $3)`
	args := []any{s.expID, kind, before}
	if q != "" {
		args = append(args, "%"+q+"%")
		where += fmt.Sprintf(` AND payload->>'summary' ILIKE $%d`, len(args))
	}
	args = append(args, limit+1)
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes
WHERE `+where+` ORDER BY id DESC LIMIT $`+fmt.Sprintf("%d", len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// countByKindFiltered counts nodes of a kind under the same summary filter, for a
// page's total. Empty q = count all of that kind.
func (s *ExplorationStore) countByKindFiltered(kind, q string) (int, error) {
	where := `exploration_id=$1 AND kind=$2`
	args := []any{s.expID, kind}
	if q != "" {
		args = append(args, "%"+q+"%")
		where += fmt.Sprintf(` AND payload->>'summary' ILIKE $%d`, len(args))
	}
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM exploration_nodes WHERE `+where, args...).Scan(&n)
	return n, err
}

// CountFinishedIntents counts this exploration's intents in a terminal explored
// state (done/blocked/exhausted) — graph_overview's done_intents_total, so the planner
// knows recent_done_intents (capped at a recent window) is a truncated view and
// stays cautious about "already tried" dedup. Excludes 'stopped' (killed/deleted),
// matching exactly what recent_done_intents surfaces.
func (s *ExplorationStore) CountFinishedIntents() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('done','blocked','exhausted')`, s.expID).Scan(&n)
	return n, err
}

// CountOpenIntents counts this exploration's open intents — graph_overview's
// frontier_open, so the planner knows open_intents (capped at the top-N by
// priority) is a truncated view and there may be more claimable work.
func (s *ExplorationStore) CountOpenIntents() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='open'`, s.expID).Scan(&n)
	return n, err
}

// GetNode returns one node of this exploration by id (nil, nil if not found).
func (s *ExplorationStore) GetNode(id int64) (*Node, error) {
	n, err := scanNode(s.db.QueryRow(`SELECT `+nodeCols+` FROM exploration_nodes WHERE id=$1 AND exploration_id=$2`, id, s.expID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return n, err
}

// Nodes lists all nodes (for graph viz).
func (s *ExplorationStore) Nodes(limit int) ([]*Node, error) {
	if limit <= 0 {
		limit = 2000
	}
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes WHERE exploration_id=$1 ORDER BY id LIMIT $2`, s.expID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// NodeFilter narrows a NodesPage query. Empty fields include every value.
type NodeFilter struct {
	Kinds  []string // exploration_nodes.kind
	States []string // exploration_nodes.state
	Query  string   // case-insensitive substring over payload text / origin
	Asc    bool     // true = oldest first (replay); default newest first (broadcast)
}

// NodesPage returns one 1-based page of this exploration's nodes plus the total
// matching count. The 播报板 reads the graph as a time series, so it pages in SQL
// rather than pulling the whole graph like Nodes does. Ordering is by id, which
// is BIGSERIAL and therefore creation order — stable when several nodes share a
// created_at second.
func (s *ExplorationStore) NodesPage(f NodeFilter, page, size int) ([]*Node, int, error) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	if size > 200 {
		size = 200
	}
	offset := (page - 1) * size

	conds := []string{"exploration_id=$1"}
	args := []any{s.expID}
	addIn := func(column string, values []string) {
		if len(values) == 0 {
			return
		}
		marks := make([]string, 0, len(values))
		for _, v := range values {
			args = append(args, v)
			marks = append(marks, "$"+fmt.Sprint(len(args)))
		}
		conds = append(conds, column+" IN ("+strings.Join(marks, ",")+")")
	}
	addIn("kind", f.Kinds)
	addIn("state", f.States)
	if q := strings.TrimSpace(f.Query); q != "" {
		args = append(args, "%"+q+"%")
		mark := "$" + fmt.Sprint(len(args))
		ors := []string{"payload::text ILIKE " + mark, "COALESCE(origin,'') ILIKE " + mark}
		// 纯数字(或 UI 里带 # 前缀的形式,如「#41」)当作节点 id 精确匹配,方便直接定位某个节点。
		if idStr := strings.TrimPrefix(q, "#"); idStr != "" {
			if id, err := strconv.ParseInt(idStr, 10, 64); err == nil {
				args = append(args, id)
				ors = append(ors, "id = $"+fmt.Sprint(len(args)))
			}
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM exploration_nodes`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := "DESC"
	if f.Asc {
		order = "ASC"
	}
	args = append(args, size, offset)
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes`+where+
		` ORDER BY id `+order+
		` LIMIT $`+fmt.Sprint(len(args)-1)+` OFFSET $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	nodes, err := scanNodes(rows)
	if err != nil {
		return nil, 0, err
	}
	return nodes, total, nil
}

// NodesByIDs loads the given nodes of this exploration in id order. Used to
// resolve the neighbours of a 播报板 page without fetching the whole graph.
func (s *ExplorationStore) NodesByIDs(ids []int64) ([]*Node, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, s.expID)
	marks := make([]string, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
		marks = append(marks, "$"+fmt.Sprint(len(args)))
	}
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes
WHERE exploration_id=$1 AND id IN (`+strings.Join(marks, ",")+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// EdgesTouching returns every edge with one end among ids — the 播报板 uses it to
// spell out where a node came from and what it produced.
func (s *ExplorationStore) EdgesTouching(ids []int64) ([]Edge, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, s.expID)
	marks := make([]string, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
		marks = append(marks, "$"+fmt.Sprint(len(args)))
	}
	list := strings.Join(marks, ",")
	rows, err := s.db.Query(`SELECT src_id, rel, dst_id FROM exploration_edges
WHERE exploration_id=$1 AND (src_id IN (`+list+`) OR dst_id IN (`+list+`))`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.From, &e.Rel, &e.To); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Edge is one row from exploration_edges.
type Edge struct {
	From int64
	Rel  string
	To   int64
}

// Edges lists exploration edges (for graph viz).
func (s *ExplorationStore) Edges(limit int) ([]Edge, error) {
	if limit <= 0 {
		limit = 5000
	}
	rows, err := s.db.Query(`SELECT src_id, rel, dst_id FROM exploration_edges WHERE exploration_id=$1 LIMIT $2`, s.expID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.From, &e.Rel, &e.To); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// FactsYielded returns the ids of fact nodes an intent produced (intent --yields-->
// fact), oldest first. Used to spell out the round's incremental facts to the planner
// alongside the finished worker's output. Best-effort: returns nil for an intent with
// no facts (or a missing one).
func (s *ExplorationStore) FactsYielded(intentID int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT n.id
		FROM exploration_edges e
		JOIN exploration_nodes n ON n.id=e.dst_id AND n.exploration_id=e.exploration_id
		WHERE e.exploration_id=$1 AND e.src_id=$2 AND e.rel=$3 AND n.kind=$4
		ORDER BY n.id`, s.expID, intentID, RelYields, KindFact)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// FindingLineage returns the sub-DAG that leads FROM the exploration root TO the
// given node: the node itself plus all its ancestors (nodes reverse-reachable by
// following edges backward), and every edge whose both endpoints are in that set.
// Used to render "how this finding was reached" — origin → … → finding. Returns
// empty (not error) for a nonexistent node.
func (s *ExplorationStore) FindingLineage(nodeID int64) ([]*Node, []Edge, error) {
	// anc = the node + everything that can reach it via edges (walk src<-dst).
	nodeRows, err := s.db.Query(`
WITH RECURSIVE anc(id) AS (
    SELECT $2::bigint
  UNION
    SELECT e.src_id
    FROM exploration_edges e
    JOIN anc ON e.dst_id = anc.id
    WHERE e.exploration_id = $1
)
SELECT `+nodeCols+`
FROM exploration_nodes
WHERE exploration_id = $1 AND id IN (SELECT id FROM anc)
ORDER BY id`, s.expID, nodeID)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := scanNodes(nodeRows)
	if err != nil {
		return nil, nil, err
	}
	if len(nodes) == 0 {
		return nil, nil, nil
	}
	// edges among the ancestor set only (the lineage's internal relations).
	edgeRows, err := s.db.Query(`
WITH RECURSIVE anc(id) AS (
    SELECT $2::bigint
  UNION
    SELECT e.src_id
    FROM exploration_edges e
    JOIN anc ON e.dst_id = anc.id
    WHERE e.exploration_id = $1
)
SELECT src_id, rel, dst_id
FROM exploration_edges
WHERE exploration_id = $1
  AND src_id IN (SELECT id FROM anc)
  AND dst_id IN (SELECT id FROM anc)`, s.expID, nodeID)
	if err != nil {
		return nil, nil, err
	}
	defer edgeRows.Close()
	var edges []Edge
	for edgeRows.Next() {
		var e Edge
		if err := edgeRows.Scan(&e.From, &e.Rel, &e.To); err != nil {
			return nil, nil, err
		}
		edges = append(edges, e)
	}
	return nodes, edges, edgeRows.Err()
}

// FindingIntents maps each finding id to the intent that produced it (the
// intent --yields--> finding edge; report_finding links it). Findings with no
// producing intent are absent. Precise (JOIN, no edge-scan limit).
func (s *ExplorationStore) FindingIntents() (map[int64]int64, error) {
	rows, err := s.db.Query(`SELECT e.dst_id, e.src_id
FROM exploration_edges e
JOIN exploration_nodes n ON n.id = e.dst_id AND n.exploration_id = e.exploration_id
WHERE e.exploration_id=$1 AND e.rel=$2 AND n.kind='finding'`, s.expID, RelYields)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var findingID, intentID int64
		if err := rows.Scan(&findingID, &intentID); err != nil {
			return nil, err
		}
		out[findingID] = intentID
	}
	return out, rows.Err()
}

// FindingIntentsTerminal is the inherited-history variant: it returns finding
// lineage only when the producing intent has reached an immutable terminal
// state. This keeps a source task's live worker topology private.
func (s *ExplorationStore) FindingIntentsTerminal() (map[int64]int64, error) {
	rows, err := s.db.Query(`SELECT e.dst_id, e.src_id
	FROM exploration_edges e
	JOIN exploration_nodes finding ON finding.id=e.dst_id AND finding.exploration_id=e.exploration_id
	JOIN exploration_nodes intent ON intent.id=e.src_id AND intent.exploration_id=e.exploration_id
	WHERE e.exploration_id=$1 AND e.rel=$2 AND finding.kind='finding'
	  AND intent.kind='intent' AND intent.state IN ('done','blocked','exhausted','stopped')`, s.expID, RelYields)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var findingID, intentID int64
		if err := rows.Scan(&findingID, &intentID); err != nil {
			return nil, err
		}
		out[findingID] = intentID
	}
	return out, rows.Err()
}

// Frontier returns open intents ordered by priority desc then id (FIFO tiebreak).
func (s *ExplorationStore) Frontier(limit int) ([]*Node, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='open'
ORDER BY priority DESC, id ASC LIMIT $2`, s.expID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNodes(rows)
}

// HasActiveIntent reports whether this exploration has any intent still in play
// (state open OR running). Used to decide whether to kick the FIRST planner round:
// a seeded task's intent may already have been claimed (open→running) by a worker
// before the check, so counting only 'open' (Frontier) races with worker claim and
// wrongly kicks a redundant first round. Counting open+running is race-proof.
func (s *ExplorationStore) HasActiveIntent() (bool, error) {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state IN ('open','running'))`, s.expID).Scan(&exists)
	return exists, err
}

// OpenIntentsCount 统计 open 态意图数（v7 治理收尾的三门判定用）。
func (s *ExplorationStore) OpenIntentsCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='open'`, s.expID).Scan(&n)
	return n, err
}

// HasOpenGoal reports whether this exploration still has any goal in state 'open'.
// false ⇒ 所有目标已 met/abandoned（或本任务无目标）⇒ 进入 goalless（人工直投）分支：
// planner 停跑，任务是否结束改由 frontier 是否抽干决定。met 与 abandoned 都算"已了结"。
func (s *ExplorationStore) HasOpenGoal() (bool, error) {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM exploration_nodes
WHERE exploration_id=$1 AND kind='goal' AND state='open')`, s.expID).Scan(&exists)
	return exists, err
}

// ClaimIntent atomically moves an open intent to running. Returns true if claimed.
// T5（方案 v10 §6 三期）：成功认领同时写认领租约观测列——claimed_by=owner（与
// owner 同值，但语义是「认领事件」而非「归属」）、claimed_at=now()（租约起算点，
// 租约时长 = 处置时刻 - claimed_at）。无人为清除：列是观测数据，不是调度依据。
func (s *ExplorationStore) ClaimIntent(id int64, owner string) (bool, error) {
	res, err := s.db.Exec(`UPDATE exploration_nodes SET state='running', owner=$1, attempts=attempts+1,
claimed_by=$1, claimed_at=now(), lease_expires_at = now() + make_interval(secs => $4)
WHERE id=$2 AND exploration_id=$3 AND kind='intent' AND state='open'`,
		owner, id, s.expID, int(IntentLeaseTTL.Seconds()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取意图认领影响行数: %w", err)
	}
	return n == 1, nil
}

// RunningIntentsCountByKind 统计同种类在跑（state='running'）的意图数。
// kind 来自 payload->>'kind'（T5 写入时已归一，见 db/intent_kind.go）——这里只做
// 等值比较，不重复归一；general 不参与种类容量（容量闸调用方自己排除）。
func (s *ExplorationStore) RunningIntentsCountByKind(kind string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='running' AND payload->>'kind'=$2`,
		s.expID, kind).Scan(&n)
	return n, err
}

// Stats returns node counts grouped by kind (for dashboard).
func (s *ExplorationStore) Stats() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT kind, count(*) FROM exploration_nodes WHERE exploration_id=$1 GROUP BY kind`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var c int
		if err := rows.Scan(&k, &c); err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, rows.Err()
}

// --- activity (poll by global id cursor) ---

// AppendActivity records one worker step and returns its id.
func (s *ExplorationStore) AppendActivity(a Activity) (int64, error) {
	metadata := []byte(a.Metadata)
	if len(metadata) == 0 {
		metadata = []byte(`{}`)
	}
	if cleaned, err := CleanJSONB(metadata); err != nil {
		log.Printf("[exploration] activity metadata 不可写，降级 {}: %v", err)
		metadata = []byte(`{}`)
	} else {
		metadata = cleaned
	}
	var id int64
	err := s.db.QueryRow(`
INSERT INTO activity(exploration_id, node_id, worker, kind, tool, tool_use_id, is_error, summary, detail, metadata, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, main_seg)
VALUES ($1,$2,NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),$7,NULLIF($8,''),NULLIF($9,''),$10,$11,$12,$13,$14,$15)
RETURNING id`, s.expID, a.NodeID, utf8Clean(a.Worker), utf8Clean(a.Kind), utf8Clean(a.Tool), utf8Clean(a.ToolUseID), a.IsError, utf8Clean(a.Summary), utf8Clean(a.Detail),
		metadata, a.InputTokens, a.OutputTokens, a.CacheReadTokens, a.CacheWriteTokens, a.MainSeg).Scan(&id)
	return id, err
}

// ExplorationDiag probes, at the moment of an activity FK violation (23503), why the
// parent row is unreachable. It reports whether the exploration row still exists, how
// many task rows reference it (a live task should keep exactly 1 — and RESTRICT on
// tasks.exploration_id means the exploration CANNOT be deleted while that row lives),
// and the current MAX(explorations.id). Together these tell apart the failure modes:
//   - expExists=false, taskRefs=0 → the whole row set is gone (DB reset / wrong DB).
//   - expExists=false, taskRefs=1 → impossible under RESTRICT; would mean a broken FK.
//   - expExists=true              → the write's expID is NOT this exploration (stale/
//     wrong id in the in-memory store); compare against Store.ID().
func (d *DB) ExplorationDiag(expID int64) (expExists bool, taskRefs int, maxExpID int64, err error) {
	err = d.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM explorations WHERE id=$1),
		(SELECT COUNT(*) FROM tasks WHERE exploration_id=$1),
		COALESCE((SELECT MAX(id) FROM explorations),0)`, expID).Scan(&expExists, &taskRefs, &maxExpID)
	return
}

// TokenTotal sums token usage across ALL workers for this exploration (whole-task
// total). Same source as TokenStatsByWorker (kind='result' rows), just ungrouped.
func (s *ExplorationStore) TokenTotal() (TokenUsage, error) {
	var u TokenUsage
	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_write_tokens),0)
	FROM activity WHERE exploration_id=$1 AND kind='result'`, s.expID).
		Scan(&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens)
	return u, err
}

// TokenTotalsAll returns the whole-task token total for every exploration in one
// query (exploration_id → total), so the task list can show per-task consumption
// without a query per row.
func (d *DB) TokenTotalsAll() (map[int64]TokenUsage, error) {
	rows, err := d.Query(`SELECT exploration_id,
		COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_write_tokens),0)
	FROM activity WHERE kind='result' GROUP BY exploration_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]TokenUsage{}
	for rows.Next() {
		var eid int64
		var u TokenUsage
		if err := rows.Scan(&eid, &u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens); err != nil {
			return nil, err
		}
		out[eid] = u
	}
	return out, rows.Err()
}

// LastActivityAll returns the unix time of the most recent activity per
// exploration (exploration_id → max created_at epoch), one query for all tasks.
// Persisted (unlike Engine.LastActivity's in-memory map), so it survives restarts
// and gives终态任务 a stable "ran until" time for computing run duration.
func (d *DB) LastActivityAll() (map[int64]int64, error) {
	rows, err := d.Query(`SELECT exploration_id, EXTRACT(EPOCH FROM MAX(created_at))::bigint FROM activity GROUP BY exploration_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var eid, ts int64
		if err := rows.Scan(&eid, &ts); err != nil {
			return nil, err
		}
		out[eid] = ts
	}
	return out, rows.Err()
}

// GoalCounts is the goal summary for one exploration.
type GoalCounts struct{ Total, Met int }

// FindingSeverityCounts breaks a task's findings down by severity for the task
// list (severity 白名单外/为空的记录不计入任一档)。
type FindingSeverityCounts struct{ Critical, High, Medium, Low int }

// TaskListMetrics contains the aggregates rendered in task lists.
type TaskListMetrics struct {
	Tokens         TokenUsage
	LastActivity   int64
	Goals          GoalCounts
	RunningIntents int                   // kind='intent' 且 state='running' 的条数，即运行中 Worker 数
	Findings       FindingSeverityCounts // findings 表里该任务的漏洞数（按严重度分档）
}

// TaskListMetricsAll returns list aggregates for every live task in one query.
// The lateral lookups use the per-exploration indexes instead of grouping the
// complete activity history on every poll.
func (d *DB) TaskListMetricsAll() (map[int64]TaskListMetrics, error) {
	return d.TaskListMetricsFor(nil)
}

// TaskListMetricsFor 是 TaskListMetricsAll 的按需版本（TASKS-API-PERF-1，0.18.133）：
// 只聚合给定 exploration id（nil = 全部）。任务详情只为一个任务取统计，此前却全表
// 聚合；过滤列表同理。
func (d *DB) TaskListMetricsFor(explorationIDs []int64) (map[int64]TaskListMetrics, error) {
	rows, err := d.Query(`
		SELECT task.exploration_id,
		       COALESCE(token_metrics.input_tokens,0),
		       COALESCE(token_metrics.output_tokens,0),
		       COALESCE(token_metrics.cache_read_tokens,0),
		       COALESCE(token_metrics.cache_write_tokens,0),
		       COALESCE(latest_activity.created_at,0),
		       COALESCE(goal_metrics.total,0),
		       COALESCE(goal_metrics.met,0),
		       COALESCE(intent_metrics.running,0),
		       COALESCE(finding_metrics.critical,0),
		       COALESCE(finding_metrics.high,0),
		       COALESCE(finding_metrics.medium,0),
		       COALESCE(finding_metrics.low,0)
		FROM tasks task
		LEFT JOIN LATERAL (
			SELECT SUM(input_tokens) AS input_tokens,
			       SUM(output_tokens) AS output_tokens,
			       SUM(cache_read_tokens) AS cache_read_tokens,
			       SUM(cache_write_tokens) AS cache_write_tokens
			FROM activity
			WHERE exploration_id=task.exploration_id AND kind='result'
		) token_metrics ON true
		LEFT JOIN LATERAL (
			SELECT EXTRACT(EPOCH FROM created_at)::bigint AS created_at
			FROM activity
			WHERE exploration_id=task.exploration_id
			ORDER BY created_at DESC
			LIMIT 1
		) latest_activity ON true
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS total,
			       COUNT(*) FILTER (WHERE state='met') AS met
			FROM exploration_nodes
			WHERE exploration_id=task.exploration_id AND kind='goal'
		) goal_metrics ON true
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS running
			FROM exploration_nodes
			WHERE exploration_id=task.exploration_id AND kind='intent' AND state='running'
		) intent_metrics ON true
		LEFT JOIN LATERAL (
			SELECT COUNT(*) FILTER (WHERE severity='critical') AS critical,
			       COUNT(*) FILTER (WHERE severity='high')     AS high,
			       COUNT(*) FILTER (WHERE severity='medium')   AS medium,
			       COUNT(*) FILTER (WHERE severity='low')      AS low
			FROM findings
			WHERE task_id=task.id
		) finding_metrics ON true
		WHERE task.deleted_at IS NULL
		  AND ($1::bigint[] IS NULL OR task.exploration_id = ANY($1))`, explorationIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]TaskListMetrics{}
	for rows.Next() {
		var explorationID int64
		var metrics TaskListMetrics
		if err := rows.Scan(
			&explorationID,
			&metrics.Tokens.InputTokens,
			&metrics.Tokens.OutputTokens,
			&metrics.Tokens.CacheReadTokens,
			&metrics.Tokens.CacheWriteTokens,
			&metrics.LastActivity,
			&metrics.Goals.Total,
			&metrics.Goals.Met,
			&metrics.RunningIntents,
			&metrics.Findings.Critical,
			&metrics.Findings.High,
			&metrics.Findings.Medium,
			&metrics.Findings.Low,
		); err != nil {
			return nil, err
		}
		out[explorationID] = metrics
	}
	return out, rows.Err()
}

// TokenStatsByWorker sums token usage per worker for this exploration (from the
// kind='result' records that carry usage). Used by the per-agent token display.
func (s *ExplorationStore) TokenStatsByWorker() ([]TokenUsage, error) {
	rows, err := s.db.Query(`SELECT COALESCE(worker,''),
		COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_write_tokens),0)
	FROM activity WHERE exploration_id=$1 AND kind='result'
	GROUP BY worker ORDER BY worker`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TokenUsage{}
	for rows.Next() {
		var u TokenUsage
		if err := rows.Scan(&u.Worker, &u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// TokenStatsBySession aggregates every persisted completed run, independent of
// activity-history pagination. Main/planner use fixed keys; Worker executions use
// their intent node id, even when a different work#N process handled a retry.
func (s *ExplorationStore) TokenStatsBySession() ([]SessionTokenUsage, error) {
	rows, err := s.db.Query(`SELECT
		CASE
			WHEN COALESCE(a.worker,'')='mainagent' THEN 'main:' || COALESCE(a.main_seg,0)::text
			WHEN COALESCE(a.worker,'')='planner' THEN 'plan'
			WHEN n.id IS NOT NULL THEN 'intent:' || n.id::text
			ELSE ''
		END AS session_key,
		COALESCE(SUM(a.input_tokens),0), COALESCE(SUM(a.output_tokens),0),
		COALESCE(SUM(a.cache_read_tokens),0), COALESCE(SUM(a.cache_write_tokens),0)
	FROM activity a
	LEFT JOIN exploration_nodes n
	  ON n.id=a.node_id AND n.exploration_id=a.exploration_id AND n.kind='intent'
	WHERE a.exploration_id=$1 AND a.kind='result'
	  AND (COALESCE(a.worker,'') IN ('mainagent','planner') OR n.id IS NOT NULL)
	GROUP BY session_key
	ORDER BY session_key`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionTokenUsage{}
	for rows.Next() {
		var u SessionTokenUsage
		if err := rows.Scan(&u.Session, &u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ActivityList returns steps after sinceID (exclusive), optionally filtered by node.
// Returns items and the new cursor (max id seen).
func (s *ExplorationStore) ActivityList(nodeID *int64, sinceID int64, limit int) ([]Activity, int64, error) {
	if limit <= 0 {
		limit = 300
	}
	var rows *sql.Rows
	var err error
	const cols = `id, node_id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(summary,''), metadata, created_at, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, main_seg`
	if nodeID != nil {
		rows, err = s.db.Query(`SELECT `+cols+`
FROM activity WHERE exploration_id=$1 AND node_id=$2 AND id>$3 ORDER BY id LIMIT $4`, s.expID, *nodeID, sinceID, limit)
	} else {
		rows, err = s.db.Query(`SELECT `+cols+`
FROM activity WHERE exploration_id=$1 AND id>$2 ORDER BY id LIMIT $3`, s.expID, sinceID, limit)
	}
	if err != nil {
		return nil, sinceID, err
	}
	defer rows.Close()
	out := []Activity{}
	cursor := sinceID
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.Metadata, &a.CreatedAt,
			&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens, &a.MainSeg); err != nil {
			return nil, sinceID, err
		}
		if a.ID > cursor {
			cursor = a.ID
		}
		out = append(out, a)
	}
	return out, cursor, rows.Err()
}

// ActivityListForTerminalIntent is the inherited, incremental-read boundary.
// The intent state check and activity read happen in one statement so a source
// intent reopened between API-level checks cannot expose its new in-flight trace.
// Model reasoning and accounting rows are never inherited.
func (s *ExplorationStore) ActivityListForTerminalIntent(nodeID, sinceID int64, limit int) ([]Activity, int64, error) {
	if limit <= 0 {
		limit = 300
	}
	rows, err := s.db.Query(`SELECT a.id, a.node_id, COALESCE(a.worker,''), COALESCE(a.kind,''),
		COALESCE(a.tool,''), COALESCE(a.tool_use_id,''), a.is_error, COALESCE(a.summary,''),
		a.created_at, a.input_tokens, a.output_tokens, a.cache_read_tokens, a.cache_write_tokens
	FROM activity a
	JOIN exploration_nodes n ON n.id=a.node_id AND n.exploration_id=a.exploration_id
	WHERE a.exploration_id=$1 AND a.node_id=$2 AND a.id>$3
	  AND n.kind='intent' AND n.state IN ('done','blocked','exhausted','stopped')
	  AND a.kind NOT IN ('thinking','usage')
	ORDER BY a.id LIMIT $4`, s.expID, nodeID, sinceID, limit)
	if err != nil {
		return nil, sinceID, err
	}
	defer rows.Close()
	out := []Activity{}
	cursor := sinceID
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.CreatedAt,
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

// ActivitySessionFilter selects one UI "session" within a task's activity stream.
// Exactly one field is meaningful:
//   - Main == true  → the main-agent session (worker="mainagent") for one segment
//     (MainSeg; nil/0 = the original segment, which also matches legacy NULL rows).
//   - Worker != ""  → filter by worker name (Plan = "planner").
//     Goal Agent 的第 0 轮拆解也以 worker="planner" 落库，故 Plan 会话完整覆盖 Goal+Planner。
//   - NodeID != nil → a Worker session, filtered by node_id (= intent id).
//
// A zero value (all empty) matches the whole task (no session filter).
type ActivitySessionFilter struct {
	Worker  string
	NodeID  *int64
	Main    bool // main-agent session
	MainSeg *int // segment for the main session (nil == current, resolved by caller; 0 == original)
}

func (f ActivitySessionFilter) cond(argStart int) (string, []any) {
	switch {
	case f.NodeID != nil:
		return fmt.Sprintf(" AND node_id=$%d", argStart), []any{*f.NodeID}
	case f.Main:
		seg := 0
		if f.MainSeg != nil {
			seg = *f.MainSeg
		}
		if seg == 0 { // original segment also owns legacy rows with NULL main_seg
			return " AND worker='mainagent' AND COALESCE(main_seg,0)=0", nil
		}
		return fmt.Sprintf(" AND worker='mainagent' AND main_seg=$%d", argStart), []any{seg}
	case f.Worker != "":
		return fmt.Sprintf(" AND worker=$%d", argStart), []any{f.Worker}
	default:
		return "", nil
	}
}

// ActivityPage returns one page for reverse (newest-first) pagination of a session:
// up to `limit` steps ending before id `before` (exclusive; before<=0 = the latest
// page), returned in ASCENDING id order for direct display. hasMore reports whether
// still-older steps exist before the returned window (so the client can stop loading
// on scroll-up). Summary-only columns — detail is lazy-loaded via ActivityDetail.
func (s *ExplorationStore) ActivityPage(f ActivitySessionFilter, before int64, limit int) ([]Activity, bool, error) {
	if limit <= 0 {
		limit = 200
	}
	const cols = `id, node_id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(summary,''), metadata, created_at, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, main_seg`
	args := []any{s.expID}
	cond, cargs := f.cond(len(args) + 1)
	args = append(args, cargs...)
	beforeArg := len(args) + 1
	args = append(args, before)
	limitArg := len(args) + 1
	args = append(args, limit+1) // one extra row to detect older history
	q := fmt.Sprintf(`SELECT `+cols+`
FROM activity WHERE exploration_id=$1%s AND ($%d <= 0 OR id < $%d)
ORDER BY id DESC LIMIT $%d`, cond, beforeArg, beforeArg, limitArg)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	desc := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.Metadata, &a.CreatedAt,
			&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens, &a.MainSeg); err != nil {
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

// ActivityPageForTerminalIntent is the inherited session-history boundary. It
// combines ownership, terminal-state and row-kind checks in one query, closing
// the race where a previously completed source intent is reopened before paging.
func (s *ExplorationStore) ActivityPageForTerminalIntent(nodeID, before int64, limit int) ([]Activity, bool, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.Query(`SELECT a.id, a.node_id, COALESCE(a.worker,''), COALESCE(a.kind,''),
		COALESCE(a.tool,''), COALESCE(a.tool_use_id,''), a.is_error, COALESCE(a.summary,''),
		a.created_at, a.input_tokens, a.output_tokens, a.cache_read_tokens, a.cache_write_tokens
	FROM activity a
	JOIN exploration_nodes n ON n.id=a.node_id AND n.exploration_id=a.exploration_id
	WHERE a.exploration_id=$1 AND a.node_id=$2
	  AND n.kind='intent' AND n.state IN ('done','blocked','exhausted','stopped')
	  AND a.kind NOT IN ('thinking','usage')
	  AND ($3 <= 0 OR a.id < $3)
	ORDER BY a.id DESC LIMIT $4`, s.expID, nodeID, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	desc := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.CreatedAt,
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
	out := make([]Activity, len(desc))
	for i, a := range desc {
		out[len(desc)-1-i] = a
	}
	return out, hasMore, nil
}

// ActivityMaxID returns the task's current maximum activity id (0 when empty). It is
// the task-level snapshot cursor handed to the SSE stream so history (id<=cursor) and
// the live tail (id>cursor) meet with no gap — deliberately task-level, not per
// session, since one SSE covers the whole task.
func (s *ExplorationStore) ActivityMaxID() (int64, error) {
	var max sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(id) FROM activity WHERE exploration_id=$1`, s.expID).Scan(&max)
	if err != nil {
		return 0, err
	}
	return max.Int64, nil
}

// MainSession is one resettable main-agent conversation segment of a task. Segment 0
// is the original session (implicit, never stored); further segments are created by
// "新建会话" to start the main agent on a clean transcript while the task's graph,
// assets and goal stay shared.
type MainSession struct {
	Seq       int       `json:"seq"`
	CreatedAt time.Time `json:"created_at"`
}

// CurrentMainSeg returns the highest main-session segment (0 when none created yet).
func (s *ExplorationStore) CurrentMainSeg() (int, error) {
	var seg int
	err := s.db.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM main_sessions WHERE exploration_id=$1`, s.expID).Scan(&seg)
	return seg, err
}

// ListMainSessions returns every main-session segment newest-first, always including
// the implicit original segment 0. Segment 0 carries no stored timestamp.
func (s *ExplorationStore) ListMainSessions() ([]MainSession, error) {
	rows, err := s.db.Query(`SELECT seq, created_at FROM main_sessions WHERE exploration_id=$1 ORDER BY seq DESC`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MainSession{}
	for rows.Next() {
		var m MainSession
		if err := rows.Scan(&m.Seq, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out = append(out, MainSession{Seq: 0}) // implicit original session (oldest)
	return out, nil
}

// NewMainSession creates the next main-session segment (seq = current+1) and returns
// it. It touches only main_sessions — the task's exploration graph/assets/goal are
// untouched, so the new session starts with a clean transcript over the same task.
func (s *ExplorationStore) NewMainSession() (MainSession, error) {
	var m MainSession
	err := s.db.QueryRow(`
INSERT INTO main_sessions(exploration_id, seq)
VALUES ($1, COALESCE((SELECT MAX(seq) FROM main_sessions WHERE exploration_id=$1),0)+1)
RETURNING seq, created_at`, s.expID).Scan(&m.Seq, &m.CreatedAt)
	return m, err
}

// ActivityDetail lazily returns the full detail blob for one step.
func (s *ExplorationStore) ActivityDetail(id int64) (string, error) {
	var d sql.NullString
	err := s.db.QueryRow(`SELECT detail FROM activity WHERE id=$1 AND exploration_id=$2`, id, s.expID).Scan(&d)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return d.String, err
}

// scanTrace reads the summary-only column set shared by the worker-trace tools
// (ActivityTrace / ActivityTraceSearch). Detail is never selected here — it is
// pulled separately, on demand, via ActivityByIDs.
func scanTrace(rows *sql.Rows) ([]Activity, error) {
	defer rows.Close() // Scan 出错提前返回时连接只能等 GC 终结器
	out := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Worker, &a.Kind, &a.Tool, &a.IsError, &a.Summary); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const traceCols = `id, node_id, COALESCE(worker,''), COALESCE(kind,''), COALESCE(tool,''), is_error, COALESCE(summary,'')`

// ActivityTrace lists one work's steps (by intent/node id) for the trace tools:
// summaries only (detail is lazy — fetch via ActivityByIDs). thinking/usage rows
// are dropped so the caller sees the work's actions + observations, not the
// model's internal reasoning or token-accounting noise.
func (s *ExplorationStore) ActivityTrace(nodeID int64, limit int) ([]Activity, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.Query(`SELECT `+traceCols+`
FROM activity WHERE exploration_id=$1 AND node_id=$2 AND kind NOT IN ('thinking','usage')
ORDER BY id LIMIT $3`, s.expID, nodeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTrace(rows)
}

// ActivityTraceForTerminalIntent returns one inherited work trace only while its
// source intent is still terminal at query time.
func (s *ExplorationStore) ActivityTraceForTerminalIntent(nodeID int64, limit int) ([]Activity, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.Query(`SELECT a.id, a.node_id, COALESCE(a.worker,''), COALESCE(a.kind,''), COALESCE(a.tool,''), a.is_error, COALESCE(a.summary,'')
	FROM activity a
	JOIN exploration_nodes n ON n.id=a.node_id AND n.exploration_id=a.exploration_id
	WHERE a.exploration_id=$1 AND a.node_id=$2 AND n.kind='intent'
	  AND n.state IN ('done','blocked','exhausted','stopped')
	  AND a.kind NOT IN ('thinking','usage')
	ORDER BY a.id LIMIT $3`, s.expID, nodeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTrace(rows)
}

// ActivityTraceSearch finds steps whose summary OR detail matches q
// (case-insensitive), returning summaries only. nodeID != nil scopes to one work;
// nil searches across ALL works (node_id IS NOT NULL — planner/main steps have no
// node_id, so this cleanly means "worker traces"). thinking/usage rows dropped.
func (s *ExplorationStore) ActivityTraceSearch(nodeID *int64, q string, limit int) ([]Activity, error) {
	if limit <= 0 {
		limit = 100
	}
	like := "%" + q + "%"
	var rows *sql.Rows
	var err error
	if nodeID != nil {
		rows, err = s.db.Query(`SELECT `+traceCols+`
FROM activity WHERE exploration_id=$1 AND node_id=$2 AND kind NOT IN ('thinking','usage')
AND (summary ILIKE $3 OR detail ILIKE $3) ORDER BY id LIMIT $4`, s.expID, *nodeID, like, limit)
	} else {
		rows, err = s.db.Query(`SELECT `+traceCols+`
FROM activity WHERE exploration_id=$1 AND node_id IS NOT NULL AND kind NOT IN ('thinking','usage')
AND (summary ILIKE $2 OR detail ILIKE $2) ORDER BY id LIMIT $3`, s.expID, like, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTrace(rows)
}

// ActivityTraceSearchForTerminalIntent is the scoped inherited search variant;
// terminal eligibility is evaluated by the same statement that reads the rows.
func (s *ExplorationStore) ActivityTraceSearchForTerminalIntent(nodeID int64, q string, limit int) ([]Activity, error) {
	if limit <= 0 {
		limit = 100
	}
	like := "%" + q + "%"
	rows, err := s.db.Query(`SELECT a.id, a.node_id, COALESCE(a.worker,''), COALESCE(a.kind,''), COALESCE(a.tool,''), a.is_error, COALESCE(a.summary,'')
	FROM activity a
	JOIN exploration_nodes n ON n.id=a.node_id AND n.exploration_id=a.exploration_id
	WHERE a.exploration_id=$1 AND a.node_id=$2 AND n.kind='intent'
	  AND n.state IN ('done','blocked','exhausted','stopped')
	  AND a.kind NOT IN ('thinking','usage')
	  AND (a.summary ILIKE $3 OR a.detail ILIKE $3)
	ORDER BY a.id LIMIT $4`, s.expID, nodeID, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTrace(rows)
}

// ActivityTraceSearchTerminalIntents searches inherited worker history without
// exposing planner/main rows or work that is still open/running in the source.
func (s *ExplorationStore) ActivityTraceSearchTerminalIntents(q string, limit int) ([]Activity, error) {
	if limit <= 0 {
		limit = 100
	}
	like := "%" + q + "%"
	rows, err := s.db.Query(`SELECT a.id, a.node_id, COALESCE(a.worker,''), COALESCE(a.kind,''), COALESCE(a.tool,''), a.is_error, COALESCE(a.summary,'')
	FROM activity a
	JOIN exploration_nodes n ON n.id=a.node_id AND n.exploration_id=a.exploration_id
	WHERE a.exploration_id=$1 AND n.kind='intent'
	  AND n.state IN ('done','blocked','exhausted','stopped')
	  AND a.kind NOT IN ('thinking','usage')
	  AND (a.summary ILIKE $2 OR a.detail ILIKE $2)
	ORDER BY a.id LIMIT $3`, s.expID, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTrace(rows)
}

// AssetRef is a compact exploration node (intent/fact/finding) that references an
// asset via an anchor — for the coverage graph's node drawer.
type AssetRef struct {
	ID           int64  `json:"id"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	Summary      string `json:"summary"`
	SourceTaskID int64  `json:"source_task_id,omitempty"`
	Inherited    bool   `json:"inherited,omitempty"`
}

// AssetRefs returns the intents / facts / findings in THIS exploration anchored to
// the given asset id (newest first) — what this task tested / concluded about it.
func (s *ExplorationStore) AssetRefs(assetID int64) ([]AssetRef, error) {
	if assetID <= 0 {
		return []AssetRef{}, nil
	}
	rows, err := s.db.Query(`
SELECT en.id, en.kind, en.state, en.payload
FROM exploration_anchors ea
JOIN exploration_nodes en ON en.id = ea.node_id
WHERE ea.asset_id = $1 AND en.exploration_id = $2 AND en.kind IN ('intent','fact','finding')
ORDER BY en.id DESC`, assetID, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssetRef{}
	for rows.Next() {
		var r AssetRef
		var payload []byte
		if err := rows.Scan(&r.ID, &r.Kind, &r.State, &payload); err != nil {
			return nil, err
		}
		var p map[string]any
		_ = json.Unmarshal(payload, &p)
		for _, k := range []string{"summary", "text"} {
			if v, ok := p[k].(string); ok && strings.TrimSpace(v) != "" {
				r.Summary = v
				break
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActivityTraceSearchExcluding keyword-searches every node's steps in this
// exploration EXCEPT one node's own (excludeNodeID) — so a worker's
// search_all_worker_traces doesn't return its own in-progress trace (which is
// already in its context). excludeNodeID<=0 → no exclusion (searches all nodes).
func (s *ExplorationStore) ActivityTraceSearchExcluding(excludeNodeID int64, q string, limit int) ([]Activity, error) {
	if excludeNodeID <= 0 {
		return s.ActivityTraceSearch(nil, q, limit)
	}
	if limit <= 0 {
		limit = 100
	}
	like := "%" + q + "%"
	rows, err := s.db.Query(`SELECT `+traceCols+`
FROM activity WHERE exploration_id=$1 AND node_id IS NOT NULL AND node_id <> $2
AND kind NOT IN ('thinking','usage')
AND (summary ILIKE $3 OR detail ILIKE $3) ORDER BY id LIMIT $4`, s.expID, excludeNodeID, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTrace(rows)
}

// ActivityByIDs loads full detail for specific step ids (the trace drill-down),
// scoped to this exploration. thinking rows are skipped (never returned, even if
// their id is asked for). Order is ascending id, not the input order.
func (s *ExplorationStore) ActivityByIDs(ids []int64) ([]Activity, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids)+1)
	args[0] = s.expID
	for i, id := range ids {
		ph[i] = fmt.Sprintf("$%d", i+2)
		args[i+1] = id
	}
	rows, err := s.db.Query(`SELECT id, node_id, COALESCE(kind,''), COALESCE(tool,''), is_error, COALESCE(detail,'')
FROM activity WHERE exploration_id=$1 AND kind<>'thinking' AND id IN (`+strings.Join(ph, ",")+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Kind, &a.Tool, &a.IsError, &a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ActivityByIDsForTerminalIntents is the inherited-detail read boundary. It
// deliberately excludes node-less planner/main rows, non-intent activities, live
// source work, and thinking. Local callers that need legacy behavior use
// ActivityByIDs instead.
func (s *ExplorationStore) ActivityByIDsForTerminalIntents(ids []int64) ([]Activity, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids)+1)
	args[0] = s.expID
	for i, id := range ids {
		ph[i] = fmt.Sprintf("$%d", i+2)
		args[i+1] = id
	}
	rows, err := s.db.Query(`SELECT a.id, a.node_id, COALESCE(a.kind,''), COALESCE(a.tool,''), a.is_error, COALESCE(a.detail,'')
	FROM activity a
	JOIN exploration_nodes n ON n.id=a.node_id AND n.exploration_id=a.exploration_id
		WHERE a.exploration_id=$1 AND a.kind NOT IN ('thinking','usage') AND n.kind='intent'
	  AND n.state IN ('done','blocked','exhausted','stopped')
	  AND a.id IN (`+strings.Join(ph, ",")+`) ORDER BY a.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Kind, &a.Tool, &a.IsError, &a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AddStandaloneFinding writes a finding to the standalone findings table, which
// persists across task deletion (task_id / node_id become NULL when the task or
// exploration node is deleted). taskID and nodeID may be 0 (stored as NULL).
func (s *ExplorationStore) AddStandaloneFinding(taskID, nodeID int64, vulnclass, name, severity, summary, evidence, worker string, assetIDs []int64) (int64, error) {
	return s.db.AddFinding(taskID, nodeID, vulnclass, name, severity, summary, evidence, worker, assetIDs)
}

// =====================================================================
// L3 反向索引：探索节点 ↔ finding
//
// L3 **不新建图引擎**：反向索引 = 节点 payload 上记引用 + 列上的表达式索引。
// 读面（NodesForFinding）与写面（LinkNodeToFinding / linkNodeToFindingTx）
// 都在这一节。
// =====================================================================

// linkNodeToFindingSQL 把 finding 引用与流量快照 id 写进节点 payload。
//
// ⚠️ finding_id 存成 **text**：payload 是 agent 可写的 JSONB，同一列上完全可能
// 出现非数字值；索引表达式必须跟着用文本形态（db/schema_strategy.sql 的
// idx_exploration_nodes_finding_ref）—— 用 ::bigint 的话非数字值会让建索引
// 直接抛错，把整次迁移打挂。
//
// traffic_ids 取【并集】：|| 只在顶层合并，数组整体替换会把先前记下的快照 id
// 抹掉（反向索引就此少一条证据）；并集既不重复记，也不丢。
//
// ⚠️ jsonb_typeof 那层保护不是防御性冗余：payload 由 agent 写，traffic_ids
// 可能压根不是数组（agent 塞了个字符串进去）—— 直接 jsonb_array_elements_text
// 会抛错，把漏洞落库整条拖挂。
//
// content_version 递增：payload 变了，节点内容就变了，折叠摘要的缓存正文必须
// 失效（§5.3 的 content_version 语义）。
const linkNodeToFindingSQL = `
UPDATE exploration_nodes
   SET payload = payload || jsonb_build_object(
           'finding_id', $2::text,
           'traffic_ids', (
               SELECT COALESCE(jsonb_agg(DISTINCT e ORDER BY e), '[]'::jsonb)
                 FROM jsonb_array_elements_text(
                        CASE WHEN jsonb_typeof(payload->'traffic_ids') = 'array'
                             THEN payload->'traffic_ids'
                             ELSE '[]'::jsonb END
                        || to_jsonb($3::text[])) AS t(e))),
       content_version = content_version + 1
 WHERE id = $1 AND exploration_id = $4`

// normalizeTrafficIDs 去掉空串，并保证返回非 nil。
//
// 非 nil 是必需的：驱动把 nil slice 编码成 SQL NULL，to_jsonb(NULL::text[]) 会
// 让 payload 里的 traffic_ids 变成 null（而不是数组），反查的 @> containment
// 随即失效。
func normalizeTrafficIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// LinkNodeToFinding 把 finding id 与它绑定的流量快照 id 记进 finding 节点的
// payload，让 L3 的反向索引可以从任意 finding 反查到它的 intent / fact / asset。
//
// 为什么记在 payload 而不是加列：exploration_nodes.payload 已经是 JSONB，
// 加列要动 db/schema.sql（别的单元持有）且要改 Node 结构；而 payload + 表达式
// 索引足够，且**不引入新图引擎**（Sir 2026-10-29 的明确边界）。
//
// 幂等：payload || jsonb_build_object 是合并语义，重复调用不产生副作用
// （traffic_ids 取并集：既不重复记，也不抹掉先前记下的）。
//
// 节点必须属于本探索：跨探索串引用会把别的任务的节点拉进本任务的图里。
func (s *ExplorationStore) LinkNodeToFinding(nodeID, findingID int64, trafficIDs []string) error {
	if nodeID <= 0 || findingID <= 0 {
		return errors.New("节点与漏洞 id 必须都大于 0")
	}
	res, err := s.db.Exec(linkNodeToFindingSQL, nodeID, strconv.FormatInt(findingID, 10),
		normalizeTrafficIDs(trafficIDs), s.expID)
	if err != nil {
		return fmt.Errorf("回写 finding 引用失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取回写 finding 引用影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("节点不存在或不属于本探索: %d", nodeID)
	}
	return nil
}

// linkNodeToFindingTx 与 LinkNodeToFinding 同一套语义，但跑在调用方的事务里。
//
// 漏洞落库路径必须用它：回写若落在【另一个事务】里，就会出现「漏洞已落库、
// 节点还没回写」的窗口 —— 反向索引静默漏掉一条证据，而且没有任何报错。
func linkNodeToFindingTx(tx *sql.Tx, explorationID, nodeID, findingID int64, trafficIDs []string) error {
	if nodeID <= 0 || findingID <= 0 {
		return errors.New("节点与漏洞 id 必须都大于 0")
	}
	if _, err := tx.Exec(linkNodeToFindingSQL, nodeID, strconv.FormatInt(findingID, 10),
		normalizeTrafficIDs(trafficIDs), explorationID); err != nil {
		return fmt.Errorf("回写 finding 引用失败: %w", err)
	}
	return nil
}

// NodesForFinding 从一条 finding 反查回它的探索节点（走 payload 表达式索引）。
//
// ⚠️ 为什么要 join findings 复核：payload 是 agent 可写的 JSONB，agent 可以往
// 任意节点里塞一个别人的 finding_id。只认 payload 就会把那种伪造行当成
// 「这条漏洞的节点」返回 —— 反向索引指向一个不相干的节点。findings.node_id
// 才是「这条漏洞就是这个节点」的权威事实。
//
// ⚠️ 范围：这里**不返回资产上下文**。节点的资产必须经范围注入的查询取
// （AssetStore.ScopedAssetIDs / ScopeFragmentFor）—— 直接查 assets 全表会把
// 范围外资产的存在性泄露出去，「这个 id 存在」本身就是情报。这是安全前提，
// 不是性能选择。
func (s *ExplorationStore) NodesForFinding(findingID int64) ([]*Node, error) {
	if findingID <= 0 {
		return nil, errors.New("漏洞 id 必须大于 0")
	}
	rows, err := s.db.Query(`
SELECT `+nodeCols+` FROM exploration_nodes
 WHERE exploration_id=$1 AND kind='finding'
   AND id = (SELECT node_id FROM findings WHERE id=$2)
   AND payload->>'finding_id' = $2::text`, s.expID, findingID)
	if err != nil {
		return nil, fmt.Errorf("按漏洞反查节点失败: %w", err)
	}
	defer rows.Close()
	return scanNodes(rows)
}

// LatestHandoffFact 返回本探索图里最新一条 subtype=handoff 的事实（P3 继任注入）。
// 没有则 nil。范围：整个 exploration（跨意图）——继承语义是"分支上最新上下文"，
// 简化为图内最新一条，够用且可预期（方案 v3.1 §7.4）。
func (s *ExplorationStore) LatestHandoffFact() (*Node, error) {
	var id int64
	err := s.db.QueryRow(`SELECT n.id FROM exploration_nodes n
WHERE n.exploration_id=$1 AND n.kind=$2 AND n.payload->>'subtype'='handoff'
ORDER BY n.id DESC LIMIT 1`, s.expID, KindFact).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return s.GetNode(id)
}

// IntentHasHandoffFact 报某意图是否已产出 handoff 事实（engine 兜底裸退出判定）。
func (s *ExplorationStore) IntentHasHandoffFact(intentID int64) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1
FROM exploration_edges e
JOIN exploration_nodes n ON n.id=e.dst_id AND n.exploration_id=e.exploration_id
WHERE e.exploration_id=$1 AND e.src_id=$2 AND e.rel=$3 AND n.kind=$4
  AND n.payload->>'subtype'='handoff')`,
		s.expID, intentID, RelYields, KindFact).Scan(&ok)
	return ok, err
}

// SetFactState 是 fact 三态（P4）的确定性转移：candidate → verified | refuted。
// 纪律（方案 v3.1 §8.2）：模型不能自评门禁——调用方必须是复核 lane（review_fact
// 工具只绑 mainagent）；refuted 必须带理由；旧值 confirmed/dismissed 不经本函数
// 改动（惰性升级：读侧把 confirmed 视同 verified）。
func (s *ExplorationStore) SetFactState(factID int64, state, reason, reviewer string) error {
	if state != "verified" && state != "refuted" {
		return fmt.Errorf("目标态只能是 verified|refuted，收到 %q", state)
	}
	if state == "refuted" && strings.TrimSpace(reason) == "" {
		return fmt.Errorf("refuted 必须带理由（保留血缘可追溯）")
	}
	res, err := s.db.Exec(`UPDATE exploration_nodes SET state=$2
WHERE id=$1 AND kind=$3 AND state='candidate'`, factID, state, KindFact)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取 fact 状态迁移影响行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("fact #%d 不存在、不是 fact、或不在 candidate 态（只允许 candidate → verified/refuted）", factID)
	}
	_ = reviewer
	return nil
}

// RefutedFactSummaries 读全库 fact 三态里 refuted 态的结论摘要（近 limit 条，
// 新在前）。X2（方案 v10 §6 T3）晋级复盘门用它做「不撞证伪池」判定 ——
// 复用 fact 三态的 refuted 态定义（kind='fact' AND state='refuted'，与
// SetFactState 的转移目标同源，不另立一套「证伪」词汇）。
func (d *DB) RefutedFactSummaries(limit int) ([]string, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.Query(`SELECT COALESCE(payload->>'summary','')
FROM exploration_nodes WHERE kind=$1 AND state='refuted'
ORDER BY id DESC LIMIT $2`, KindFact, limit)
	if err != nil {
		return nil, fmt.Errorf("读 fact 证伪池失败: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("读 fact 证伪池失败: %w", err)
		}
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// BlockedIntentIDs 列出 blocked 状态的意图 id（v4.1 收尾审计报告用：
// done 不许掩盖没跑成的意图）。
func (s *ExplorationStore) BlockedIntentIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='blocked' ORDER BY id`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RunningIntentIDs 列出当前 running 状态的意图 id（B6 升级路径用：连续拒绝
// 达阈值时把在跑的意图转 blocked）。
func (s *ExplorationStore) RunningIntentIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='running' ORDER BY id`, s.expID)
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

// SetIntentBlockedWithReason 把一个 open/running 的意图置为 blocked 并写明原因
// （方案 v3 缺陷 B6：连续同类拒绝达阈值的升级出口——意图停在这里等人处理，
// 而不是让 worker 继续撞同一堵墙）。幂等：已是终态的意图不再改写。
func (s *ExplorationStore) SetIntentBlockedWithReason(id int64, reason string) (bool, error) {
	res, err := s.db.Exec(`UPDATE exploration_nodes
SET state='blocked', blocked_reason=$2, content_version=content_version+1, completed_at=now()
WHERE id=$1 AND exploration_id=$3 AND kind='intent' AND state IN ('open','running')`, id, reason, s.expID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// CountIntents 统计该探索图上意图节点的总数（不含 deleted）——C4 停滞闸用它
// 对比规划轮前后的意图数量判断「本轮 0 意图产出」。
func (s *ExplorationStore) CountIntents() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state<>'deleted'`, s.expID).Scan(&n)
	return n, err
}

// LastIntentToolResult 取该意图最近一条工具结果的摘要（C6 bare-exit marker 的
// 摘要来源：转录里最后的真实产出）。没有返回 ""。
func (s *ExplorationStore) LastIntentToolResult(intentID int64) string {
	var summary sql.NullString
	err := s.db.QueryRow(`SELECT summary FROM activity
WHERE node_id=$1 AND kind='tool_result' ORDER BY id DESC LIMIT 1`, intentID).Scan(&summary)
	if err != nil || !summary.Valid {
		return ""
	}
	return summary.String
}
