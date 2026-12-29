// E-07（0.15.177）对抗性自检台账访问层：每变体一行（passed/detail），与 oracle
// 运行台账正交（变体是「同一探针不同条件」的复验）。升 confirmed 的最后一道
// 机械门——失败变体落这里供人工判断「真漏洞但条件苛刻」还是「假漏洞」。
package db

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
)

var (
	//go:embed schema_finding_adversarial.sql
	findingAdversarialSchemaSQL string
	findingAdversarialReady     sync.Map
)

// EnsureFindingAdversarialSchema 幂等应用对抗自检台账 DDL。
func (d *DB) EnsureFindingAdversarialSchema() error {
	if _, ok := findingAdversarialReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(findingAdversarialSchemaSQL); err != nil {
		return fmt.Errorf("应用对抗自检 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	findingAdversarialReady.Store(d.DB, struct{}{})
	return nil
}

// AdversarialCheckRow 是一行变体结论。
type AdversarialCheckRow struct {
	Variant string `json:"variant"`
	Passed  bool   `json:"passed"`
	Detail  string `json:"detail"`
}

// InsertAdversarialChecks 批落一行组（一个 finding 一次自检的所有变体）。
func (d *DB) InsertAdversarialChecks(ctx context.Context, findingID int64, rows []AdversarialCheckRow) error {
	if err := d.EnsureFindingAdversarialSchema(); err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("开自检台账事务: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO finding_adversarial_checks
(finding_id, variant, passed, detail) VALUES ($1,$2,$3,$4)`,
			findingID, r.Variant, r.Passed, r.Detail); err != nil {
			return fmt.Errorf("落变体 %s 结论: %w", r.Variant, err)
		}
	}
	return tx.Commit()
}

// ListAdversarialChecks 按 finding 读自检台账（最新在前），人工裁决读面。
func (d *DB) ListAdversarialChecks(ctx context.Context, findingID int64, limit int) ([]AdversarialCheckRow, error) {
	if err := d.EnsureFindingAdversarialSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.QueryContext(ctx, `SELECT variant, passed, detail FROM finding_adversarial_checks
 WHERE finding_id=$1 ORDER BY created_at DESC, id DESC LIMIT $2`, findingID, limit)
	if err != nil {
		return nil, fmt.Errorf("读自检台账: %w", err)
	}
	defer rows.Close()
	out := []AdversarialCheckRow{}
	for rows.Next() {
		var r AdversarialCheckRow
		if err := rows.Scan(&r.Variant, &r.Passed, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
