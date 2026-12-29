package db

// L-01（0.15.239）审批三档口径（decision_kind）：human 人工 / auto 自动执行 /
// ai 模型裁决。档位是检索维度，decision_source 是档位下的细分来源
// （auto 档分 rule/shortcircuit；ai 档 source 恒为 model）。
//
// schema 属主说明：intercept_pending 表体与 decision_source 列在 db/schema.sql
// （RESERVED，别的单元持有），本单元的 DDL 走独立幂等文件
// db/schema_intercept_kind.sql + EnsureInterceptKindSchema（bg_task 同范式）。
//
// 写路径三分流的落点约束：intercept/ 包在 Tier-0 锁内（仅 prompt.go 可动），
// ResolveIntercept / CreateDecidedIntercept 的调用方不改签名传档位——档位在
// db 层写点推导（对本包全部调用方穷尽且确定，推导依据见各函数注释）。

import (
	_ "embed"
	"fmt"
	"sync"
)

//go:embed schema_intercept_kind.sql
var interceptKindSchemaSQL string

// interceptKindSchemaReady 记录某个连接已经应用过 decision_kind 补丁。
var interceptKindSchemaReady sync.Map

// EnsureInterceptKindSchema 应用 L-01 幂等补丁（加列+回填+索引）。启动迁移块
// 应用一次、markRuntimeSchemasReady 打就位标记，运行期懒执行变空操作
// （受限角色无 DDL 权限——v0.9.16 事故的既定修法）。
func (d *DB) EnsureInterceptKindSchema() error {
	if _, ok := interceptKindSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(interceptKindSchemaSQL); err != nil {
		return fmt.Errorf("应用审批三档 decision_kind schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	interceptKindSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// 审批三档取值（与前端筛选、server 白名单共用同一词表）。
const (
	DecisionKindHuman = "human" // 人工审批：审批卡上点允许/拒绝
	DecisionKindAuto  = "auto"  // 自动执行：规则/短路表自动放行拦截、审批超时策略
	DecisionKindAI    = "ai"    // 模型裁决：判官兜底
)

// interceptCancelReason 是任务终止时对挂起审批的系统兜底拒绝理由——
// intercept/intercept.go 两处 ctx.Done 分支写入的同一常量（该文件在 Tier-0 锁内，
// 无法改为共享常量，此处镜像并注释同源；若锁内文案变更，回填与写档需同步）。
const interceptCancelReason = "工作已取消"

// interceptKind 把 decision_source 归并到三档口径。unknown 不写档位（留空）——
// 无法归属的历史行不猜档位，与回填口径一致。
func interceptKind(source string) string {
	switch source {
	case "model":
		return DecisionKindAI
	case "rule", "shortcircuit":
		return DecisionKindAuto
	}
	return ""
}

// resolveDecisionKind 推断 settle 点（ResolveIntercept）的三档口径。
//
// intercept/ 包 Tier-0 锁内的三个调用方不改签名，只能按入参结构推断（对当前
// 全部调用方穷尽且确定）：
//   - status=timeout → auto：超时策略是 operator 配置驱动的自动动作；
//   - reason=工作已取消 → auto：任务终止的系统兜底拒绝（两处 ctx.Done 分支
//     写入同一常量，非人工在审批卡上的操作）；
//   - 其余 → human：interceptor.Decide（HTTP 人工裁决）传「人工允许执行/
//     人工拒绝执行」。若未来新增调用方且语义不是人工裁决，必须同步本函数。
func resolveDecisionKind(status, reason string) string {
	if status == "timeout" || reason == interceptCancelReason {
		return DecisionKindAuto
	}
	return DecisionKindHuman
}

// ValidDecisionKind 三档词表唯一校验点（server 筛选参数白名单用）。
func ValidDecisionKind(kind string) bool {
	switch kind {
	case DecisionKindHuman, DecisionKindAuto, DecisionKindAI:
		return true
	}
	return false
}
