package db

// G-04 知识缓存——PostgreSQL 表 knowledge_cache + 查/存/失效三件事（不引入
// Redis/新组件，不换技术栈）。缓存层不做排序/打分（打分仍在检索层），只做
// 「给定确定性键，短 TTL 内返回同一次检索的结构化结果」。
//
// 口径：
//   - 键 = SHA-256(scope + 归一化查询文本 + topK + 排序后的过滤条件)；
//   - 值 = 结构化检索结果（条目 id/标题/摘要/score/来源等），不缓存原始全文
//     大块（正文本体仍按需走各自的 get 加载路径）；
//   - TTL 默认 30 分钟（KnowledgeCacheTTLDefault）；过期行由调度器的既有
//     周期清扫复用（db.PurgeExpiredKnowledgeCache，不新增常驻进程）；
//   - 写失效：新打法落库/知识晋级（curator）/记忆写入与晋升的写路径显式调
//     KnowledgeCacheInvalidateScope——失效调用点落在知识写入处，缓存层不猜；
//   - 敏感复核在 agent 侧薄封装（agent/knowledge.go）：命中/写入前按敏感判定
//     复核，命中敏感标记的结果不入缓存、不出缓存——db 层只存不发。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// KnowledgeCacheTTLDefault 是知识缓存条目的默认存活期（卡面口径 30 分钟）。
const KnowledgeCacheTTLDefault = 30 * time.Minute

// 知识缓存 scope 常量。'legacy' 仍为卡面预留；'kb' 在 arch/2.5 启用为
// skills/kb 命中正文检索面（可见 skills + active 策略摘要）。
const (
	KnowledgeScopeStrategy = "strategy" // 策略库检索（SearchActiveStrategies 面）
	KnowledgeScopeMemory   = "memory"   // 平台记忆混合检索（卡面 amber 记忆——H-02 外部 Amber 工具接入时另起 scope）
	KnowledgeScopeKB       = "kb"       // skills/kb 命中正文（arch/2.5）
	KnowledgeScopeLegacy   = "legacy"   // 预留
)

const knowledgeCacheSchema = `
CREATE TABLE IF NOT EXISTS knowledge_cache (
    cache_key   TEXT PRIMARY KEY,
    scope       TEXT NOT NULL,
    query_hash  TEXT NOT NULL DEFAULT '',
    result      JSONB NOT NULL,
    hit_count   INTEGER NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    last_hit_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_knowledge_cache_scope_exp ON knowledge_cache(scope, expires_at);
`

// knowledgeCacheSchemaReady 记录某个连接池已经应用过 knowledge_cache 的 DDL
// （与 llmUsageSchemaReady 同款：键 = 连接池指针）。
var knowledgeCacheSchemaReady sync.Map

// EnsureKnowledgeCacheSchema creates the knowledge_cache table if not exists.
func (d *DB) EnsureKnowledgeCacheSchema() error {
	if _, ok := knowledgeCacheSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(knowledgeCacheSchema); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	knowledgeCacheSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// normalizeKnowledgeQuery 归一化查询文本：小写 + 空白折叠 + 去首尾标点空白
// ——同一句查询的标点/空白抖动必须命中同一条缓存。
func normalizeKnowledgeQuery(query string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	return strings.Trim(norm, " \t.,;:!?、。，；：！？")
}

// sortedFilters 把过滤条件按 key 排序拼成稳定字符串（map 遍历无序，不排序
// 就会同一条件集算出不同键）。
func sortedFilters(filters map[string]string) string {
	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(filters[k])
		b.WriteByte('\n')
	}
	return b.String()
}

// KnowledgeCacheKey 归一化查询文本后算缓存键：SHA-256(scope \n norm(query) \n
// topK \n sorted(filters))。归一化只影响键，不影响传给检索层的原文。
func KnowledgeCacheKey(scope, query string, topK int, filters map[string]string) string {
	h := sha256.Sum256([]byte(scope + "\n" + normalizeKnowledgeQuery(query) + "\n" + strconv.Itoa(topK) + "\n" + sortedFilters(filters)))
	return hex.EncodeToString(h[:])
}

// KnowledgeTenant 是知识缓存条目的租户/范围身份。
//
// arch/2.5：原 knowledge_cache 键无 task/company 维度（跨租户共享，隔离只依赖
// agent 侧敏感复核单点防线）。把企业上下文带进缓存前，检索调用方必须用
// KnowledgeTenantCacheKey / KnowledgeTenantFilters 把租户身份并进键。
type KnowledgeTenant struct {
	CompanyIDs []int64 // 任务归属企业集合（排序去重后入键）
	TaskID     int64   // 0 = 无任务上下文（纯对话）
	AgentKey   string  // agent 身份（可见 skills 随 agent 变化）
	ScopeKey   string  // 可选二级隔离（例如可见技能集合指纹）
}

// knowledgeTenantFilterKeys 是租户保留的过滤字段名；调用方 filters 不允许覆盖。
var knowledgeTenantFilterKeys = map[string]bool{
	"tenant_companies": true,
	"tenant_task":      true,
	"tenant_agent":     true,
	"tenant_scope":     true,
}

// KnowledgeTenantFilters 把租户身份确定性合并进 filters，复用 KnowledgeCacheKey
// 的归一化与排序逻辑；租户保留键以 tenant 为准（防调用方伪造）。
func KnowledgeTenantFilters(tenant KnowledgeTenant, filters map[string]string) map[string]string {
	out := make(map[string]string, len(filters)+len(knowledgeTenantFilterKeys))
	for k, v := range filters {
		if !knowledgeTenantFilterKeys[k] {
			out[k] = v
		}
	}
	companies := append([]int64(nil), tenant.CompanyIDs...)
	sort.Slice(companies, func(i, j int) bool { return companies[i] < companies[j] })
	parts := make([]string, 0, len(companies))
	var prev int64
	for i, c := range companies {
		if i > 0 && c == prev {
			continue
		}
		prev = c
		parts = append(parts, strconv.FormatInt(c, 10))
	}
	out["tenant_companies"] = strings.Join(parts, ",")
	out["tenant_task"] = strconv.FormatInt(tenant.TaskID, 10)
	out["tenant_agent"] = strings.TrimSpace(tenant.AgentKey)
	out["tenant_scope"] = strings.TrimSpace(tenant.ScopeKey)
	return out
}

// KnowledgeTenantCacheKey 算带租户维度的确定性缓存键。
func KnowledgeTenantCacheKey(scope, query string, topK int, tenant KnowledgeTenant, filters map[string]string) string {
	return KnowledgeCacheKey(scope, query, topK, KnowledgeTenantFilters(tenant, filters))
}

// KnowledgeCacheEntry 是一次缓存命中（已过滤过期行）。
type KnowledgeCacheEntry struct {
	CacheKey string          `json:"cache_key"`
	Scope    string          `json:"scope"`
	Result   json.RawMessage `json:"result"`
	HitCount int             `json:"hit_count"`
}

// KnowledgeCacheGet 取一条未过期的缓存结果；miss = (nil, nil)。命中即
// hit_count+1（观测口径：卡面验收「第二次命中缓存 hit_count=1」——RETURNING
// hit_count-1 精确保留递增前的值）。
//
// KNOW-CACHE-1RTT-1：原「SELECT 命中后再 UPDATE」两次往返合并为单条原子
// UPDATE ... RETURNING（省 1 RTT + 1 次索引查找，且不再吞掉命中计数更新错误）。
func (d *DB) KnowledgeCacheGet(key string) (*KnowledgeCacheEntry, error) {
	if err := d.EnsureKnowledgeCacheSchema(); err != nil {
		return nil, err
	}
	var e KnowledgeCacheEntry
	err := d.QueryRow(`UPDATE knowledge_cache
		SET hit_count=hit_count+1, last_hit_at=now()
		WHERE cache_key=$1 AND expires_at > now()
		RETURNING cache_key, scope, result, hit_count-1`, key).
		Scan(&e.CacheKey, &e.Scope, &e.Result, &e.HitCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// KnowledgeCachePut 写一条缓存（UPSERT：同键刷新结果与过期时间）。
// result 必须已是结构化 JSON（调用方负责敏感复核——见 agent/knowledge.go）。
func (d *DB) KnowledgeCachePut(key, scope string, result json.RawMessage, ttl time.Duration) error {
	if err := d.EnsureKnowledgeCacheSchema(); err != nil {
		return err
	}
	// interval 用秒数文本形态拼接（pgx 从 `||` 推断 $4 为 TEXT——必须传字符串），
	// 避免依赖 Go duration 字符串与 PG interval 文法的兼容性（负 TTL = 立即过期，
	// 测试与失效场景直接可用）。
	_, err := d.Exec(`INSERT INTO knowledge_cache(cache_key, scope, result, expires_at)
		VALUES ($1,$2,$3, now() + ($4 || ' seconds')::interval)
		ON CONFLICT (cache_key) DO UPDATE SET result=EXCLUDED.result, expires_at=EXCLUDED.expires_at, scope=EXCLUDED.scope`,
		key, scope, result, strconv.FormatInt(int64(ttl.Seconds()), 10))
	return err
}

// KnowledgeCacheInvalidateScope 按 scope 失效（知识写入方调用）。缓存是纯
// 优化层：表还不存在（写路径早于任何读路径）时静默成功，绝不让失效调用
// 打破写入方。
func (d *DB) KnowledgeCacheInvalidateScope(scope string) error {
	_, err := d.Exec(`DELETE FROM knowledge_cache WHERE scope=$1`, scope)
	if isUndefinedTableErr(err) {
		return nil
	}
	return err
}

// KnowledgeInvalidateStrategyScopes 失效策略激活面涉及的两个 scope。
// skills/kb 命中正文（KnowledgeScopeKB）来自可见 skills + active 策略摘要 ⇒
// 策略新建/晋级/退役/墓碑/复活的写路径必须同时失效 strategy 与 kb，
// 否则缓存会在最长 30 分钟 TTL 内继续吐旧快照。复用既有
// KnowledgeCacheInvalidateScope，缓存失效失败一律忽略（纯优化层，不打断写路径）。
func (d *DB) KnowledgeInvalidateStrategyScopes() {
	for _, scope := range []string{KnowledgeScopeStrategy, KnowledgeScopeKB} {
		if err := d.KnowledgeCacheInvalidateScope(scope); err != nil {
			log.Printf("[knowledge-cache] %s scope 失效失败（忽略）: %v", scope, err)
		}
	}
}

// PurgeExpiredKnowledgeCache 删除已过期行，返回删除数。由调度器既有周期
// 清扫复用（server/scheduler.go），不新增常驻进程。
func (d *DB) PurgeExpiredKnowledgeCache() (int64, error) {
	res, err := d.Exec(`DELETE FROM knowledge_cache WHERE expires_at < now()`)
	if isUndefinedTableErr(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// isUndefinedTableErr 判「表不存在」错误（42P01）——缓存表的 DDL 是惰性的，
// 读写外的路径（写失效/清理）必须容忍它还没被建出来。
func isUndefinedTableErr(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42P01"
	}
	return false
}

// ListKnowledgeCacheStats 按 scope 聚合缓存命中观测（G-08 优化顾问消费面）。
func (d *DB) ListKnowledgeCacheStats() ([]map[string]any, error) {
	if err := d.EnsureKnowledgeCacheSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT scope, count(*), COALESCE(sum(hit_count),0)
		FROM knowledge_cache GROUP BY 1 ORDER BY 1`)
	if err != nil {
		if isUndefinedTableErr(err) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var scope string
		var n, hits int64
		// C8-P2-1：扫描错误不得吞掉——返回后 EvaluateAdvisor 规则 4 上抛，
		// sweepTokenAdvisor 因错误不推进水位、下轮重试。
		if err := rows.Scan(&scope, &n, &hits); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"scope": scope, "entries": n, "hits": hits})
	}
	return out, rows.Err()
}
