package db

// rsi_merges 访问层（D-15-W1，0.15.164）。
//
// 独立文件纪律（卡面：db 层一个文件）：不动 db.go 启动期接线，schema 由
// 消费方（server 侧 RSI 触发器）经 EnsureRSIMergesSchema 懒加载幂等应用
//（每 *sql.DB 一次，sync.Map 同款防抖）。
//
// 状态机：proposed --MarkRSIMergeMerged--> merged --MarkRSIMergeRolledBack-->
// rolled_back，全部 CAS 单向；回滚原因必填留痕。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

var (
	//go:embed schema_rsi.sql
	rsiMergesSchemaSQL string
	// 每 *sql.DB 幂等一次（与 exceptions/graph_snapshot 同款）。
	rsiMergesSchemaReady sync.Map
)

// EnsureRSIMergesSchema 幂等应用 rsi_merges DDL。启动期不接线（卡面约束），
// 首次消费方调用时应用。
func (d *DB) EnsureRSIMergesSchema() error {
	if _, ok := rsiMergesSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(rsiMergesSchemaSQL); err != nil {
		return fmt.Errorf("应用 rsi_merges schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	rsiMergesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ProposeRSIMerge 登记一条 EVO 提案（status=proposed）。
//
// 不变量（DB 兜底）：全局至多一条 open 提案（uq_rsi_single_open_proposed 部分
// 唯一索引）。evo_id 重复或已有 open 提案时 INSERT 冲突 → 返回 (0, nil)，调用方
// 按「提案已存在/待决未清」跳过——同簇重复触发天然幂等，绝不重复立案。
func (d *DB) ProposeRSIMerge(evoID string) (int64, error) {
	var id int64
	err := d.QueryRow(
		`INSERT INTO rsi_merges (evo_id) VALUES ($1)
		 ON CONFLICT DO NOTHING RETURNING id`,
		evoID,
	).Scan(&id)
	if err != nil {
		// ON CONFLICT DO NOTHING 命中唯一索引冲突时不返回行，Scan 得到
		// sql.ErrNoRows——按不变量视为「提案已存在/待决未清」，返回 (0, nil)
		// 交由调用方跳过，绝不重复立案，也不误报失败。
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("登记 RSI 提案失败: %w", err)
	}
	return id, nil
}

// RSIProposalCountForDate 统计当日已登记提案数（EVO 序号 NNN 生成用）。
func (d *DB) RSIProposalCountForDate(datePrefix string) (int, error) {
	var n int
	if err := d.QueryRow(
		`SELECT count(*) FROM rsi_merges WHERE evo_id LIKE $1`,
		"EVO-"+datePrefix+"-%",
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计 RSI 提案序号失败: %w", err)
	}
	return n, nil
}

// MarkRSIMergeMerged CAS proposed→merged：回填 sha/操作人/门控报告。
// 返回 false = 行不存在或已非 proposed（重放/双写防御）。
func (d *DB) MarkRSIMergeMerged(evoID, sha, mergedBy string, gateSummary json.RawMessage) (bool, error) {
	if len(gateSummary) == 0 {
		gateSummary = json.RawMessage("{}")
	}
	tag, err := d.Exec(
		`UPDATE rsi_merges SET sha=$2, merged_by=$3, gate_summary=$4,
		        merged_at=now(), status='merged'
		  WHERE evo_id=$1 AND status='proposed'`,
		evoID, sha, mergedBy, []byte(gateSummary),
	)
	if err != nil {
		return false, fmt.Errorf("登记 RSI 合并失败: %w", err)
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取 RSI 合并结果失败: %w", err)
	}
	return n > 0, nil
}

// MarkRSIMergeRolledBack CAS merged→rolled_back：回滚原因必填（W3 看门狗消费）。
func (d *DB) MarkRSIMergeRolledBack(evoID, reason string) (bool, error) {
	if reason == "" {
		return false, fmt.Errorf("回滚原因不能为空（审计台账纪律）")
	}
	tag, err := d.Exec(
		`UPDATE rsi_merges SET status='rolled_back', rollback_reason=$2
		  WHERE evo_id=$1 AND status='merged'`,
		evoID, reason,
	)
	if err != nil {
		return false, fmt.Errorf("登记 RSI 回滚失败: %w", err)
	}
	n, err := tag.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取 RSI 回滚结果失败: %w", err)
	}
	return n > 0, nil
}
