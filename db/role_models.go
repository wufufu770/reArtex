// K-09（0.15.235）六角色模型分配：role_models 表的持久化面。
//
// 六个 LLM 角色（主模型/守门/漏洞评审/监督/指挥/监测）各自可绑定一个显式
// profile（llm_profiles.name）。角色名是常量枚举——写入口闸门拒绝六值之外的
// 任何词（卡面验收：'admin' 之类非法角色写入被拒），CHECK 约束只做库侧兜底。
// 未绑定的角色不存在行——解析层（agent.ResolveRoleModel）查不到即回退默认主
// 模型并标 fallback，不静默用错模型。
//
// 调用点接线现状（诚实口径，与页面标注一致）：
//   - monitor（监测）：已接线——server/monitor_judge.go MonitorJudgeFromServer
//     每次判定前经角色绑定解析 provider，改绑下一次调用即生效。
//   - gate（守门）/review（漏洞评审规整链）：调用点在 Tier-0 锁定文件
//     （auditor_gate.go / sod_chain.go），接线需人工决策（同 0.15.233 差异登记⑤）。
//   - supervise（监督）：监督器是确定性状态机，当前没有模型调用点（绑定持久化
//     但页面如实标注）。
//   - main/command：planner/mainagent 的既有 agent 绑定（agents.llm_profile_id）
//     就是卡面说的「现有 profile」——本表不与其形成双选择权威，重路由需按
//     agent/model_router.go 头部登记的停止条件拆独立评审。
package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"sync"
	"time"
)

//go:embed schema_role_models.sql
var roleModelsSchemaSQL string

var roleModelsSchemaReady sync.Map

// 六角色常量（卡面骨架逐字）。角色名不许自由文本：全仓只认这六个值。
const (
	RoleMain      = "main"      // 主模型
	RoleGate      = "gate"      // 守门（SoD 判官）
	RoleReview    = "review"    // 漏洞评审
	RoleSupervise = "supervise" // 监督
	RoleCommand   = "command"   // 指挥
	RoleMonitor   = "monitor"   // 监测
)

// AllRoles 是角色词表（新增角色先加常量再进此表——词表即权限边界）。
var AllRoles = []string{RoleMain, RoleGate, RoleReview, RoleSupervise, RoleCommand, RoleMonitor}

// ErrRoleModelInvalidRole 是非法角色名的闸门错误（卡面验收：非法角色写入被拒）。
var ErrRoleModelInvalidRole = errors.New("role_models: 非法角色（六角色之外不允许写入）")

// ErrRoleModelProfileMissing 是绑定的 profile 不存在的闸门错误：角色绑定指向
// llm_profiles.name，绑一个不存在的 profile 会让解析层静默回退默认——那正是
// 卡面要杜绝的「静默用错模型」，宁可写入时就拒绝。
var ErrRoleModelProfileMissing = errors.New("role_models: profile 不存在（绑定必须指向已有模型配置）")

// RoleModel 是一行角色绑定。ProfileName 是绑定的显式真相源；Vendor/Model 是
// 绑定时的快照（展示用，profile 改名/换模型后以 llm_profiles 现值为准）。
type RoleModel struct {
	Role        string    `json:"role"`
	Vendor      string    `json:"vendor"`
	Model       string    `json:"model"`
	ProfileName string    `json:"profile_name"`
	UpdatedBy   string    `json:"updated_by"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ValidateRoleModelRole 是角色词表的唯一校验点（写入口与查询入口共用）。
func ValidateRoleModelRole(role string) error {
	for _, r := range AllRoles {
		if r == role {
			return nil
		}
	}
	return ErrRoleModelInvalidRole
}

// EnsureRoleModelsSchema 幂等补上 role_models 表。启动期用迁移连接调用。
func (d *DB) EnsureRoleModelsSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := roleModelsSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(roleModelsSchemaSQL); err != nil {
		return fmt.Errorf("应用 role_models schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	roleModelsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// GetRoleModel 读一个角色的绑定。未绑定返回 (nil, nil)——调用方据此走回退
// 路径（不是错误：未绑定是常态，六角色默认全未绑定）。
func (d *DB) GetRoleModel(role string) (*RoleModel, error) {
	if err := ValidateRoleModelRole(role); err != nil {
		return nil, err
	}
	row := d.QueryRow(
		`SELECT role, vendor, model, profile_name, updated_by, updated_at FROM role_models WHERE role = $1`, role)
	var m RoleModel
	err := row.Scan(&m.Role, &m.Vendor, &m.Model, &m.ProfileName, &m.UpdatedBy, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读角色绑定 %s: %w", role, err)
	}
	return &m, nil
}

// SetRoleModel 写/改一个角色的绑定。闸门：角色 ∈ 六值、profile_name 必须在
// llm_profiles 里存在（防「绑了不存在的配置 → 静默回退」的假绑定）。Upsert：
// 同角色重复绑定覆盖旧值并更新 updated_by/updated_at。
func (d *DB) SetRoleModel(m *RoleModel) error {
	if m == nil {
		return errors.New("role_models: 绑定为空")
	}
	if err := ValidateRoleModelRole(m.Role); err != nil {
		return err
	}
	if m.ProfileName == "" {
		return errors.New("role_models: profile_name 不能为空（解绑走 DeleteRoleModel）")
	}
	var exists bool
	if err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM llm_profiles WHERE name = $1)`, m.ProfileName).Scan(&exists); err != nil {
		return fmt.Errorf("核对 profile %q: %w", m.ProfileName, err)
	}
	if !exists {
		return fmt.Errorf("%w: %q", ErrRoleModelProfileMissing, m.ProfileName)
	}
	// vendor/model 是绑定时刻的快照，写入口不替调用方编造：留空合法（解析层
	// 以 llm_profiles 现值为准，快照只做页面展示）。
	if _, err := d.Exec(
		`INSERT INTO role_models(role, vendor, model, profile_name, updated_by, updated_at)
		 VALUES ($1,$2,$3,$4,$5,now())
		 ON CONFLICT (role) DO UPDATE SET
		   vendor = EXCLUDED.vendor, model = EXCLUDED.model, profile_name = EXCLUDED.profile_name,
		   updated_by = EXCLUDED.updated_by, updated_at = now()`,
		m.Role, m.Vendor, m.Model, m.ProfileName, m.UpdatedBy); err != nil {
		return fmt.Errorf("写角色绑定 %s: %w", m.Role, err)
	}
	return nil
}

// DeleteRoleModel 解除绑定（回退默认主模型）。删除不存在的绑定不算错误
// （幂等——页面「回退默认」按钮按语义就该可重复点）。
func (d *DB) DeleteRoleModel(role string) error {
	if err := ValidateRoleModelRole(role); err != nil {
		return err
	}
	if _, err := d.Exec(`DELETE FROM role_models WHERE role = $1`, role); err != nil {
		return fmt.Errorf("删角色绑定 %s: %w", role, err)
	}
	return nil
}

// ListRoleModels 返回全部已绑定行（未绑定的角色不在表里，由调用方按 AllRoles
// 补齐回退视图）。按卡面词表顺序输出，不随物理行序漂移。
func (d *DB) ListRoleModels() ([]*RoleModel, error) {
	rows, err := d.Query(
		`SELECT role, vendor, model, profile_name, updated_by, updated_at FROM role_models`)
	if err != nil {
		return nil, fmt.Errorf("读角色绑定列表: %w", err)
	}
	defer rows.Close()
	byRole := map[string]*RoleModel{}
	for rows.Next() {
		var m RoleModel
		if err := rows.Scan(&m.Role, &m.Vendor, &m.Model, &m.ProfileName, &m.UpdatedBy, &m.UpdatedAt); err != nil {
			return nil, fmt.Errorf("扫描角色绑定: %w", err)
		}
		if err := ValidateRoleModelRole(m.Role); err != nil {
			// 库里出现词表外的行（CHECK 被人为绕过等）：如实报错，不静默丢弃。
			return nil, err
		}
		byRole[m.Role] = &m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历角色绑定: %w", err)
	}
	out := make([]*RoleModel, 0, len(AllRoles))
	for _, r := range AllRoles {
		if m, ok := byRole[r]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}
