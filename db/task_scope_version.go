package db

// AUTO-45（0.18.21）任务授权范围版本：task_scope 的变更计数 + 读取接口。
//
// 背景：既有水位 ScopeVersionForTask（db/task_intelligence.go:84，
// COALESCE(MAX(id),0) FROM task_scope）只用于事件信封的范围水位标注
//（events/dispatcher.go:216,223 → db/events.go），它**不覆盖撤销**：
// 删掉最大 id 的行水位会回落、删掉非最大 id 的行水位完全不变、外键级联删除
// 同样不抬水位。本层提供审批绑定与回放比对用的版本号。
//
// ⚠️ 口径纪律：
//   - 审批侧**禁止**使用 ScopeVersionForTask 水位，一律读 ScopeVersionOf；
//   - 本卡不改 ScopeVersionForTask 的语义（server/ti_api.go:165 与
//     db/task_intelligence_test.go:155 TestScopeVersionWatermark 依赖它）；
//   - 版本维护完全在 db 层（DDL 触发器），应用层不做递增——应用层会漏掉
//     外键级联删除（删资产/删公司）与归档恢复的整任务删+回填。
//
// 递增时机：task_scope 行级 AFTER INSERT OR UPDATE OR DELETE（含级联删除）
// ⇒ 该任务 version +1；UPDATE 跨任务迁移时新旧两个任务各 +1。
// 存储位置：独立窄表 task_scope_version（不加 tasks 列，理由见
// db/schema_task_scope_version.sql 文件头）。

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"sync"
)

//go:embed schema_task_scope_version.sql
var taskScopeVersionSchemaSQL string

//go:embed schema_scope_version_relations.sql
var scopeVersionRelationsSchemaSQL string

// taskScopeVersionSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var taskScopeVersionSchemaReady sync.Map

// scopeVersionRelationsReady 标记 CARD-08 补充触发器已就位。
var scopeVersionRelationsReady sync.Map

// EnsureScopeVersionRelations 幂等补上 task_relations / 任务自身与来源任务软删触发器。
// tasks.deleted_at 变更时既 bump 任务自身版本（自身从 context_tasks 消失/回来），
// 也 bump 依赖它的目标任务版本（fail-closed；归档恢复的整任务删+回填照常兼容）。
func (d *DB) EnsureScopeVersionRelations() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := scopeVersionRelationsReady.Load(d.DB); ok {
		return nil
	}
	if err := d.EnsureTaskScopeVersionSchema(); err != nil {
		return err
	}
	if _, err := d.Exec(scopeVersionRelationsSchemaSQL); err != nil {
		return fmt.Errorf("应用范围版本关系触发器失败: %w", err)
	}
	scopeVersionRelationsReady.Store(d.DB, struct{}{})
	return nil
}

// ErrScopeVersionTaskNotFound 表示任务行不存在，范围版本无从读取。
//
// 读取侧按 fail-closed 处理：任务不存在**报错**，不静默返回 0——
// 0 是一个合法版本值（范围自迁移以来从未变更），把它与「任务不存在」混同
// 会让审批侧把「查不到任务」误判成「范围未变」。
var ErrScopeVersionTaskNotFound = errors.New("任务不存在：无法读取授权范围版本")

// EnsureTaskScopeVersionSchema 幂等补上 task_scope_version 表、触发器与历史回填。
// 启动期用迁移连接调用；运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
func (d *DB) EnsureTaskScopeVersionSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := taskScopeVersionSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(taskScopeVersionSchemaSQL); err != nil {
		return fmt.Errorf("应用任务范围版本 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	taskScopeVersionSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ScopeVersionOf 返回任务的授权范围版本（审批绑定与回放比对用）。
//
// 语义：
//   - 任务存在且发生过范围变更 ⇒ 该任务自迁移以来的变更计数（单调递增）；
//   - 任务存在但从未变更过范围（迁移时无范围行、之后也没有任何 task_scope 写入）
//     ⇒ 0；
//   - 任务行不存在（含 taskID<=0）⇒ 返回 ErrScopeVersionTaskNotFound，
//     **不返回 0**（fail-closed：审批侧据此拒绝，而不是当成「范围未变」）。
//
// 与 ScopeVersionForTask 的区别：后者是事件信封的范围水位（MAX(id)），
// 不覆盖撤销，**审批侧禁止使用**。
//
// 本接口只判「tasks 行是否存在」：软删（deleted_at 非空）与归档中的任务
// 仍返回版本值——但软删/恢复会 bump 该任务（及来源该任务的目标任务）的版本，
// 让旧审批与旧 scopeDigest 失效；审批侧若要对已软删任务 fail-closed，
// 需自行判 deleted_at。
func (d *DB) ScopeVersionOf(ctx context.Context, taskID int64) (int64, error) {
	if d == nil || d.DB == nil {
		return 0, errors.New("数据库未装配")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if taskID <= 0 {
		return 0, fmt.Errorf("%w: task_id=%d", ErrScopeVersionTaskNotFound, taskID)
	}
	if err := d.EnsureTaskScopeVersionSchema(); err != nil {
		return 0, err
	}
	var v int64
	err := d.QueryRowContext(ctx, `SELECT COALESCE((SELECT version FROM task_scope_version WHERE task_id=$1), 0)
FROM tasks WHERE id=$1`, taskID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: task_id=%d", ErrScopeVersionTaskNotFound, taskID)
	}
	if err != nil {
		return 0, fmt.Errorf("读取任务授权范围版本失败: %w", err)
	}
	return v, nil
}
