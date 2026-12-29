package db

// K-02（0.15.228）外部测绘源凭据层。
//
// 纪律（卡面口径）：
//   - 凭据密文只存不读：API 回显一律掩码（HasCredential），更新时收到掩码值
//     保留原值（与 notify/channel.go 的 SecretKeys/PrepareConfigUpdate 同一约定）；
//   - 明文只在内存里出现：SaveReconSourceCredential 收明文即加密落库，
//     ReconSourceCredential 按需解密给源客户端构造，绝不记日志；
//   - 只有 verified_at 非空且 enabled 的源才算「可用源」（ListUsableReconSources
//     ——agent 工具挂载门的唯一依据，未可用源不产生工具定义）。

import (
	_ "embed"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/config"
)

//go:embed schema_recon.sql
var reconSchemaSQL string

var reconSchemaReady sync.Map

// EnsureReconSchema 幂等补上 recon_sources 表。启动期用迁移连接调用。
func (d *DB) EnsureReconSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := reconSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(reconSchemaSQL); err != nil {
		return err
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	reconSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ReconSource 是一个外部测绘源（fofa | quake | hunter | tavily）的配置态。
type ReconSource struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"` // fofa | quake | hunter | tavily
	Enabled    bool       `json:"enabled"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	VerifyErr  string     `json:"verify_error,omitempty"`
	// HasCredential 是凭据有无的掩码回显（true=已配置）；明文与密文都不出 db 层。
	HasCredential bool `json:"has_credential"`
}

// ValidReconSourceName 报告 s 是否四个内置源之一。
func ValidReconSourceName(s string) bool {
	return s == "fofa" || s == "quake" || s == "hunter" || s == "tavily"
}

// ensureReconRow 保证某源的行存在（INSERT ON CONFLICT DO NOTHING）。
func (d *DB) ensureReconRow(name string) error {
	if err := d.EnsureReconSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO recon_sources(name) VALUES ($1) ON CONFLICT (name) DO NOTHING`, name)
	return err
}

// ListReconSources 读四个源的配置态（固定集合，缺行按未配置呈现）。
func (d *DB) ListReconSources() ([]ReconSource, error) {
	if err := d.EnsureReconSchema(); err != nil {
		return nil, err
	}
	for _, n := range []string{"fofa", "quake", "hunter", "tavily"} {
		if err := d.ensureReconRow(n); err != nil {
			return nil, err
		}
	}
	rows, err := d.Query(`SELECT id, name, enabled, verified_at, verify_error, credential_cipher <> ''
FROM recon_sources WHERE name IN ('fofa','quake','hunter','tavily') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReconSource{}
	for rows.Next() {
		var s ReconSource
		if err := rows.Scan(&s.ID, &s.Name, &s.Enabled, &s.VerifiedAt, &s.VerifyErr, &s.HasCredential); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetReconSource 读单源配置态；无行返回 (nil, nil)。
func (d *DB) GetReconSource(name string) (*ReconSource, error) {
	if err := d.EnsureReconSchema(); err != nil {
		return nil, err
	}
	var s ReconSource
	err := d.QueryRow(`SELECT id, name, enabled, verified_at, verify_error, credential_cipher <> ''
FROM recon_sources WHERE name=$1`, name).Scan(&s.ID, &s.Name, &s.Enabled, &s.VerifiedAt, &s.VerifyErr, &s.HasCredential)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// SaveReconSourceCredential 加密落库凭据（明文只经此入参，不落日志）。
func (d *DB) SaveReconSourceCredential(name, plaintext string) error {
	if !ValidReconSourceName(name) {
		return errors.New("未知测绘源: " + name)
	}
	if strings.TrimSpace(plaintext) == "" {
		return errors.New("凭据不能为空")
	}
	if err := d.ensureReconRow(name); err != nil {
		return err
	}
	key, err := config.MasterKey()
	if err != nil {
		return err
	}
	if len(key) == 0 {
		return errors.New("未配置主密钥（ARTEX_MASTER_KEY_FILE）：测绘源凭据无法加密落库")
	}
	cipher, err := encryptSecret(strings.TrimSpace(plaintext), key, "recon:"+name)
	if err != nil {
		return err
	}
	// 凭据变更即失效旧验证态（旧凭据的验证结论不覆盖新凭据）。
	_, err = d.Exec(`UPDATE recon_sources SET credential_cipher=$2, verified_at=NULL,
verify_error='', updated_at=now() WHERE name=$1`, name, cipher)
	return err
}

// ReconSourceCredential 按需解密凭据（只给源客户端构造用；无凭据返回空串）。
func (d *DB) ReconSourceCredential(name string) (string, error) {
	if !ValidReconSourceName(name) {
		return "", errors.New("未知测绘源: " + name)
	}
	if err := d.EnsureReconSchema(); err != nil {
		return "", err
	}
	var cipher string
	if err := d.QueryRow(`SELECT credential_cipher FROM recon_sources WHERE name=$1`, name).Scan(&cipher); err != nil {
		return "", err
	}
	if cipher == "" {
		return "", nil
	}
	key, err := config.MasterKey()
	if err != nil {
		return "", err
	}
	if len(key) == 0 {
		return "", errors.New("未配置主密钥：测绘源凭据无法解密")
	}
	return decryptSecret(cipher, key, "recon:"+name)
}

// SetReconSourceEnabled 启停源（停用源不产生工具、不参与验证）。
func (d *DB) SetReconSourceEnabled(name string, enabled bool) error {
	if !ValidReconSourceName(name) {
		return errors.New("未知测绘源: " + name)
	}
	if err := d.ensureReconRow(name); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE recon_sources SET enabled=$2, updated_at=now() WHERE name=$1`, name, enabled)
	return err
}

// MarkReconSourceVerified 置位/清位验证态：errMsg 空=验证成功（verified_at=now），
// 非空=验证失败（verified_at 清空 + verify_error 记录）。
func (d *DB) MarkReconSourceVerified(name string, errMsg string) error {
	if !ValidReconSourceName(name) {
		return errors.New("未知测绘源: " + name)
	}
	if err := d.ensureReconRow(name); err != nil {
		return err
	}
	if errMsg == "" {
		_, err := d.Exec(`UPDATE recon_sources SET verified_at=now(), verify_error='', updated_at=now() WHERE name=$1`, name)
		return err
	}
	errMsg = reconTruncateError(errMsg, 500)
	_, err := d.Exec(`UPDATE recon_sources SET verified_at=NULL, verify_error=$2, updated_at=now() WHERE name=$1`, name, errMsg)
	return err
}

// reconTruncateError 取不超过 max 字节的前缀，切点落在 UTF-8 rune 边界
// （与 db/osv_events.go:osvTruncateBytes 同口径）；非法输入先归一为可见替换符。
// 直接按字节切会把多字节字符劈成半个字符，PG UTF8 列报 22021 令验证态
// 更新失败，进而让失效源仍留在可用名单（验证门 fail-open）。
func reconTruncateError(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	return osvTruncateBytes(s, max)
}

// ListUsableReconSources 读「可用源」名单（verified_at 非空且 enabled）——
// agent 工具挂载门的唯一依据；未可用源在工具目录里不可见。
func (d *DB) ListUsableReconSources() ([]string, error) {
	if err := d.EnsureReconSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT name FROM recon_sources
WHERE enabled AND verified_at IS NOT NULL AND credential_cipher <> ''
  AND name IN ('fofa','quake','hunter','tavily') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
