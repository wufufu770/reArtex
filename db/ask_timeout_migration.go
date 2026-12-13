package db

// ask 超时默认值 300 → 60 的一次性存量数据迁移（SD-2，0.18.32）。
//
// 背景：0.18.31（SD-1）统一了四类 ask 通路的默认超时（代码默认 60s / deny），
// 但两类【存量数据】里还钉着旧写入面留下的 300：
//
//  1. intercept_rules 里 action='ask' 且 timeout_seconds=300 且 timeout_action='deny'
//     的规则行——旧 normalizeAskTimeout 给未配置超时的 ask 规则补 300；
//  2. settings.llm_judge_ask_timeout_seconds = 300——旧 SetJudgeConfig 每次都会把
//     该键写成显式值（不是「仅在改动时写」），所以存量实例里它恒为 300。
//
// 本迁移一次性把这两处改写为 60，用两个守卫键保证幂等：守卫键在位即整体跳过，
// 重复启动不会重复改写（形态照 seedDefaultInterceptRulesV2 的
// intercept_default_rules_v2=done，值额外带上改写行数 done:<rows> 便于事后核对）。
//
// 已知歧义（发布口径，随 CHANGELOG 一起发）：300 与旧默认值完全同形，无法区分
// 「平台写入的 300」与「管理员特意设置的 300」。本迁移按旧默认处理（改为 60）：
// 迁移只让等待窗口更短、只会更早产出 deny，不会放过任何一次调用。如确需 300
// 请迁移后逐条改回（回滚 SQL 见下）。
//
// 只读预检 SQL（迁移前先看影响面并留存行数）：
//
//	SELECT count(*) FROM intercept_rules
//	 WHERE action='ask' AND timeout_seconds=300 AND timeout_action='deny';
//	SELECT key, value FROM settings WHERE key='llm_judge_ask_timeout_seconds';
//
// 回滚 SQL（代码回退到 0.18.31 之后执行；迁移前请先 pg_dump 该表与 settings）：
//
//	UPDATE intercept_rules SET timeout_seconds=300
//	 WHERE action='ask' AND timeout_seconds=60 AND timeout_action='deny';
//	UPDATE settings SET value='300' WHERE key='llm_judge_ask_timeout_seconds';
//	DELETE FROM settings WHERE key IN ('intercept_ask_timeout_migrated_v1',
//	                                   'intercept_ask_timeout_migrated_judge_v1');
//
// 注意：上面的回滚 SQL 是「按谓词整体回退」的粗粒度形态，同样会命中迁移后管理员
// 手动改成 60 的规则。要精确回滚请用迁移前快照里的 id 列表（WHERE id = ANY(...)）
// 而不是谓词。

import (
	"database/sql"
	"fmt"
	"log"
	"strconv"
)

const (
	// 两个守卫键：值为 done:<rows>。
	askTimeoutMigrationRulesGuard = "intercept_ask_timeout_migrated_v1"
	askTimeoutMigrationJudgeGuard = "intercept_ask_timeout_migrated_judge_v1"

	// 迁移的旧默认（旧写入面漂移值）与新默认（与统一 ask 超时常量同值 60）。
	askTimeoutMigrationLegacySeconds = 300
	askTimeoutMigrationTargetSeconds = 60

	// askTimeoutMigrationJudgeKey 是判官 ask 超时的 settings 键。db 层不 import
	// intercept（会形成环），故此处重复字面量。
	askTimeoutMigrationJudgeKey = "llm_judge_ask_timeout_seconds"
)

// MigrateAskTimeoutDefaults 把存量 ask 超时的 300 一次性改写为 60（见文件头注释）。
//
// 两个守卫键各自独立：一处已完成、另一处没有时只补未完成的那处。整个迁移在单个
// 事务里完成（改写 + 落守卫），任何一步失败都不留「改了一半」的状态。
func (d *DB) MigrateAskTimeoutDefaults() error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rulesDone, judgeDone, err := askTimeoutMigrationGuardState(tx)
	if err != nil {
		return err
	}

	var rulesChanged, judgeChanged int64
	if !rulesDone {
		// 谓词只认三列：action / timeout_seconds / timeout_action。
		// timeout_action='allow' 的行一律不碰——那是「到点放行」，属于管理员的
		// 放宽意图；本卡只搬默认值，不改任何放行语义。非 ask 规则没有「等审批」
		// 这一环，同样不碰。
		res, err := tx.Exec(
			`UPDATE intercept_rules SET timeout_seconds=$1
 WHERE action='ask' AND timeout_seconds=$2 AND timeout_action='deny'`,
			askTimeoutMigrationTargetSeconds, askTimeoutMigrationLegacySeconds,
		)
		if err != nil {
			return fmt.Errorf("migrate intercept_rules ask timeout: %w", err)
		}
		if rulesChanged, err = res.RowsAffected(); err != nil {
			return fmt.Errorf("migrate intercept_rules ask timeout rows: %w", err)
		}
		if err := writeAskTimeoutGuard(tx, askTimeoutMigrationRulesGuard, rulesChanged); err != nil {
			return err
		}
	}

	if !judgeDone {
		// settings.value 是 TEXT，旧写入面写的是 strconv.Itoa(300)="300"。
		// 用 btrim 容错两侧空白（手工改过库的情形），但仍然只认恰好 300。
		res, err := tx.Exec(
			`UPDATE settings SET value=$1, updated_at=now()
 WHERE key=$2 AND btrim(value)=$3`,
			strconv.Itoa(askTimeoutMigrationTargetSeconds), askTimeoutMigrationJudgeKey,
			strconv.Itoa(askTimeoutMigrationLegacySeconds),
		)
		if err != nil {
			return fmt.Errorf("migrate judge ask timeout setting: %w", err)
		}
		if judgeChanged, err = res.RowsAffected(); err != nil {
			return fmt.Errorf("migrate judge ask timeout setting rows: %w", err)
		}
		if err := writeAskTimeoutGuard(tx, askTimeoutMigrationJudgeGuard, judgeChanged); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if rulesChanged > 0 || judgeChanged > 0 {
		log.Printf("[migrate] ask 超时默认 300→60：规则 %d 行、判官设置 %d 项", rulesChanged, judgeChanged)
	}
	return nil
}

// askTimeoutMigrationGuardState 读两个守卫键是否在位。
func askTimeoutMigrationGuardState(tx *sql.Tx) (rulesDone, judgeDone bool, err error) {
	if err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM settings WHERE key=$1)`, askTimeoutMigrationRulesGuard,
	).Scan(&rulesDone); err != nil {
		return false, false, fmt.Errorf("read ask timeout guard (rules): %w", err)
	}
	if err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM settings WHERE key=$1)`, askTimeoutMigrationJudgeGuard,
	).Scan(&judgeDone); err != nil {
		return false, false, fmt.Errorf("read ask timeout guard (judge): %w", err)
	}
	return rulesDone, judgeDone, nil
}

// writeAskTimeoutGuard 落守卫键（不改写已有值：并发的第二个进程写不进来也不覆盖）。
func writeAskTimeoutGuard(tx *sql.Tx, key string, rows int64) error {
	if _, err := tx.Exec(
		`INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO NOTHING`,
		key, fmt.Sprintf("done:%d", rows),
	); err != nil {
		return fmt.Errorf("write ask timeout guard %s: %w", key, err)
	}
	return nil
}
