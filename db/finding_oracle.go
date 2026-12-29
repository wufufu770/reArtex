package db

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
	"time"
)

var (
	//go:embed schema_finding_oracle.sql
	findingOracleSchemaSQL string
	// 每 *sql.DB 幂等一次（与 rsi_merges 同款）。
	findingOracleSchemaReady sync.Map
)

// EnsureFindingOracleSchema 幂等应用 finding_oracle_runs DDL（E-02）。
func (d *DB) EnsureFindingOracleSchema() error {
	if _, ok := findingOracleSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(findingOracleSchemaSQL); err != nil {
		return fmt.Errorf("应用 finding oracle schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	findingOracleSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// FindingOracleRun 是一次 oracle 运行（一行）：机械结论台账，与 finding_retests
// 的 verdict 正交。
type FindingOracleRun struct {
	ID               int64
	FindingID        int64
	Kind             string // rce / xss / ssrf
	Token            string // 唯一 token（与证据标记 validate:<token>:pass 一致）
	Verdict          string // pass / fail / unsupported
	Assertion        string
	Detail           string
	EffectPreExisted bool
	ElapsedMs        int64
	CreatedAt        time.Time
}

// InsertFindingOracleRun 落一行 oracle 运行（E-05 队列与手动触发共同入口）。
// token/verdict 的合法性由表 CHECK 兜底；finding 不存在时 FK 报错（fail-closed：
// 不给幽灵 finding 记机械结论）。
func (d *DB) InsertFindingOracleRun(ctx context.Context, r FindingOracleRun) (int64, error) {
	if err := d.EnsureFindingOracleSchema(); err != nil {
		return 0, err
	}
	var id int64
	err := d.QueryRowContext(ctx, `
INSERT INTO finding_oracle_runs (finding_id, kind, token, verdict, assertion, detail, effect_pre_existed, elapsed_ms)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
		r.FindingID, r.Kind, r.Token, r.Verdict, r.Assertion, r.Detail, r.EffectPreExisted, r.ElapsedMs).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("落 oracle 运行: %w", err)
	}
	return id, nil
}

// ListFindingOracleRuns 取一条 finding 的 oracle 运行历史（最新的在前，有界）。
func (d *DB) ListFindingOracleRuns(ctx context.Context, findingID int64, limit int) ([]FindingOracleRun, error) {
	if err := d.EnsureFindingOracleSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.QueryContext(ctx, `
SELECT id, finding_id, kind, token, verdict, assertion, detail, effect_pre_existed, elapsed_ms, created_at
FROM finding_oracle_runs WHERE finding_id=$1 ORDER BY created_at DESC, id DESC LIMIT $2`,
		findingID, limit)
	if err != nil {
		return nil, fmt.Errorf("读 oracle 运行: %w", err)
	}
	defer rows.Close()
	var out []FindingOracleRun
	for rows.Next() {
		var r FindingOracleRun
		if err := rows.Scan(&r.ID, &r.FindingID, &r.Kind, &r.Token, &r.Verdict, &r.Assertion, &r.Detail, &r.EffectPreExisted, &r.ElapsedMs, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
