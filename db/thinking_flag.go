package db

// thinking_flag（H-06，0.15.202）—— 严格网关 reasoning 参数能力标志的持久层。
//
// 只存「该网关 endpoint+model 拒收 reasoning 字段」这一事实（reasoning_unsupported），
// 供 server/thinking_fallback.go 的运行时 fallback 直接发剥参请求（不试错）。
// 标志只影响"发不发 reasoning 字段"，不影响路由选型（G-07 不读它）。
// 进程内缓存由 server 侧持有（含 TTL 重查）；本文件只管行的读写。

import (
	"sync"
	"time"
)

const thinkingFlagSchema = `
CREATE TABLE IF NOT EXISTS llm_capability_flags (
    id          BIGSERIAL PRIMARY KEY,
    profile_name TEXT NOT NULL DEFAULT '',
    endpoint    TEXT NOT NULL DEFAULT '',
    model       TEXT NOT NULL DEFAULT '',
    flag        TEXT NOT NULL CHECK (flag IN ('reasoning_unsupported')),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (profile_name, endpoint, model, flag)
);
CREATE INDEX IF NOT EXISTS idx_llm_capability_flags_lookup ON llm_capability_flags(profile_name, endpoint, model);
`

// thinkingFlagSchemaReady 记录某个连接池已应用过本 DDL（键 = 连接池指针，
// tokenBudgetSchemaReady 同款）。
var thinkingFlagSchemaReady sync.Map

// EnsureThinkingFlagSchema 建能力标志表（幂等）。
func (d *DB) EnsureThinkingFlagSchema() error {
	if _, ok := thinkingFlagSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(thinkingFlagSchema); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	thinkingFlagSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ReasoningUnsupported 报告该网关（profile+endpoint+model）是否已探明拒收
// reasoning 字段。行不存在 ⇒ false（未知，走正常请求）。
func (d *DB) ReasoningUnsupported(profileName, endpoint, model string) (bool, error) {
	if err := d.EnsureThinkingFlagSchema(); err != nil {
		return false, err
	}
	var n int
	if err := d.DB.QueryRow(`SELECT count(*) FROM llm_capability_flags
		WHERE profile_name=$1 AND endpoint=$2 AND model=$3 AND flag='reasoning_unsupported'`,
		profileName, endpoint, model).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// SetReasoningUnsupported 记录「已探明拒收 reasoning」标志（upsert，幂等）。
func (d *DB) SetReasoningUnsupported(profileName, endpoint, model string) error {
	if err := d.EnsureThinkingFlagSchema(); err != nil {
		return err
	}
	_, err := d.DB.Exec(`INSERT INTO llm_capability_flags
		(profile_name, endpoint, model, flag, updated_at)
		VALUES ($1,$2,$3,'reasoning_unsupported',now())
		ON CONFLICT (profile_name, endpoint, model, flag) DO UPDATE SET updated_at=now()`,
		profileName, endpoint, model)
	return err
}

// ClearReasoningFlags 清除某 profile 的能力标志（operator 手工纠正用；进程内
// 缓存待 TTL 过期后自动回落到表值）。
func (d *DB) ClearReasoningFlags(profileName string) error {
	if err := d.EnsureThinkingFlagSchema(); err != nil {
		return err
	}
	_, err := d.DB.Exec(`DELETE FROM llm_capability_flags WHERE profile_name=$1`, profileName)
	return err
}

// ThinkingFlagUpdatedAt 返回标志最近更新时间（API 可观测用；无行返回零值）。
func (d *DB) ThinkingFlagUpdatedAt(profileName, endpoint, model string) (time.Time, error) {
	if err := d.EnsureThinkingFlagSchema(); err != nil {
		return time.Time{}, err
	}
	var ts time.Time
	err := d.DB.QueryRow(`SELECT updated_at FROM llm_capability_flags
		WHERE profile_name=$1 AND endpoint=$2 AND model=$3 AND flag='reasoning_unsupported'`,
		profileName, endpoint, model).Scan(&ts)
	if err != nil {
		return time.Time{}, err
	}
	return ts, nil
}
