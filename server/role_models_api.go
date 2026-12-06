package server

// ---------- 六角色模型分配面（K-09，0.15.235）----------
//
// GET    /api/llm/role-models        六行角色视图：绑定或「未绑定（回退默认）」
//                                    + 调用点状态（诚实标注，不谎报已接线）
// PUT    /api/llm/role-models/{role} 绑定 {profile_name}（非法角色 400、profile
//                                    不存在 400；改绑下一次调用即生效）
// DELETE /api/llm/role-models/{role} 解绑 → 回退默认主模型
//
// 调用点状态口径（与 db/role_models.go 头注释、页面标注三处一致）：
//   agent-surface       main/command——planner/mainagent 的既有 agent 绑定
//                       （agents.llm_profile_id）就是卡面说的「现有 profile」；
//                       本表不与其形成双选择权威，重路由需按
//                       agent/model_router.go 头部的停止条件拆独立评审
//   pending-tier0       gate/review——调用点在 Tier-0 锁定文件（auditor_gate.go /
//                       sod_chain.go normalizer 链），接线需人工决策（同
//                       0.15.233 差异登记⑤）；retester 复测另有 agent 绑定面
//   pending-call-point  supervise——监督器是确定性状态机，当前没有模型调用点
//   wired               monitor——MonitorJudgeFromServer 每次判定前经本表解析
//
// 权限口径与既有 LLM 配置面一致：requireAuth 之内（settings 面，operator JWT）。

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmregistry"
	"github.com/Autumn-27/norma/llm"
)

// roleCallPointStatus 是角色的调用点接线状态（页面原样展示，不粉饰）。
type roleCallPointStatus struct {
	CallPoint string `json:"call_point"`
	Note      string `json:"note"`
}

var roleCallPoints = map[string]roleCallPointStatus{
	db.RoleMain:      {CallPoint: "agent-surface", Note: "调用点=既有 agent 绑定/全局默认（planner/mainagent 现有 profile）；本表绑定暂不重路由"},
	db.RoleCommand:   {CallPoint: "agent-surface", Note: "调用点=planner 既有 agent 绑定面；本表绑定暂不重路由"},
	db.RoleGate:      {CallPoint: "pending-tier0", Note: "调用点（SoD 判官装配线）在 Tier-0 锁定文件，接线待人工决策"},
	db.RoleReview:    {CallPoint: "pending-tier0", Note: "评审规整链调用点在 Tier-0 锁定文件；retester 复测另有 agent 绑定面"},
	db.RoleSupervise: {CallPoint: "pending-call-point", Note: "监督器当前是确定性状态机，没有模型调用点（绑定已持久化待接线）"},
	db.RoleMonitor:   {CallPoint: "wired", Note: "监测判定已接线：改绑下一次判定即生效"},
}

type roleModelView struct {
	Role        string `json:"role"`
	Vendor      string `json:"vendor"`
	Model       string `json:"model"`
	ProfileName string `json:"profile_name"`
	UpdatedBy   string `json:"updated_by,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	Fallback    bool   `json:"fallback"`
	CallPoint   string `json:"call_point"`
	Note        string `json:"note"`
}

func (s *Server) roleModelsListHandler(w http.ResponseWriter, _ *http.Request) {
	bound, err := s.m.pg.ListRoleModels()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	byRole := map[string]*db.RoleModel{}
	for _, m := range bound {
		byRole[m.Role] = m
	}
	views := make([]roleModelView, 0, len(db.AllRoles))
	for _, role := range db.AllRoles {
		st := roleCallPoints[role]
		if m, ok := byRole[role]; ok {
			views = append(views, roleModelView{
				Role: m.Role, Vendor: m.Vendor, Model: m.Model, ProfileName: m.ProfileName,
				UpdatedBy: m.UpdatedBy, UpdatedAt: m.UpdatedAt.UTC().Format("2006-01-02 15:04:05"),
				Fallback: false, CallPoint: st.CallPoint, Note: st.Note,
			})
			continue
		}
		// 未绑定：回退默认主模型——页面明确标注，不静默用错模型（卡面①）。
		views = append(views, roleModelView{
			Role: role, Fallback: true, CallPoint: st.CallPoint, Note: st.Note,
			ProfileName: "（未绑定——回退默认主模型）",
		})
	}
	writeJSON(w, 200, map[string]any{"roles": views})
}

func (s *Server) roleModelsSetHandler(w http.ResponseWriter, r *http.Request) {
	role := r.PathValue("role")
	if err := db.ValidateRoleModelRole(role); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var req struct {
		ProfileName string `json:"profile_name"`
	}
	if err := decode(r, &req); err != nil || strings.TrimSpace(req.ProfileName) == "" {
		writeErr(w, 400, "profile_name 不能为空")
		return
	}
	// 快照取自 profile 现值（vendor 按 base_url 对预设表认家，认不出留空）。
	profiles, err := s.m.pg.ListProfiles()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	var profile *db.LLMProfile
	for _, p := range profiles {
		if p.Name == strings.TrimSpace(req.ProfileName) {
			profile = p
			break
		}
	}
	if profile == nil {
		writeErr(w, 400, "profile 不存在："+req.ProfileName)
		return
	}
	m := &db.RoleModel{
		Role: role, Vendor: vendorForBaseURL(profile.BaseURL), Model: profile.Model,
		ProfileName: profile.Name, UpdatedBy: "operator",
	}
	if err := s.m.pg.SetRoleModel(m); err != nil {
		if errors.Is(err, db.ErrRoleModelInvalidRole) || errors.Is(err, db.ErrRoleModelProfileMissing) {
			writeErr(w, 400, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	st := roleCallPoints[role]
	writeJSON(w, 200, map[string]any{"role": role, "profile_name": profile.Name,
		"model": profile.Model, "call_point": st.CallPoint, "note": st.Note})
}

func (s *Server) roleModelsDeleteHandler(w http.ResponseWriter, r *http.Request) {
	role := r.PathValue("role")
	if err := s.m.pg.DeleteRoleModel(role); err != nil {
		if errors.Is(err, db.ErrRoleModelInvalidRole) {
			writeErr(w, 400, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"role": role, "fallback": true})
}

// vendorForBaseURL 按 base_url 在厂商预设表里认家（K-06 注册表的展示性快照；
// 认不出留空——自定义网关不硬贴厂商名）。
func vendorForBaseURL(baseURL string) string {
	for _, p := range llmregistry.VendorPresets {
		if p.BaseURL == baseURL {
			return p.Vendor
		}
	}
	return ""
}

// roleBoundProvider 按 role_models 绑定解析 provider——K-09 的角色绑定读点
// （monitor 判定面在用）。每次调用现查不缓存（改绑下一次调用即生效）；绑定
// 不存在或指向的 profile 构建失败一律 ok=false，调用方回退默认——「未绑定」
// 是常态语义不是故障，绝不因绑定层面的问题硬失败调用。
func (s *Server) roleBoundProvider(role string) (llm.Provider, agent.Config, bool) {
	m, err := s.m.pg.GetRoleModel(role)
	if err != nil || m == nil {
		return nil, agent.Config{}, false
	}
	profiles, err := s.m.pg.ListProfiles()
	if err != nil {
		return nil, agent.Config{}, false
	}
	for _, p := range profiles {
		if p.Name == m.ProfileName {
			return s.providerForProfile(p.ID)
		}
	}
	return nil, agent.Config{}, false
}
