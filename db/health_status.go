package db

import (
	_ "embed"
	"fmt"
	"sync"
)

// 健康探针结果访问层（D-09-W2，0.15.140）。
//
// 分工与纪律：
//   - DDL 走独立幂等文件 db/schema_health.sql（db/schema.sql 是 RESERVED），由
//     EnsureHealthSchema 在启动期应用——受限运行角色建不了表，必须启动期建。
//   - 探针本体在 server/healthcheck.go（四探针，scheduler 60s 节流）；本层只
//     负责结果的落表与最近一条读取（供 D-10 控制中心）。probe 为主键 = 每探针
//     一行最新结果。

var (
	//go:embed schema_health.sql
	healthSchemaSQL   string
	healthSchemaReady sync.Map // *sql.DB -> struct{}（每连接幂等一次）
)

// EnsureHealthSchema 应用 health_status 的幂等 DDL。启动期由 db.Open 调用
// （db/db.go 一行接线）；测试直连也可先调它。
func (d *DB) EnsureHealthSchema() error {
	if _, ok := healthSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(healthSchemaSQL); err != nil {
		return fmt.Errorf("应用 health schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	healthSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// HealthStatus 是一条探针结果（每探针最新一条）。
type HealthStatus struct {
	Probe  string `json:"probe"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	At     string `json:"at"`
}

// UpsertHealthStatus 覆盖写一条探针结果（probe 主键，最新胜）。
func (d *DB) UpsertHealthStatus(probe string, ok bool, detail string) error {
	if d == nil {
		return fmt.Errorf("health: db 为空")
	}
	if _, err := d.Exec(`INSERT INTO health_status (probe, ok, detail, at)
VALUES ($1, $2, $3, now())
ON CONFLICT (probe) DO UPDATE SET ok=EXCLUDED.ok, detail=EXCLUDED.detail, at=now()`,
		probe, ok, detail); err != nil {
		return fmt.Errorf("health: 写探针结果 %q: %w", probe, err)
	}
	return nil
}

// LatestHealthStatus 读全部探针的最新结果（probe 主键 ⇒ 每探针恰好一行）。
func (d *DB) LatestHealthStatus() ([]*HealthStatus, error) {
	if d == nil {
		return nil, fmt.Errorf("health: db 为空")
	}
	rows, err := d.Query(`SELECT probe, ok, COALESCE(detail,''),
to_char(at, 'YYYY-MM-DD"T"HH24:MI:SSOF') FROM health_status ORDER BY probe`)
	if err != nil {
		return nil, fmt.Errorf("health: 读探针结果: %w", err)
	}
	defer rows.Close()
	var out []*HealthStatus
	for rows.Next() {
		h := &HealthStatus{}
		if err := rows.Scan(&h.Probe, &h.OK, &h.Detail, &h.At); err != nil {
			return nil, fmt.Errorf("health: 扫描: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
