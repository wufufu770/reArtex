// K-11（0.15.237）小程序静态审计结果持久化面。
//
// 纪律（任务卡口径）：审计结果每类合并为一份 JSONB（agent.MiniappAuditResult
// 原样序列化）。密钥类发现（SecretHints）在序列化前就只含指纹+文件/行号，
// 本表结构上放不下密钥明文——「库与日志双清白」的验收由结构保证，不靠约定。
package db

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

//go:embed schema_miniprogram_audits.sql
var miniprogramAuditSchemaSQL string

var miniprogramAuditSchemaReady sync.Map

// MiniprogramAudit 是一行审计结果。
type MiniprogramAudit struct {
	ID        int64           `json:"id"`
	AppID     string          `json:"app_id"`
	Result    json.RawMessage `json:"result"`
	CreatedAt time.Time       `json:"created_at"`
}

// EnsureMiniprogramAuditSchema 建表（幂等，启动期接入 db.go）。
func (d *DB) EnsureMiniprogramAuditSchema() error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("数据库未装配")
	}
	if _, ok := miniprogramAuditSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(miniprogramAuditSchemaSQL); err != nil {
		return fmt.Errorf("应用 miniprogram_audits schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	miniprogramAuditSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// SaveMiniprogramAudit 落一行审计结果（result 为已序列化 JSONB）。
func (d *DB) SaveMiniprogramAudit(appID string, result json.RawMessage) (int64, error) {
	if err := d.EnsureMiniprogramAuditSchema(); err != nil {
		return 0, err
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO miniprogram_audits(app_id, result) VALUES ($1,$2) RETURNING id`,
		appID, []byte(result)).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// ListMiniprogramAudits 列某 appid 的审计历史（新→旧，限 N 条）。
func (d *DB) ListMiniprogramAudits(appID string, limit int) ([]*MiniprogramAudit, error) {
	if err := d.EnsureMiniprogramAuditSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := d.Query(`SELECT id, app_id, result, created_at FROM miniprogram_audits
		WHERE app_id=$1 ORDER BY created_at DESC, id DESC LIMIT $2`, appID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*MiniprogramAudit
	for rows.Next() {
		var a MiniprogramAudit
		if err := rows.Scan(&a.ID, &a.AppID, &a.Result, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}
