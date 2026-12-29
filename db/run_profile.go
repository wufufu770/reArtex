package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"sync"
)

// 运行档位访问层（D-03-W1，0.15.142）。
//
// 分工与纪律：
//   - DDL 走独立幂等文件 db/schema_run_profile.sql（db/schema.sql 是 RESERVED），
//     由 EnsureRunProfileSchema 在启动期应用（0.15.128 教训：漏接启动期会让
//     第一次读档报 42P01）。
//   - Gate 是【纯函数真值表】，只按档位裁决，不重做任何安全判定（Tier 判定、
//     范围校验、SoD 都是各自确定性层的职责——Gate 只消费它们的结论）。
//   - tier 输入取 agent.Tier 的 int 值（1/2/3）；词表权威在 agent/tier_judge.go
//     （db 不反向 import，不重定义词表）。TierUnknown(0)/未知值按 fail-closed
//     归 escalate（与 tier_judge 的 TierUnknown 注释同口径：既非 T1 也非 T2）。
//   - 模型侧零写路径：Upsert 只供人工变更通道（D-03-W3 API，requireAuth）；
//     GetOrDefault 无记录 → L1（最严档，不是放行）。

var (
	//go:embed schema_run_profile.sql
	runProfileSchemaSQL   string
	runProfileSchemaReady sync.Map // *sql.DB -> struct{}（每连接幂等一次）
)

// EnsureRunProfileSchema 应用 run_profiles 的幂等 DDL。启动期由 db.Open 调用
// （db/db.go 一行接线）；测试直连也可先调它。
func (d *DB) EnsureRunProfileSchema() error {
	if _, ok := runProfileSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(runProfileSchemaSQL); err != nil {
		return fmt.Errorf("应用 run profile schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	runProfileSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// 运行档位三值（CHECK 同源）。
const (
	RunProfileL1 = "L1" // 人工监督默认档：T1/T2 放行，T3 一律升级人工
	RunProfileL2 = "L2" // 半自动：同 L1（T3 升级落 D-12 异常中心，未落地前=人工）
	RunProfileL3 = "L3" // 自主档：包内 T1/T2 自动，包外 deny，T3 仍升级
)

// GateDecision 是档位裁决的三值。
const (
	GateAllow    = "allow"    // 按既有链路自动执行
	GateEscalate = "escalate" // 升级人工审批（D-12 落地前=既有人工审批路径）
	GateDeny     = "deny"     // 直接拒绝（不产生审批卡片）
)

// GateDeleteApproval 是 AUTO-28 bounded 裁决新增的第四值：删除动作不自动
// 执行也不直接拒绝——转第 7 节 DeleteApproval（AUTO-25 台账）一次性人工
// 确认。既有三值语义不变（旧调用方零影响）。
const GateDeleteApproval = "delete_approval"

// 运行档位来源两值（AUTO-28 落列）：auto=AUTO 解析（验证过的策略包下解析
// 成 L3 bounded；策略包缺失/无效时拒绝自主执行落 L1）；manual=用户锁定，
// AUTO 解析不得改写（与 difficulty_mode/execution_depth_mode 同构）。
const (
	RunProfileModeAuto   = "auto"
	RunProfileModeManual = "manual"
)

// ErrRunProfileVersionConflict 是 Upsert 的乐观锁冲突。
var ErrRunProfileVersionConflict = errors.New("run profile: version 冲突（已被并发修改，请刷新后重试）")

// RunProfile 是一个任务的运行档位行。
type RunProfile struct {
	ID             int64  `json:"id"`
	TaskID         int64  `json:"task_id"`
	Level          string `json:"level"`
	Mode           string `json:"mode"`            // AUTO-28：auto=AUTO 解析 / manual=用户锁定
	BudgetTokens   int64  `json:"budget_tokens"`   // D-13 消费；0=未设
	MaxConcurrency int    `json:"max_concurrency"` // D-13 消费；0=未设
	CreatedBy      string `json:"created_by"`
	UpdatedBy      string `json:"updated_by"`
	Version        int    `json:"version"`
}

// Gate 按档位裁决一个动作（纯函数，无 IO——卡面③真值表）：
//
//	L1：T1 allow / T2 allow / T3 escalate（包内外同表——人工监督档不看出入包）；
//	L2：同 L1（T3 escalate 落 D-12，未落地前=既有人工审批）；
//	L3：T3 escalate → !inPolicy deny → 其余 allow（自主档只信包内）；
//	未知档位 → deny（fail-closed）。
//
// TierUnknown(0)/任何非 1/2/3 的 tier 值按 fail-closed 归 escalate（L3 下同样
// escalate——它不是「其余 allow」里的已知安全层）。
func (p *RunProfile) Gate(tier int, inPolicy bool) string {
	if p == nil {
		return GateDeny // nil 档位 = 无法判定 → fail-closed
	}
	switch p.Level {
	case RunProfileL1, RunProfileL2:
		if tier == 1 || tier == 2 {
			return GateAllow
		}
		return GateEscalate // T3 与未知 tier 一律升级人工
	case RunProfileL3:
		if tier == 3 {
			return GateEscalate // 自主档也不自动执行高风险层
		}
		if tier != 1 && tier != 2 {
			return GateEscalate // 未知 tier fail-closed
		}
		if !inPolicy {
			return GateDeny // 包外动作在自主档下直接拒绝
		}
		return GateAllow
	default:
		return GateDeny // 未知档位 fail-closed
	}
}

// GetRunProfile 读一个任务的档位（无记录返回 nil, nil）。
func (d *DB) GetRunProfile(taskID int64) (*RunProfile, error) {
	if d == nil {
		return nil, fmt.Errorf("run profile: db 为空")
	}
	p := &RunProfile{}
	err := d.QueryRow(`SELECT id, task_id, level, COALESCE(mode,'manual'), budget_tokens, max_concurrency,
COALESCE(created_by,''), COALESCE(updated_by,''), version
FROM run_profiles WHERE task_id=$1`, taskID).
		Scan(&p.ID, &p.TaskID, &p.Level, &p.Mode, &p.BudgetTokens, &p.MaxConcurrency,
			&p.CreatedBy, &p.UpdatedBy, &p.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("run profile: 读档: %w", err)
	}
	return p, nil
}

// GetOrDefaultRunProfile 读档，无记录 → L1 默认行（最严档 fail-closed——不是
// 放行）。version=0 表示「默认档，尚未落库」（Upsert 时按 INSERT 处理）。
// Mode 默认 auto（AUTO-28：新任务不再要求人工选档；无记录=未落库的默认态，
// 解析面 ResolveRunProfileLevel 按策略包验证结果解析）。
func (d *DB) GetOrDefaultRunProfile(taskID int64) (*RunProfile, error) {
	p, err := d.GetRunProfile(taskID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p, nil
	}
	return &RunProfile{TaskID: taskID, Level: RunProfileL1, Mode: RunProfileModeAuto, Version: 0}, nil
}

// UpsertRunProfile 人工变更通道：无记录 INSERT（version=1）；有记录按乐观锁
// UPDATE（expectedVersion 不符 → ErrRunProfileVersionConflict）。每次变更
// version+1、updated_at=now。operator 是人工身份（审计与 updated_by 同源）。
// 非法 level 在 CHECK 层拒绝，这里先白名单（调用方 API 也校验，双层）。
// AUTO-28：人工写档即锁定——mode 恒落 manual（显式选档=用户锁定，AUTO-03
// 第 6 步同款纪律；auto 解析面不得改写 manual 行）。
func (d *DB) UpsertRunProfile(p *RunProfile, expectedVersion int, operator string) error {
	if d == nil || p == nil {
		return fmt.Errorf("run profile: db/行 为空")
	}
	switch p.Level {
	case RunProfileL1, RunProfileL2, RunProfileL3:
	default:
		return fmt.Errorf("run profile: 非法档位 %q（只能是 L1/L2/L3）", p.Level)
	}
	if operator == "" {
		return fmt.Errorf("run profile: 缺少操作者身份（人工通道专用）")
	}
	// 先试 UPDATE（乐观锁）。
	res, err := d.Exec(`UPDATE run_profiles SET level=$1, mode='manual', budget_tokens=$2, max_concurrency=$3,
updated_by=$4, version=version+1, updated_at=now()
WHERE task_id=$5 AND version=$6`,
		p.Level, p.BudgetTokens, p.MaxConcurrency, operator, p.TaskID, expectedVersion)
	if err != nil {
		return fmt.Errorf("run profile: 改档: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return nil
	}
	// UPDATE 未命中：可能是无记录（expectedVersion==0 的首次落库）或版本冲突。
	if expectedVersion == 0 {
		var id int64
		err := d.QueryRow(`INSERT INTO run_profiles
(task_id, level, mode, budget_tokens, max_concurrency, created_by, updated_by)
VALUES ($1,$2,'manual',$3,$4,$5,$5)
ON CONFLICT (task_id) DO NOTHING
RETURNING id`, p.TaskID, p.Level, p.BudgetTokens, p.MaxConcurrency, operator).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			// 行已存在（并发首建/读档后他人先建）→ 按冲突处理。
			return ErrRunProfileVersionConflict
		}
		if err != nil {
			return fmt.Errorf("run profile: 首建: %w", err)
		}
		return nil
	}
	return ErrRunProfileVersionConflict
}

// ---------- AUTO-28（0.17.31）：mode 解析面与 bounded 裁决 ----------

// ResolveRunProfileLevel 按 mode 与策略包验证结果解析运行档位（纯函数）：
//   - manual：current 原样返回——用户锁定不被 AUTO 解析改写（旧任务保留已有
//     profile，不自动更改历史语义；AUTO-03 第 6 步同款）；
//   - auto：策略包验证通过 → L3（bounded 自主档）；未通过（策略包缺失/哈希
//     无效/SoD 或 ActionGate 未安装）→ 拒绝启动自主执行，落 L1 最严档——
//     绝不把「旧审批关闭」当作 fallback，也绝不静默给 L3；
//   - 非法 mode → error（fail-closed）。
func ResolveRunProfileLevel(mode, current string, policyVerified bool) (string, error) {
	switch mode {
	case RunProfileModeManual:
		return current, nil
	case RunProfileModeAuto:
		if policyVerified {
			return RunProfileL3, nil
		}
		return RunProfileL1, nil
	default:
		return "", fmt.Errorf("run profile: 非法 mode %q（只能是 auto/manual）", mode)
	}
}

// GateAction 是 bounded 档（mode=auto 解析出的 L3）的动作裁决真值表（卡面
// §8.1 原文钉住——bounded 定义由代码保证）：
//
//	策略包未验证 → deny（自主执行的前提不存在）；
//	scope 不允许 → deny（越界直接拒绝，不产生人工「放行一次」入口）；
//	删除动作     → GateDeleteApproval（唯一人工确认类，转 DeleteApproval）；
//	其余         → allow（scope 内非删除动作自动执行）。
//
// 与既有 Gate(tier, inPolicy) 的分工：Gate 消费 Tier 结论服务 L1/L2/L3 全档
// （人工监督档语义不变）；GateAction 只服务 bounded 档的确定性四步流，删除
// 识别结论由 internal/actionpolicy 语义识别（AUTO-22）产出。nil 档位 deny。
func (p *RunProfile) GateAction(class string, policyVerified, scopeAllows bool) string {
	if p == nil {
		return GateDeny
	}
	if !policyVerified {
		return GateDeny
	}
	if !scopeAllows {
		return GateDeny
	}
	if class == "delete" {
		return GateDeleteApproval
	}
	return GateAllow
}
