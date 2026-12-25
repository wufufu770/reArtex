// 模型无关能力契约表（D 组 4A，0.18.258）—— 证明式探测的持久层。
//
// 与 db/thinking_flag.go 的分界：
//   - llm_capability_flags 是 H-06 的单一负向标志（reasoning_unsupported），
//     其 CHECK 约束保持原样、本文件不触碰；
//   - model_capabilities 是模型无关的能力契约表：按 (profile, endpoint, model,
//     capability) 记录「经真实 400 或真实响应证明过」的事实，带 provenance 与
//     有效期；不按模型名硬编码策略、不参与 Tier-0 判定、不改变现有请求行为。
//
// 契约事实极性由 (capability, provenance) 共同确定（ValidCapabilityProofPair 强制）：
//   - reasoning_unsupported + probe_400：400 错误体点名 reasoning/thinking 字段，
//     证明网关拒收推理参数（负向事实）；
//   - 其余特性 + probe_400：400 错误体点名该特性字段，证明网关不支持该特性；
//   - 其余特性 + probe_response：真实响应（usage/cache 字段、thinking signature
//     等）证明该特性可用（正向事实）。
//
// 白名单以本文件源码常量为唯一真相源；db/schema_model_capabilities.sql 的两处
// CHECK 是其 SQL 镜像，由单测对账防漂移。

package db

import (
	"database/sql"
	_ "embed"
	"fmt"
	"sync"
	"time"
)

// 能力白名单（源码常量，禁止运行时从 DB/settings 扩充）。
const (
	CapabilityReasoningUnsupported = "reasoning_unsupported"
	CapabilityCacheControl         = "cache_control"
	CapabilityPreserveThinking     = "preserve_thinking"
	CapabilityStructuredOutput     = "structured_output"
	CapabilityParallelToolUse      = "parallel_tool_use"
)

// 证明来源白名单：仅真实 400 / 真实响应，不接受推测或模型名推断。
const (
	ProvenanceProbe400      = "probe_400"
	ProvenanceProbeResponse = "probe_response"
)

// DefaultModelCapabilityTTL 是证明式能力行的默认有效期：到期后按未知处理，
// 需要重新由真实响应证明（避免网关升级后陈旧结论长期固化）。
const DefaultModelCapabilityTTL = 30 * 24 * time.Hour

var modelCapabilityWhitelist = []string{
	CapabilityReasoningUnsupported,
	CapabilityCacheControl,
	CapabilityPreserveThinking,
	CapabilityStructuredOutput,
	CapabilityParallelToolUse,
}

var modelCapabilityProvenances = []string{
	ProvenanceProbe400,
	ProvenanceProbeResponse,
}

// ModelCapabilityWhitelist 返回能力白名单副本（调用方改不动源码常量）。
func ModelCapabilityWhitelist() []string {
	return append([]string(nil), modelCapabilityWhitelist...)
}

// ModelCapabilityProvenances 返回证明来源白名单副本。
func ModelCapabilityProvenances() []string {
	return append([]string(nil), modelCapabilityProvenances...)
}

// ValidModelCapability 报告 cap 是否在源码白名单内。
func ValidModelCapability(cap string) bool {
	for _, c := range modelCapabilityWhitelist {
		if cap == c {
			return true
		}
	}
	return false
}

// ValidModelCapabilityProvenance 报告 provenance 是否来自真实证明。
func ValidModelCapabilityProvenance(provenance string) bool {
	for _, p := range modelCapabilityProvenances {
		if provenance == p {
			return true
		}
	}
	return false
}

// ValidCapabilityProofPair 校验 (capability, provenance) 极性合法：
// reasoning_unsupported 是负向事实，只能由 400 证明；其余特性可由 400（证伪）
// 或响应（证实）证明。
func ValidCapabilityProofPair(capability, provenance string) bool {
	if !ValidModelCapability(capability) || !ValidModelCapabilityProvenance(provenance) {
		return false
	}
	if capability == CapabilityReasoningUnsupported {
		return provenance == ProvenanceProbe400
	}
	return true
}

//go:embed schema_model_capabilities.sql
var modelCapabilitiesSchemaSQL string

// modelCapabilitiesDDLApplied 记录已应用本层 DDL 的 *sql.DB。
// 名称刻意不以 Ready 结尾：启动期接线由父会话在 role.go/db.go 统一登记，
// 本文件不修改那两处（TestSchemaReadyMemoRegistered / TestEnsureFunctionsStartupWired
// 的枚举面不受影响）。
var modelCapabilitiesDDLApplied sync.Map

// EnsureModelCapabilities 幂等应用 model_capabilities 的 DDL。
// 受限运行角色下若 bootstrap 已建好表，先查 to_regclass 直接标记就位，
// 避免运行期懒执行 DDL 触发 42501。
func (d *DB) EnsureModelCapabilities() error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("model_capabilities: db 为空")
	}
	if _, ok := modelCapabilitiesDDLApplied.Load(d.DB); ok {
		return nil
	}
	var existing sql.NullString
	if err := d.DB.QueryRow(`SELECT to_regclass('public.model_capabilities')::text`).Scan(&existing); err == nil && existing.Valid && existing.String != "" {
		modelCapabilitiesDDLApplied.Store(d.DB, struct{}{})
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
	if _, err := tx.Exec(modelCapabilitiesSchemaSQL); err != nil {
		return fmt.Errorf("应用 model_capabilities schema 失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	modelCapabilitiesDDLApplied.Store(d.DB, struct{}{})
	return nil
}

// ModelCapability 是一条模型能力契约行。Expires=nil 表示永不过期。
type ModelCapability struct {
	Profile      string     `json:"profile"`
	Endpoint     string     `json:"endpoint"`
	Model        string     `json:"model"`
	Capability   string     `json:"capability"`
	Provenance   string     `json:"provenance"`
	LastVerified time.Time  `json:"last_verified"`
	Expires      *time.Time `json:"expires,omitempty"`
}

// RecordModelCapability 证明式 upsert 一条能力契约。ttl>0 时按 now()+ttl 设置
// expires；ttl<=0 表示不设过期。非法 capability/provenance 组合直接拒绝。
func (d *DB) RecordModelCapability(c ModelCapability, ttl time.Duration) error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("model_capabilities: db 为空")
	}
	if !ValidCapabilityProofPair(c.Capability, c.Provenance) {
		return fmt.Errorf("model_capabilities: 非法能力/证明组合 (%q, %q)", c.Capability, c.Provenance)
	}
	if err := d.EnsureModelCapabilities(); err != nil {
		return err
	}
	var expires any
	if ttl > 0 {
		expires = time.Now().Add(ttl)
	}
	_, err := d.DB.Exec(`INSERT INTO model_capabilities
		(profile, endpoint, model, capability, provenance, last_verified, expires)
		VALUES ($1, $2, $3, $4, $5, now(), $6)
		ON CONFLICT (profile, endpoint, model, capability)
		DO UPDATE SET provenance=EXCLUDED.provenance,
		              last_verified=now(),
		              expires=EXCLUDED.expires`,
		c.Profile, c.Endpoint, c.Model, c.Capability, c.Provenance, expires)
	return err
}

// RecordProvenModelCapability 以默认 TTL 写一条证明式能力契约。
func (d *DB) RecordProvenModelCapability(profile, endpoint, model, capability, provenance string) error {
	return d.RecordModelCapability(ModelCapability{
		Profile:    profile,
		Endpoint:   endpoint,
		Model:      model,
		Capability: capability,
		Provenance: provenance,
	}, DefaultModelCapabilityTTL)
}

// ModelCapabilities 查询未过期的契约行；空过滤参数视为通配。
func (d *DB) ModelCapabilities(profile, endpoint, model, capability string) ([]ModelCapability, error) {
	if d == nil || d.DB == nil {
		return nil, fmt.Errorf("model_capabilities: db 为空")
	}
	if capability != "" && !ValidModelCapability(capability) {
		return nil, fmt.Errorf("model_capabilities: 未知能力 %q", capability)
	}
	if err := d.EnsureModelCapabilities(); err != nil {
		return nil, err
	}
	rows, err := d.DB.Query(`SELECT profile, endpoint, model, capability, provenance,
		last_verified, expires FROM model_capabilities
		WHERE ($1 = '' OR profile = $1)
		  AND ($2 = '' OR endpoint = $2)
		  AND ($3 = '' OR model = $3)
		  AND ($4 = '' OR capability = $4)
		  AND (expires IS NULL OR expires > now())
		ORDER BY profile, endpoint, model, capability
		LIMIT 500`, profile, endpoint, model, capability)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	out := []ModelCapability{}
	for rows.Next() {
		var c ModelCapability
		var expires sql.NullTime
		if err := rows.Scan(&c.Profile, &c.Endpoint, &c.Model, &c.Capability,
			&c.Provenance, &c.LastVerified, &expires); err != nil {
			return nil, err
		}
		if expires.Valid {
			t := expires.Time
			c.Expires = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// HasModelCapability 报告指定 (profile, endpoint, model, capability) 是否存在
// 未过期的证明行。
func (d *DB) HasModelCapability(profile, endpoint, model, capability string) (bool, error) {
	if !ValidModelCapability(capability) {
		return false, fmt.Errorf("model_capabilities: 未知能力 %q", capability)
	}
	rows, err := d.ModelCapabilities(profile, endpoint, model, capability)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// ClearModelCapabilities 清除某 profile 的契约行（operator 纠正通道；
// 进程内缓存由调用方按 TTL 回落）。
func (d *DB) ClearModelCapabilities(profile string) error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("model_capabilities: db 为空")
	}
	if err := d.EnsureModelCapabilities(); err != nil {
		return err
	}
	_, err := d.DB.Exec(`DELETE FROM model_capabilities WHERE profile=$1`, profile)
	return err
}
