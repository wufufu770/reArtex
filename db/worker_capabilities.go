package db

import (
	_ "embed"
	"fmt"
	"strings"
	"sync"
)

// worker 能力注册访问层（D-04-W2，0.15.134）。
//
// 分工与纪律：
//   - DDL 走独立幂等文件 db/schema_worker_capabilities.sql（db/schema.sql 是
//     RESERVED），由 EnsureWorkerCapabilitiesSchema 在启动期应用——与
//     EnsurePlanDagSchema 同款模式。
//   - 能力是 worker 的静态声明：宿主装配注入清单（engine.WorkerCapabilitySource），
//     写入走本层幂等 upsert；claimNext 按 (task_id, worker_name) 读回做匹配。
//     模型没有任何写本表的通道（安全要求：能力不是模型可写面）。
//   - 词表纪律与 intent_kind.go 同源：能力词用意图种类的规范四词
//     （recon/exploit/verify/general）。注册入口过 NormalizeIntentKind——它是
//     卡面点名的「能力词汇基座」；认不出/空串归 general（与意图侧写入时归一
//     同一口径），配置拼错词降级为只认 general，不会静默变成全放行。
//   - 表按任务作用域（PK 含 task_id）：worker 名跨任务重编，全局按名字存取会
//     跨任务串注册、退出清理误删并行任务的行。作用域决策见 schema 文件头。

var (
	//go:embed schema_worker_capabilities.sql
	workerCapabilitiesSchemaSQL   string
	workerCapabilitiesSchemaReady sync.Map // *sql.DB -> struct{}（每连接幂等一次）
)

// EnsureWorkerCapabilitiesSchema 应用 worker_capabilities 的幂等 DDL。启动期
// 由 db.Open 调用（db/db.go 一行接线）；测试直连也可先调它。
func (d *DB) EnsureWorkerCapabilitiesSchema() error {
	if _, ok := workerCapabilitiesSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(workerCapabilitiesSchemaSQL); err != nil {
		return fmt.Errorf("应用 worker capabilities schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	workerCapabilitiesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// RegisterWorkerCapabilities 幂等注册一个 worker 的能力清单（同一事务内：
// upsert 新清单 + 清掉本次清单之外的旧行——worker 换了静态配置重注册时，
// 缩减的能力不留僵尸行）。caps 里的自由文本逐词过 NormalizeIntentKind 归一，
// 归一后去重；空清单 = 清空该 worker 的注册（下次匹配按未注册全放行）。
func (d *DB) RegisterWorkerCapabilities(taskID int64, worker string, caps []string) error {
	if d == nil {
		return fmt.Errorf("worker capabilities: db 为空")
	}
	worker = strings.TrimSpace(worker)
	if worker == "" {
		return fmt.Errorf("worker capabilities: worker 名为空")
	}
	norm := make([]string, 0, len(caps))
	seen := make(map[string]bool, len(caps))
	for _, c := range caps {
		k := NormalizeIntentKind(c) // 空串/认不出 → general（词汇基座口径）
		if !seen[k] {
			seen[k] = true
			norm = append(norm, k)
		}
	}
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("worker capabilities: 开事务: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM worker_capabilities
WHERE task_id=$1 AND worker_name=$2 AND capability <> ALL($3::text[])`,
		taskID, worker, norm); err != nil {
		return fmt.Errorf("worker capabilities: 清理旧注册: %w", err)
	}
	for _, k := range norm {
		if _, err := tx.Exec(`INSERT INTO worker_capabilities (task_id, worker_name, capability)
VALUES ($1, $2, $3)
ON CONFLICT (task_id, worker_name, capability) DO UPDATE SET registered_at = now()`,
			taskID, worker, k); err != nil {
			return fmt.Errorf("worker capabilities: 注册 %q: %w", k, err)
		}
	}
	return tx.Commit()
}

// WorkerCapabilities 读一个 worker 当前注册的能力词（未注册返回空切片，nil 错
// 误——claimNext 据此走「无注册=全放行」的兼容分支）。
func (d *DB) WorkerCapabilities(taskID int64, worker string) ([]string, error) {
	if d == nil {
		return nil, fmt.Errorf("worker capabilities: db 为空")
	}
	rows, err := d.Query(`SELECT capability FROM worker_capabilities
WHERE task_id=$1 AND worker_name=$2 ORDER BY capability`, taskID, worker)
	if err != nil {
		return nil, fmt.Errorf("worker capabilities: 读注册: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("worker capabilities: 扫描: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteWorkerCapabilities 删除一个 worker 在本任务的全部注册行（workerLoop
// 退出时的清理，防僵尸能力）。行不存在 = 幂等成功。
func (d *DB) DeleteWorkerCapabilities(taskID int64, worker string) error {
	if d == nil {
		return fmt.Errorf("worker capabilities: db 为空")
	}
	if _, err := d.Exec(`DELETE FROM worker_capabilities
WHERE task_id=$1 AND worker_name=$2`, taskID, worker); err != nil {
		return fmt.Errorf("worker capabilities: 清理注册: %w", err)
	}
	return nil
}

// DeleteTaskWorkerCapabilities 删除一个任务的全部注册行（engine.Run 重入时的
// 一次性清场：重启后 worker 编号/清单可能与上一轮不同，残留行会让防饿死反查
// 把能力错记为「有人能做」而饿死真实可领的意图）。
func (d *DB) DeleteTaskWorkerCapabilities(taskID int64) error {
	if d == nil {
		return fmt.Errorf("worker capabilities: db 为空")
	}
	if _, err := d.Exec(`DELETE FROM worker_capabilities WHERE task_id=$1`, taskID); err != nil {
		return fmt.Errorf("worker capabilities: 清场: %w", err)
	}
	return nil
}

// TaskHasWorkerCapability 反查：本任务是否还有【任何】注册 worker 具备该能力。
// claimNext 防饿死分支用——认领者自己不具备、且全任务没人具备时放行（卡面
// 明示：全 worker 不匹配 → 谁都能领，不饿死）。
func (d *DB) TaskHasWorkerCapability(taskID int64, capability string) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("worker capabilities: db 为空")
	}
	var exists bool
	err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM worker_capabilities
WHERE task_id=$1 AND capability=$2)`, taskID, capability).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("worker capabilities: 反查 %q: %w", capability, err)
	}
	return exists, nil
}
