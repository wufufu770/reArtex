package db

// cve_component_cache.go：CVE 按「组件名 + 精确版本」的跨任务共享缓存（任务 3.1）。
//
// 范式沿用 db/knowledge_cache.go（确定性 SHA-256 键 + 30min TTL + 写失效 +
// 调度器周期清扫 + 有界容量），与 per-task 的 cve_hints 台账完全分离。
// 生产链：cveintel.Client 通过 ComponentCacheStore 接口读写本层，db.MatchCVEToAssets
// 在真实版本求值器上按组件名+精确版本查询与回填；写入只允许 B-05 三态与
// unverified，绝不上游失败缓存成确定结论。缓存是纯优化层：读失败降级为 miss，
// 写失败只记日志，不打断精判与 cve_feed 的 fail-closed 语义。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/cveintel"
)

const (
	// CVECacheTTLDefault 是共享缓存默认存活期（与 knowledge_cache 同口径 30 分钟）。
	CVECacheTTLDefault = 30 * time.Minute
	// CVECacheMaxEntries 是共享缓存行数上限（超限按 fetched_at 最旧驱逐）。
	CVECacheMaxEntries = 512
)

// cveCacheVerdictSet 与 cveintel 的三态白名单对齐 + unverified（未验证结果）。
var cveCacheVerdictSet = map[string]bool{
	"affected": true, "not_affected": true, "maybe": true, "unverified": true,
}

// CVEComponentCacheGet 取一条未过期的共享缓存结果；miss = (nil, false, nil)。
// 命中即 hit_count+1（单条原子 UPDATE ... RETURNING，同 KnowledgeCacheGet）。
func (d *DB) CVEComponentCacheGet(key string) (json.RawMessage, bool, error) {
	if strings.TrimSpace(key) == "" {
		return nil, false, fmt.Errorf("cve_component_cache: cache_key 必填")
	}
	if err := d.EnsureCVEMatchSchema(); err != nil {
		return nil, false, err
	}
	var result json.RawMessage
	err := d.QueryRow(`UPDATE cve_component_cache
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

// CVEComponentCachePut 写一条共享缓存（UPSERT + 容量封顶）。verdict 必须落在
// B-05 三态或 unverified——任何「confirmed/verified」形态一律拒绝。
func (d *DB) CVEComponentCachePut(key, scope, component, exactVersion, cveID, verdict, source string,
	result json.RawMessage, ttl time.Duration) error {
	if strings.TrimSpace(key) == "" || len(result) == 0 || !json.Valid(result) {
		return fmt.Errorf("cve_component_cache: cache_key/result 必填且 result 须为合法 JSON")
	}
	if verdict = strings.TrimSpace(verdict); verdict == "" {
		verdict = "unverified"
	}
	if !cveCacheVerdictSet[verdict] {
		return fmt.Errorf("cve_component_cache: verdict %q 非法（只收 affected/not_affected/maybe/unverified）", verdict)
	}
	if err := d.EnsureCVEMatchSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO cve_component_cache
		(cache_key, scope, component, exact_version, cve_id, verdict, source, result, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8, now() + ($9 || ' seconds')::interval)
		ON CONFLICT (cache_key) DO UPDATE SET
			scope=EXCLUDED.scope, component=EXCLUDED.component, exact_version=EXCLUDED.exact_version,
			cve_id=EXCLUDED.cve_id, verdict=EXCLUDED.verdict, source=EXCLUDED.source,
			result=EXCLUDED.result, fetched_at=now(), expires_at=EXCLUDED.expires_at`,
		key, scope, component, exactVersion, cveID, verdict, source, result,
		strconv.FormatInt(int64(ttl.Seconds()), 10))
	if err != nil {
		return err
	}
	// 有界容量：按 fetched_at 升序淘汰超出上限的最旧行（确定性，键兜底）。
	_, err = d.Exec(`DELETE FROM cve_component_cache WHERE cache_key IN (
		SELECT cache_key FROM cve_component_cache ORDER BY fetched_at DESC, cache_key ASC OFFSET $1)`,
		CVECacheMaxEntries)
	return err
}

// CVEComponentCacheInvalidateComponent 写失效：按组件名 + 精确版本删除共享缓存行
// （exactVersion 为空时失效该组件全部版本）。纯优化层，表未建时静默成功。
func (d *DB) CVEComponentCacheInvalidateComponent(component, exactVersion string) error {
	component = strings.TrimSpace(component)
	if component == "" {
		return fmt.Errorf("cve_component_cache: component 必填")
	}
	_, err := d.Exec(`DELETE FROM cve_component_cache
		WHERE lower(component)=lower($1) AND ($2='' OR exact_version=$2)`, component, strings.TrimSpace(exactVersion))
	if isUndefinedTableErr(err) {
		return nil
	}
	return err
}

// PurgeExpiredCVEComponentCache 删除已过期共享缓存行，由调度器既有周期清扫复用。
func (d *DB) PurgeExpiredCVEComponentCache() (int64, error) {
	res, err := d.Exec(`DELETE FROM cve_component_cache WHERE expires_at < now()`)
	if isUndefinedTableErr(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EnsureCVEComponentCacheStore 让 db.DB 显式满足 cveintel.ComponentCacheStore
// （编译期断言；运行期由 server.cveIntelClient 挂接）。
var _ cveintel.ComponentCacheStore = (*DB)(nil)

// CVEComponentCachedVerdict 是 db 层按「组件名 + 精确版本」读回的三态判定。
type CVEComponentCachedVerdict struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

// cveEvalCacheKey 把 MatchCVEToAssets 的一次区间求值映射到共享缓存键
// （精确版本 + 规范化 ranges JSON；额外返回规范化 ranges 供回填）。
// 键与 cveintel.Client.matchCall(EvaluateRanges) 完全一致（同一键空间）：
// 区间纯求值只取决于生态 + 精确版本 + ranges，组件名仅落 DB 的 component
// 列供观测，避免双层各自写一份缓存。
func cveEvalCacheKey(ecosystem, _ /* component */, version string, ranges []cveintel.Range) (key, extra string) {
	b, err := json.Marshal(ranges)
	if err != nil {
		return "", ""
	}
	extra = string(b)
	return cveintel.ComponentCacheKey(cveintel.CacheScopeEvaluateRanges, ecosystem, "", version, extra), extra
}

// cveEvalCacheRead 按共享缓存键读回三态判定与 reason；miss/损坏一律返回 false。
func (d *DB) cveEvalCacheRead(key string) (RangeVerdict, string, bool) {
	raw, hit, err := d.CVEComponentCacheGet(key)
	if err != nil {
		logCVEComponentCacheErr("读取", err)
		return "", "", false
	}
	if !hit {
		return "", "", false
	}
	var cv CVEComponentCachedVerdict
	if err := json.Unmarshal(raw, &cv); err != nil {
		logCVEComponentCacheErr("读取解码", err)
		return "", "", false
	}
	switch RangeVerdict(cv.Verdict) {
	case VerdictAffected, VerdictNotAffected, VerdictMaybe:
		return RangeVerdict(cv.Verdict), cv.Reason, true
	default:
		return "", "", false // 绝不把 unverified 当确定结论
	}
}

// logCVEComponentCacheErr 统一观测缓存读写失败（不打断主链）。
func logCVEComponentCacheErr(op string, err error) {
	if err != nil {
		log.Printf("[cve-component-cache] %s 失败（忽略）: %v", op, err)
	}
}
