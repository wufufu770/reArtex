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

// ---------- 0.18.86：ask 超时下界 1..9 → 10 的一次性存量迁移 ----------
//
// 背景：运行时规则行（intercept/intercept.go 的 HandleAsk）只对 timeout_seconds
// <=0 兜底 60，对正数不夹下界；判官 ask 的超时设置（llm_judge_ask_timeout_seconds）
// 在 GetJudgeConfig 里同样只兜 <=0→60。存量里写着 1..9 的规则/设置因此会真的只等
// 几秒就超时，按默认 timeout_action=deny 直接形成「秒拒」（fail-closed 误拒）。
// 0.18.86 起写入面已钳到 10，该卡迁移把存量 1..9 收敛到 10。
//
// 谓词只迁「真正生效的 1..9」，其余一律不动：
//   - intercept_rules：action='ask' AND timeout_enabled=true AND timeout_seconds > 0
//     AND timeout_seconds < 10 → SET timeout_seconds=10。
//     * <=0 不动：运行时把这些行兜底成 60s，字面 <10 会把当前 60s 反向缩短成 10s；
//     * timeout_enabled=false 不动：HandleAsk 走无限等待、根本不读 timeout_seconds；
//     * 非 ask 不动；timeout_action 一律不动（不改「批不批」语义）；
//     * updated_at 由既有 trg_intercept_rules_upd 触发器维护，本迁移不自己写。
//   - settings（仅 llm_judge_ask_timeout_seconds）：value 是 TEXT，先以正则守卫
//     ^\+?[0-9]+$ 排除空白/非数字/负数，再做 numeric 比较 1..9 → '10'；
//     ''/'abc'/负数/0/>=10 一律不动（<=0 运行时兜底 60）。
//
// 新守卫键（不复用 SD-2 的 intercept_ask_timeout_migrated*）：两条独立守卫保证
// 幂等——守卫在位即跳过，重复启动不再改写；值 done:<rows> 带改写行数便于核对。
// 只读预检 SQL：
//
//	SELECT count(*) FROM intercept_rules
//	 WHERE action='ask' AND timeout_enabled=true AND timeout_seconds > 0 AND timeout_seconds < 10;
//	SELECT key, value FROM settings
//	 WHERE key='llm_judge_ask_timeout_seconds' AND btrim(value) ~ '^\+?[0-9]+$';
//
// 回滚 SQL（代码回退到 0.18.85 之后执行；迁移前请先备份这两处）：
//
//	UPDATE intercept_rules SET timeout_seconds=5
//	 WHERE action='ask' AND timeout_enabled=true AND timeout_seconds=10;
//	UPDATE settings SET value='5' WHERE key='llm_judge_ask_timeout_seconds' AND value='10';
//	DELETE FROM settings WHERE key IN ('intercept_ask_timeout_min_rules_migrated_v1',
//	                                   'intercept_ask_timeout_min_judge_migrated_v1');
//
// 回滚同样只能按谓词粗粒度回退（迁移前的具体 1..9 原值未留存）；要精确回滚请用
// 迁移前快照里的 id / 原值。

const (
	// 两个新守卫键：值为 done:<rows>。
	askTimeoutMinMigrationRulesGuard = "intercept_ask_timeout_min_rules_migrated_v1"
	askTimeoutMinMigrationJudgeGuard = "intercept_ask_timeout_min_judge_migrated_v1"

	// 新下界（与 server/intercept.go 的 askTimeoutMinSeconds 同值 10）。
	// db 层不 import server（会形成环），故此处重复字面量。
	askTimeoutMinMigrationTargetSeconds = 10
)

// MigrateAskTimeoutMinSeconds 把存量 ask 超时的 1..9 秒一次收敛到 10（见上方注释）。
// 两个守卫键各自独立；整个迁移在单事务里完成（改写 + 落守卫），任何一步失败都
// 不留「改了一半」的状态。
func (d *DB) MigrateAskTimeoutMinSeconds() error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rulesDone, judgeDone, err := askTimeoutMinMigrationGuardState(tx)
	if err != nil {
		return err
	}

	var rulesChanged, judgeChanged int64
	if !rulesDone {
		res, err := tx.Exec(
			`UPDATE intercept_rules SET timeout_seconds=$1
 WHERE action='ask' AND timeout_enabled=true AND timeout_seconds > 0 AND timeout_seconds < $1`,
			askTimeoutMinMigrationTargetSeconds,
		)
		if err != nil {
			return fmt.Errorf("migrate intercept_rules ask timeout min: %w", err)
		}
		if rulesChanged, err = res.RowsAffected(); err != nil {
			return fmt.Errorf("migrate intercept_rules ask timeout min rows: %w", err)
		}
		if err := writeAskTimeoutGuard(tx, askTimeoutMinMigrationRulesGuard, rulesChanged); err != nil {
			return err
		}
	}

	if !judgeDone {
		// CASE 保证非法字符串绝不会进入 ::numeric（AND 的求值顺序在 PG 中不保证，
		// 直接写 btrim(value)::numeric 可能对 '' / 'abc' 先求值并抛错导致启动失败）。
		// BETWEEN 1 AND ($1 - 1) = >0 AND <10：<=0 运行时已兜底 60，不动。
		res, err := tx.Exec(
			`UPDATE settings SET value=$1, updated_at=now()
 WHERE key=$2
   AND btrim(value) ~ '^\+?[0-9]+$'
   AND (CASE WHEN btrim(value) ~ '^\+?[0-9]+$' THEN btrim(value)::numeric END) BETWEEN 1 AND ($3 - 1)`,
			strconv.Itoa(askTimeoutMinMigrationTargetSeconds), askTimeoutMigrationJudgeKey,
			askTimeoutMinMigrationTargetSeconds,
		)
		if err != nil {
			return fmt.Errorf("migrate judge ask timeout min setting: %w", err)
		}
		if judgeChanged, err = res.RowsAffected(); err != nil {
			return fmt.Errorf("migrate judge ask timeout min setting rows: %w", err)
		}
		if err := writeAskTimeoutGuard(tx, askTimeoutMinMigrationJudgeGuard, judgeChanged); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if rulesChanged > 0 || judgeChanged > 0 {
		log.Printf("[migrate] ask 超时下界 1..9→10：规则 %d 行、判官设置 %d 项", rulesChanged, judgeChanged)
	}
	return nil
}

// askTimeoutMinMigrationGuardState 读两个新守卫键是否在位。
func askTimeoutMinMigrationGuardState(tx *sql.Tx) (rulesDone, judgeDone bool, err error) {
	if err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM settings WHERE key=$1)`, askTimeoutMinMigrationRulesGuard,
	).Scan(&rulesDone); err != nil {
		return false, false, fmt.Errorf("read ask timeout min guard (rules): %w", err)
	}
	if err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM settings WHERE key=$1)`, askTimeoutMinMigrationJudgeGuard,
	).Scan(&judgeDone); err != nil {
		return false, false, fmt.Errorf("read ask timeout min guard (judge): %w", err)
	}
	return rulesDone, judgeDone, nil
}
