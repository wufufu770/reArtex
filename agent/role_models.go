package agent

// K-09（0.15.235）六角色模型解析层。
//
// ResolveRoleModel 是角色绑定的唯一读入口：查 role_models 命中返回绑定；
// 未命中返回默认主模型 + Fallback=true——调用方据此知道「这单跑的是回退，
// 不是该角色专属模型」，页面同口径标注「未绑定（回退默认）」，不静默用错模型。
//
// 解析结果在每次调用前现查，不缓存绑定（卡面：不缓存过期的绑定——改绑后下一
// 次调用即生效）。返回值携带完整 RoleModel 快照供留痕；绑定被删除后下一次
// 解析自然回到回退态。

import (
	"github.com/Autumn-27/artex/db"
)

// ResolvedRoleModel 是一次角色解析的结论：绑定本身 + 是否走了回退。
type ResolvedRoleModel struct {
	db.RoleModel
	Fallback bool `json:"fallback"` // true = 未绑定，回退默认主模型
}

// ResolveRoleModel 解析一个角色当前应使用的模型绑定。role 非法原样透传 db 层
// 的词表错误（调用方 fail-closed，不猜）；未绑定返回 Fallback=true 的默认态
// （defaultProfile 即默认主模型的 profile 名——通常是全局 active profile）。
func ResolveRoleModel(d *db.DB, role, defaultProfile string) (ResolvedRoleModel, error) {
	m, err := d.GetRoleModel(role)
	if err != nil {
		return ResolvedRoleModel{}, err
	}
	if m != nil {
		return ResolvedRoleModel{RoleModel: *m}, nil
	}
	return ResolvedRoleModel{
		RoleModel: db.RoleModel{Role: role, ProfileName: defaultProfile},
		Fallback:  true,
	}, nil
}
