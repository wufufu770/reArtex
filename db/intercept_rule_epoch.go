package db

// INTERCEPT-EPOCH-1：拦截规则版本 epoch 的读取面。
//
// 背景：拦截规则与 intercept_enabled_tools 的进程内缓存没有 TTL，Invalidate
// 只在同进程写路径调用 ⇒ 外部直接改库时「API 显示新值、运行期仍用旧缓存」。
// intercept_rule_epoch 表由触发器维护（见 schema_intercept_rule_epoch.sql），
// 拦截器按「每进程每秒最多一次」轮询本接口，版本变化即失效缓存。
//
// DDL 走启动期迁移连接；受限运行角色没有 DDL 权限，运行期由
// markRuntimeSchemasReady 标记就位后 Ensure 变空操作（v0.9.16 事故的既定修法）。

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
)

//go:embed schema_intercept_rule_epoch.sql
var interceptRuleEpochSchemaSQL string

// interceptRuleEpochSchemaReady 记录某个连接已经应用过 epoch DDL。
var interceptRuleEpochSchemaReady sync.Map

// EnsureInterceptRuleEpochSchema 应用 epoch 表/递增函数/触发器 DDL（幂等）。
//
// 必须在 applySchema 之后调用：触发器引用 intercept_rules 与 settings。
func (d *DB) EnsureInterceptRuleEpochSchema() error {
	if _, ok := interceptRuleEpochSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(interceptRuleEpochSchemaSQL); err != nil {
		return fmt.Errorf("应用拦截规则版本 epoch schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	interceptRuleEpochSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// InterceptRuleEpoch 返回当前规则面版本号（单调递增）。
//
// 读失败按错误上抛：调用方必须保留旧缓存，不得把错误当成「版本 0」而误失效
// 或误判为未变化。表缺失（集群未初始化）同样走错误路径。
func (d *DB) InterceptRuleEpoch(ctx context.Context) (int64, error) {
	if err := d.EnsureInterceptRuleEpochSchema(); err != nil {
		return 0, err
	}
	var v int64
	if err := d.QueryRowContext(ctx,
		`SELECT COALESCE((SELECT version FROM intercept_rule_epoch WHERE id), 0)`).Scan(&v); err != nil {
		return 0, fmt.Errorf("读取拦截规则版本 epoch 失败: %w", err)
	}
	return v, nil
}
