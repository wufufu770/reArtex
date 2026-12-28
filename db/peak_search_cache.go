package db

// peak_search_cache.go：peaksearch 跨任务共享缓存 + 单任务持久化次数上限（任务 3.1）。
//
// 沿用 db/knowledge_cache.go 的确定性键 + TTL + 写失效 + 周期清扫范式；
// 只缓存三路网络检索结果（人工离线粘贴文本不缓存，避免跨任务泄漏粘贴正文）。
// 单任务配额通过单条原子 UPSERT ... WHERE count < limit 预留，跨重启持久。
// 人工专属纪律由 server/peaksearch_api.go 守住（UI 头 403 + agent 零暴露 +
// 批准才原子写 strategies/legacy），本层不提供任何自动触发路径。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/peaksearch"
)

const (
	// PeakCacheTTLDefault 是检索结果共享缓存存活期（沿用 30 分钟口径）。
	PeakCacheTTLDefault = 30 * time.Minute
	// PeakCacheMaxEntries 是检索结果共享缓存行数上限（大正文，容量较 CVE 缓存更紧）。
	PeakCacheMaxEntries = 128
	// PeakTaskQuotaMax 是单任务提议/检索次数上限（≤3 次/任务）。
	PeakTaskQuotaMax = 3
)

//go:embed schema_peak_cache.sql
var peakCacheSchemaSQL string

var peakCacheSchemaReady sync.Map

// EnsurePeakSearchCacheSchema 幂等应用 peak_search_cache / peak_task_usage DDL。
func (d *DB) EnsurePeakSearchCacheSchema() error {
	if _, ok := peakCacheSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(peakCacheSchemaSQL); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	peakCacheSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// PeakCacheGet 取一条未过期的共享检索结果；命中即 hit_count+1（单条原子往返）。
func (d *DB) PeakCacheGet(key string) (json.RawMessage, bool, error) {
	if strings.TrimSpace(key) == "" {
		return nil, false, fmt.Errorf("peak_search_cache: cache_key 必填")
	}
	if err := d.EnsurePeakSearchCacheSchema(); err != nil {
		return nil, false, err
	}
	var result json.RawMessage
	err := d.QueryRow(`UPDATE peak_search_cache
		SET hit_count=hit_count+1, last_hit_at=now()
		WHERE cache_key=$1 AND expires_at > now()
		RETURNING result`, key).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return result, true, nil
}

// PeakCachePut 写一条共享检索结果（UPSERT + 有界容量淘汰最旧行）。
func (d *DB) PeakCachePut(key, scope, pathway string, result json.RawMessage, ttl time.Duration) error {
	if strings.TrimSpace(key) == "" || strings.TrimSpace(scope) == "" || len(result) == 0 || !json.Valid(result) {
		return fmt.Errorf("peak_search_cache: key/scope/result 必填且 result 须为合法 JSON")
	}
	if err := d.EnsurePeakSearchCacheSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO peak_search_cache(cache_key, scope, pathway, result, expires_at)
		VALUES ($1,$2,$3,$4, now() + ($5 || ' seconds')::interval)
		ON CONFLICT (cache_key) DO UPDATE SET
			scope=EXCLUDED.scope, pathway=EXCLUDED.pathway, result=EXCLUDED.result,
			created_at=now(), expires_at=EXCLUDED.expires_at`,
		key, scope, pathway, result, strconv.FormatInt(int64(ttl.Seconds()), 10))
	if err != nil {
		return err
	}
	_, err = d.Exec(`DELETE FROM peak_search_cache WHERE cache_key IN (
		SELECT cache_key FROM peak_search_cache ORDER BY created_at DESC, cache_key ASC OFFSET $1)`,
		PeakCacheMaxEntries)
	return err
}

// PeakCacheInvalidateScope 按 scope 失效（授权范围/知识库写入时调用）。
func (d *DB) PeakCacheInvalidateScope(scope string) error {
	_, err := d.Exec(`DELETE FROM peak_search_cache WHERE scope=$1`, scope)
	if isUndefinedTableErr(err) {
		return nil
	}
	return err
}

// PeakCacheInvalidate 全量失效检索缓存（知识条目批准写入后调用，防重叠提示陈旧）。
func (d *DB) PeakCacheInvalidate() error {
	_, err := d.Exec(`DELETE FROM peak_search_cache`)
	if isUndefinedTableErr(err) {
		return nil
	}
	return err
}

// PurgeExpiredPeakCache 删除过期检索缓存行，由调度器既有周期清扫复用。
func (d *DB) PurgeExpiredPeakCache() (int64, error) {
	res, err := d.Exec(`DELETE FROM peak_search_cache WHERE expires_at < now()`)
	if isUndefinedTableErr(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PeakTaskQuotaReserve 原子预留一次单任务提议/检索额度。
// 返回 (已用次数, 是否允许, 错误)；超上限 allowed=false，不递增计数。
func (d *DB) PeakTaskQuotaReserve(taskID int64, limit int) (int, bool, error) {
	if taskID <= 0 || limit <= 0 {
		return 0, false, fmt.Errorf("peak_task_usage: task_id/limit 必须为正")
	}
	if err := d.EnsurePeakSearchCacheSchema(); err != nil {
		return 0, false, err
	}
	var count int
	err := d.QueryRow(`INSERT INTO peak_task_usage(task_id, search_count, last_at) VALUES ($1, 1, now())
		ON CONFLICT (task_id) DO UPDATE SET search_count=peak_task_usage.search_count+1, last_at=now()
		WHERE peak_task_usage.search_count < $2
		RETURNING search_count`, taskID, limit).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		cur, cerr := d.PeakTaskQuotaCount(taskID)
		return cur, false, cerr
	}
	if err != nil {
		return 0, false, err
	}
	return count, true, nil
}

// PeakTaskQuotaCount 读单任务已用次数（不存在 = 0）。
func (d *DB) PeakTaskQuotaCount(taskID int64) (int, error) {
	if err := d.EnsurePeakSearchCacheSchema(); err != nil {
		return 0, err
	}
	var count int
	err := d.QueryRow(`SELECT COALESCE(search_count,0) FROM peak_task_usage WHERE task_id=$1`, taskID).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return count, err
}

var _ peaksearch.ChainCache = (*DB)(nil)
