package server

// J-02（0.15.220）Personal Agent 项目/目标追踪 REST 面。
//
// 范围语义：
//   - 这里只承载渗透测试项目/目标（personal_projects / objectives，J-01 表），
//     不出现通用任务、日程、邮件语义——表结构本身就是渗透测试容器。
//   - 宿主/API 面是「操作者可信」面（requireAuth 之内注册，与 bizRoutes 同一
//     口径）；agent 工具面上没有这些端点——目标状态写入路径没有 LLM。
//   - met 判定复用 C-05 goal_met 闸门的口径（确定性部分）：目标所属项目必须有
//     委派链到活任务，且该任务的可核验目标全部 met（goals_total>0 且
//     goals_met==goals_total——abandoned 算总数不算达成，与 TaskGradeFacts 同
//     谓词）。人工确认部分 = 操作者带证据调 PATCH；criterion 文本本身由人核对，
//     服务端强制的是证据链（零目标任务、读失败、无活任务都不构成达成证据，
//     fail-closed）。
//   - 判定接口（POST .../evaluate）是同一判定的 dry-run：前端标 met 前先调它
//     校验，不满足即提示、不写库；PATCH met 服务端重跑同一判定，不信任客户端。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// registerPersonalRoutes 注册 Personal Agent 项目/目标路由（requireAuth 之内）。
// 端点对账（J-02 注册 8 条 + J-03 增 23 条 = 31 条 + J-06 增 2 条 = 33 条；卡面
// 骨架清单 29 条，差额 = objectives/{id}/evaluate（J-02 的 met dry-run，前端先
// 判定后写库用）、delegations/approve-scope（扩范围审批记录面）、token/daily 与
// token/budget（J-06 卡面要求的三个 token 端点中，summary 已在 J-03 落地）。
func (s *Server) registerPersonalRoutes(mux *http.ServeMux) {
	// Profile / Preferences（J-03）
	mux.HandleFunc("GET /api/personal/profile", s.personalGetProfile)
	mux.HandleFunc("PUT /api/personal/profile", s.personalPutProfile)
	mux.HandleFunc("GET /api/personal/preferences", s.personalListPreferences)
	mux.HandleFunc("PUT /api/personal/preferences", s.personalPutPreference)
	// Projects（J-02 + J-03 DELETE）
	mux.HandleFunc("GET /api/personal/projects", s.personalListProjects)
	mux.HandleFunc("POST /api/personal/projects", s.personalCreateProject)
	mux.HandleFunc("GET /api/personal/projects/{id}", s.personalGetProject)
	mux.HandleFunc("PATCH /api/personal/projects/{id}", s.personalUpdateProject)
	mux.HandleFunc("DELETE /api/personal/projects/{id}", s.personalDeleteProject)
	// Objectives（J-02 + J-03 GET/{id} 与 /verify 别名）
	mux.HandleFunc("GET /api/personal/objectives", s.personalListObjectives)
	mux.HandleFunc("POST /api/personal/objectives", s.personalCreateObjective)
	mux.HandleFunc("GET /api/personal/objectives/{id}", s.personalGetObjective)
	mux.HandleFunc("PATCH /api/personal/objectives/{id}", s.personalUpdateObjective)
	mux.HandleFunc("POST /api/personal/objectives/{id}/verify", s.personalEvaluateObjective) // goal_met 判定 dry-run，与 /evaluate 同一实现
	mux.HandleFunc("POST /api/personal/objectives/{id}/evaluate", s.personalEvaluateObjective)
	// Delegations（J-03：生命周期 + 人工干预 + 时间线 + 审批记录面）
	mux.HandleFunc("GET /api/personal/delegations", s.personalListDelegations)
	mux.HandleFunc("POST /api/personal/delegations", s.personalCreateDelegation)
	mux.HandleFunc("POST /api/personal/delegations/approve-scope", s.personalApproveDelegationScope)
	mux.HandleFunc("GET /api/personal/delegations/{id}", s.personalGetDelegation)
	mux.HandleFunc("PATCH /api/personal/delegations/{id}", s.personalPatchDelegation)
	mux.HandleFunc("POST /api/personal/delegations/{id}/pause", s.personalPauseDelegation)
	mux.HandleFunc("POST /api/personal/delegations/{id}/resume", s.personalResumeDelegation)
	mux.HandleFunc("POST /api/personal/delegations/{id}/cancel", s.personalCancelDelegation)
	mux.HandleFunc("POST /api/personal/delegations/{id}/flag", s.personalFlagDelegation)
	mux.HandleFunc("GET /api/personal/delegations/{id}/timeline", s.personalDelegationTimeline)
	// Events / Reminders（J-03 读面；J-04 在此之上加主动推送）
	mux.HandleFunc("GET /api/personal/events", s.personalListEvents)
	mux.HandleFunc("POST /api/personal/events/{id}/ack", s.personalAckEvent)
	mux.HandleFunc("GET /api/personal/reminders", s.personalListReminders)
	// Summaries（J-03 确定性摘要；J-05 在此口径上扩进度总结）
	mux.HandleFunc("GET /api/personal/summaries", s.personalListSummaries)
	mux.HandleFunc("GET /api/personal/summaries/{task_id}", s.personalGetSummary)
	// Token（J-06 扩至三条只读聚合：总览/每日/预算——全部转调 llm_usage 与
	// token_budgets 既有聚合，与 /api/tokens/usage 同口径，不另造数）
	mux.HandleFunc("GET /api/personal/token/summary", s.personalTokenSummary)
	mux.HandleFunc("GET /api/personal/token/daily", s.personalTokenDaily)
	mux.HandleFunc("GET /api/personal/token/budget", s.personalTokenBudget)
}

// personalProjectStats 是项目列表/详情的聚合位（进行中任务数 / 阻塞数 / 闲置天数）。
type personalProjectStats struct {
	RunningTasks int64  `json:"running_tasks"`
	BlockedTasks int64  `json:"blocked_tasks"`
	IdleDays     int64  `json:"idle_days"`
	LastActivity string `json:"last_activity,omitempty"` // RFC3339；无活动时为空
}

// personalTaskSummary 是项目详情里的关联任务摘要行。
type personalTaskSummary struct {
	TaskID     int64  `json:"task_id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	DelegState string `json:"delegation_state"`
	GoalsMet   int64  `json:"goals_met"`
	GoalsTotal int64  `json:"goals_total"`
	UpdatedAt  string `json:"updated_at"`
}

// personalProjectAgg 聚一个项目的委派/任务聚合（delegations 是事实记录，
// task 侧一律 JOIN 活任务；无活任务时计数为 0、闲置按项目自身 updated_at 兜底）。
// PERSONAL-RESIDUAL-ERR-1：读失败必须上抛，不能把 DB 抖动渲染成「0 运行中 / 0 阻塞」。
func personalProjectAgg(pg *db.DB, projectID int64, projUpdatedAt time.Time) (personalProjectStats, error) {
	var (
		running, blocked sql.NullInt64
		lastAct          sql.NullTime
	)
	err := pg.QueryRow(`
SELECT
  COUNT(*) FILTER (WHERE t.id IS NOT NULL AND t.status IN ('created','running','paused')),
  COUNT(*) FILTER (WHERE d.state='blocked'),
  MAX(t.updated_at)
FROM delegations d
LEFT JOIN tasks t ON t.id=d.task_id AND t.deleted_at IS NULL
WHERE d.project_id=$1`, projectID).Scan(&running, &blocked, &lastAct)
	if err != nil {
		return personalProjectStats{}, fmt.Errorf("统计项目 %d 委派聚合失败: %w", projectID, err)
	}
	stats := personalProjectStats{
		RunningTasks: running.Int64,
		BlockedTasks: blocked.Int64,
	}
	anchor := projUpdatedAt
	if lastAct.Valid {
		anchor = lastAct.Time
		stats.LastActivity = lastAct.Time.UTC().Format(time.RFC3339)
	}
	stats.IdleDays = int64(time.Since(anchor).Hours() / 24)
	if stats.IdleDays < 0 {
		stats.IdleDays = 0
	}
	return stats, nil
}

// personalProjectTaskSummaries 列项目关联的活任务摘要（详情页 + met 判定共用）。
func personalProjectTaskSummaries(pg *db.DB, projectID int64) ([]personalTaskSummary, error) {
	rows, err := pg.Query(`
SELECT t.id, t.name, t.status, d.state, t.updated_at,
  (SELECT COUNT(*) FROM exploration_nodes n WHERE n.exploration_id=t.exploration_id AND n.kind='goal'),
  (SELECT COUNT(*) FROM exploration_nodes n WHERE n.exploration_id=t.exploration_id AND n.kind='goal' AND n.state='met')
FROM delegations d
JOIN tasks t ON t.id=d.task_id AND t.deleted_at IS NULL
WHERE d.project_id=$1
ORDER BY t.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []personalTaskSummary{}
	for rows.Next() {
		var (
			s     personalTaskSummary
			updAt time.Time
		)
		if err := rows.Scan(&s.TaskID, &s.Name, &s.Status, &s.DelegState, &updAt, &s.GoalsTotal, &s.GoalsMet); err != nil {
			return nil, err
		}
		s.UpdatedAt = updAt.UTC().Format(time.RFC3339)
		out = append(out, s)
	}
	return out, rows.Err()
}

// objectiveMetEvidence 是 met 判定的结论（dry-run 与 PATCH 共用同一函数）。
type objectiveMetEvidence struct {
	Satisfied bool                  `json:"satisfied"`
	Reason    string                `json:"reason"`
	Tasks     []personalTaskSummary `json:"tasks"`
}

// evaluateObjectiveMet 是 met 的确定性判定（C-05 goal_met 闸门口径，见文件头）：
// 至少一条关联活任务的判定目标全部 met（goals_total>0 且 abandoned 也算未达成
// ——总数含 abandoned、达成只数 met，与 TaskGradeFacts 同谓词）。读失败按未
// 满足处理（fail-closed）。
func evaluateObjectiveMet(pg *db.DB, projectID int64) objectiveMetEvidence {
	tasks, err := personalProjectTaskSummaries(pg, projectID)
	if err != nil {
		log.Printf("[personal] 项目 %d met 判定读取失败: %v", projectID, err)
		return objectiveMetEvidence{Reason: "判定读取失败，按未满足处理（fail-closed）", Tasks: []personalTaskSummary{}}
	}
	for _, t := range tasks {
		if t.GoalsTotal > 0 && t.GoalsMet == t.GoalsTotal {
			return objectiveMetEvidence{Satisfied: true, Reason: "关联任务 " + strconv.FormatInt(t.TaskID, 10) + " 的判定目标全部达成", Tasks: tasks}
		}
	}
	if len(tasks) == 0 {
		return objectiveMetEvidence{Reason: "项目没有关联的活任务，无达成证据（零目标任务不构成达成）", Tasks: tasks}
	}
	return objectiveMetEvidence{Reason: "关联任务的判定目标未全部达成（goals_met < goals_total）", Tasks: tasks}
}

// --- handlers ---

// personalListProjects 处理 GET /api/personal/projects（列表 + 每项目聚合）。
func (s *Server) personalListProjects(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	projects, err := pg.ListPersonalProjects(strings.TrimSpace(r.URL.Query().Get("status")))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type projectRow struct {
		*db.PersonalProject
		ObjectivesMet   int64                `json:"objectives_met"`
		ObjectivesTotal int64                `json:"objectives_total"`
		Stats           personalProjectStats `json:"stats"`
	}
	rows := make([]projectRow, 0, len(projects))
	for _, p := range projects {
		stats, err := personalProjectAgg(pg, p.ID, p.UpdatedAt)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		row := projectRow{PersonalProject: p, Stats: stats}
		if err := pg.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE status='met') FROM objectives WHERE project_id=$1`, p.ID).
			Scan(&row.ObjectivesTotal, &row.ObjectivesMet); err != nil {
			writeErr(w, 500, "统计项目目标失败: "+err.Error())
			return
		}
		rows = append(rows, row)
	}
	writeJSON(w, 200, map[string]any{"projects": rows})
}

// personalGetProject 处理 GET /api/personal/projects/{id}（项目 + objectives + 关联任务摘要）。
func (s *Server) personalGetProject(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "project id 非法")
		return
	}
	p, err := pg.GetPersonalProject(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "项目不存在")
		return
	}
	objectives, err := pg.ListObjectives(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	tasks, err := personalProjectTaskSummaries(pg, id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	stats, err := personalProjectAgg(pg, id, p.UpdatedAt)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"project":    p,
		"objectives": objectives,
		"tasks":      tasks,
		"stats":      stats,
	})
}

// personalCreateProject 处理 POST /api/personal/projects（仅渗透测试项目：name 必填）。
func (s *Server) personalCreateProject(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		CompanyID   *int64 `json:"company_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, 400, "项目名必填")
		return
	}
	id, err := pg.CreatePersonalProject(req.Name, strings.TrimSpace(req.Description), req.CompanyID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

// personalUpdateProject 处理 PATCH /api/personal/projects/{id}（改名/改状态；非法状态 400）。
func (s *Server) personalUpdateProject(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "project id 非法")
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		Status      *string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	p, err := pg.GetPersonalProject(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "项目不存在")
		return
	}
	if req.Name != nil || req.Description != nil {
		name, desc := p.Name, p.Description
		if req.Name != nil {
			name = strings.TrimSpace(*req.Name)
			if name == "" {
				writeErr(w, 400, "项目名不可为空")
				return
			}
		}
		if req.Description != nil {
			desc = strings.TrimSpace(*req.Description)
		}
		if err := pg.SetPersonalProjectDetail(id, name, desc); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if req.Status != nil && *req.Status != p.Status {
		switch *req.Status {
		case "active", "paused", "completed", "archived":
		default:
			writeErr(w, 400, "非法项目状态: "+*req.Status)
			return
		}
		if err := pg.SetPersonalProjectStatus(id, *req.Status); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalListObjectives 处理 GET /api/personal/objectives（?project_id=&status=&task_id=）。
func (s *Server) personalListObjectives(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	var (
		objectives []*db.PersonalObjective
		err        error
	)
	if rawTask := strings.TrimSpace(q.Get("task_id")); rawTask != "" {
		// 任务详情页联动面：任务 → 委派 → 项目 → 目标（db.ListObjectivesByTask）。
		taskID, e := strconv.ParseInt(rawTask, 10, 64)
		if e != nil || taskID <= 0 {
			writeErr(w, 400, "task_id 非法")
			return
		}
		objectives, err = pg.ListObjectivesByTask(taskID)
	} else if rawProj := strings.TrimSpace(q.Get("project_id")); rawProj != "" {
		projID, e := strconv.ParseInt(rawProj, 10, 64)
		if e != nil || projID <= 0 {
			writeErr(w, 400, "project_id 非法")
			return
		}
		objectives, err = pg.ListObjectives(projID)
	} else {
		writeErr(w, 400, "project_id 或 task_id 必填（目标挂在项目下，不做全表扫）")
		return
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if want := strings.TrimSpace(q.Get("status")); want != "" {
		filtered := objectives[:0]
		for _, o := range objectives {
			if o.Status == want {
				filtered = append(filtered, o)
			}
		}
		objectives = filtered
	}
	writeJSON(w, 200, map[string]any{"objectives": objectives})
}

// personalCreateObjective 处理 POST /api/personal/objectives（criterion 必填——
// C-05 口径：没有可验证判定标准的目标不给建）。
func (s *Server) personalCreateObjective(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		ProjectID int64  `json:"project_id"`
		Title     string `json:"title"`
		Criterion string `json:"criterion"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Criterion = strings.TrimSpace(req.Criterion)
	if req.ProjectID <= 0 {
		writeErr(w, 400, "project_id 必填")
		return
	}
	if req.Title == "" {
		writeErr(w, 400, "目标标题必填")
		return
	}
	if req.Criterion == "" {
		writeErr(w, 400, "criterion 必填（目标必须有可验证的判定标准）")
		return
	}
	if p, err := pg.GetPersonalProject(req.ProjectID); err != nil {
		writeErr(w, 500, err.Error())
		return
	} else if p == nil {
		writeErr(w, 404, "项目不存在")
		return
	}
	id, err := pg.CreateObjective(req.ProjectID, req.Title, req.Criterion)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

// personalUpdateObjective 处理 PATCH /api/personal/objectives/{id}（人工状态流转；
// 标 met 必须过确定性判定，未满足 409 拒绝并给出原因）。
func (s *Server) personalUpdateObjective(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "objective id 非法")
		return
	}
	var req struct {
		Title     *string `json:"title"`
		Criterion *string `json:"criterion"`
		Status    *string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	obj, err := pg.GetObjective(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if obj == nil {
		writeErr(w, 404, "目标不存在")
		return
	}
	if req.Title != nil || req.Criterion != nil {
		title, crit := obj.Title, obj.Criterion
		if req.Title != nil {
			title = strings.TrimSpace(*req.Title)
			if title == "" {
				writeErr(w, 400, "目标标题不可为空")
				return
			}
		}
		if req.Criterion != nil {
			crit = strings.TrimSpace(*req.Criterion)
			if crit == "" {
				writeErr(w, 400, "criterion 不可清空（目标必须有可验证的判定标准）")
				return
			}
		}
		if err := pg.SetObjectiveDetail(id, title, crit); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	if req.Status != nil && *req.Status != obj.Status {
		switch *req.Status {
		case "open", "unmet", "abandoned": // 人工保守方向，直接放行
		case "met":
			// 判定标准文本必须先在（没有标准就不存在「满足」），证据链过闸门。
			crit := obj.Criterion
			if req.Criterion != nil {
				crit = strings.TrimSpace(*req.Criterion)
			}
			if crit == "" {
				writeErr(w, 409, "criterion 为空，不满足 met 判定前提（先补判定标准）")
				return
			}
			ev := evaluateObjectiveMet(pg, obj.ProjectID)
			if !ev.Satisfied {
				writeErr(w, 409, "met 判定未通过: "+ev.Reason)
				return
			}
			ids := make([]int64, 0, len(ev.Tasks))
			for _, t := range ev.Tasks {
				if t.GoalsTotal > 0 && t.GoalsMet == t.GoalsTotal {
					ids = append(ids, t.TaskID)
				}
			}
			if _, err := pg.AppendAuditEvent(db.AuditEvent{
				Actor:    "owner",
				ToolName: "personal_objective",
				Action:   "objective_met",
				Reason:   ev.Reason,
				Source:   "personal",
				Payload: mustJSONValue(map[string]any{
					"objective_id": id, "project_id": obj.ProjectID, "evidence_tasks": ids,
				}),
			}); err != nil {
				log.Printf("[personal] objective %d met 审计落链失败: %v", id, err)
			}
		default:
			writeErr(w, 400, "非法目标状态: "+*req.Status)
			return
		}
		if err := pg.SetObjectiveStatus(id, *req.Status); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalEvaluateObjective 处理 POST /api/personal/objectives/{id}/evaluate
// （met 判定 dry-run：前端标 met 前先调它校验，不满足即提示、不写库）。
func (s *Server) personalEvaluateObjective(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "objective id 非法")
		return
	}
	obj, err := pg.GetObjective(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if obj == nil {
		writeErr(w, 404, "目标不存在")
		return
	}
	if strings.TrimSpace(obj.Criterion) == "" {
		writeJSON(w, 200, map[string]any{"satisfied": false, "reason": "criterion 为空，不满足 met 判定前提", "tasks": []personalTaskSummary{}})
		return
	}
	writeJSON(w, 200, evaluateObjectiveMet(pg, obj.ProjectID))
}

// ── J-03（0.15.221）：Profile / Preferences / DELETE project ─────────────────

// personalProfileKey 是 Owner 档案在 settings 表里的键（单用户系统：档案是
// 一份 JSON，不走用户表）。
const personalProfileKey = "personal_profile"

// personalPrefSchema 是 PA-DUET-1 Owner 设定面的只读元数据：白名单键/枚举说明、
// 四级生效来源规则、档案与凭据纪律。只做 GET 展示，不放宽任何写入校验。
func personalPrefSchema() map[string]any {
	return map[string]any{
		"keys":   personalPrefCatalog,
		"scopes": personalScopeCatalog,
		"notes_policy": "profile.notes 仅作 Owner 档案存档，绝不进入 planner 系统提示词或 ownerContextBlock；" +
			"偏好只接受白名单键且值须为枚举/短值，凭据形状值一律拒绝并落审计链（HTTP 400）；" +
			"每日 Brief 开关与签到间隔统一由 /api/personal/controls 的 settings 管理，" +
			"常驻规则仅管通知/晨报频率，不做自动放行或永久免审",
	}
}

// personalGetProfile 处理 GET /api/personal/profile（settings 里的档案 JSON；
// 未设置返回 initialized=false 的默认壳，不报错）。附带白名单枚举元数据只读展示。
func (s *Server) personalGetProfile(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	raw, ok, err := pg.GetSetting(personalProfileKey)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !ok || strings.TrimSpace(raw) == "" {
		writeJSON(w, 200, map[string]any{
			"initialized": false, "display_name": "", "notes": "",
			"pref_schema": personalPrefSchema(),
		})
		return
	}
	var profile map[string]any
	if err := json.Unmarshal([]byte(raw), &profile); err != nil {
		writeErr(w, 500, "档案 JSON 损坏: "+err.Error())
		return
	}
	profile["initialized"] = true
	profile["pref_schema"] = personalPrefSchema()
	writeJSON(w, 200, profile)
}

// personalPutProfile 处理 PUT /api/personal/profile（display_name/notes 文本字段；
// 凭据形状值一律拒绝——档案不是凭据存储，与偏好同一口径）。
func (s *Server) personalPutProfile(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
		Notes       string `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.Notes = strings.TrimSpace(req.Notes)
	if len(req.DisplayName) > 200 || len(req.Notes) > 2000 {
		writeErr(w, 400, "字段超长（display_name≤200 / notes≤2000）")
		return
	}
	for key, val := range map[string]string{"display_name": req.DisplayName, "notes": req.Notes} {
		if hit := credentialHit(val); hit != "" {
			err := fmt.Errorf("档案字段 %s 命中凭据特征（%s），拒绝写入", key, hit)
			msg := err.Error()
			if _, aerr := appendSecurityAudit(pg, db.AuditEvent{
				Actor: "owner", ToolName: "personal_profile", Action: "credential_rejected",
				Reason: err.Error(), Source: "personal",
				Payload: mustJSONValue(map[string]any{"field": key}),
			}); aerr != nil {
				msg += "（安全审计写入失败，audit_recorded=false）"
			}
			writeErr(w, 400, msg)
			return
		}
	}
	blob, err := json.Marshal(map[string]any{"display_name": req.DisplayName, "notes": req.Notes})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := pg.SetSetting(personalProfileKey, string(blob)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalListPreferences 处理 GET /api/personal/preferences（全量偏好行 +
// 白名单枚举元数据 + 四级生效来源只读展示）。
func (s *Server) personalListPreferences(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	prefs, err := pg.ListAllPreferences()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	sources, err := personalEffectivePrefSources(pg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"preferences":       prefs,
		"pref_schema":       personalPrefSchema(),
		"effective_sources": sources,
	})
}

// personalPutPreference 处理 PUT /api/personal/preferences（单键写，走
// PersonalMemory.SetPreference：白名单 + 凭据拦截 + scope_ref 纪律全在那一层）。
func (s *Server) personalPutPreference(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Scope     string `json:"scope"`
		ScopeRef  int64  `json:"scope_ref"`
		PrefKey   string `json:"pref_key"`
		PrefValue string `json:"pref_value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	mem := NewPersonalMemory(pg)
	if err := mem.SetPreference(MemoryScope(req.Scope), req.ScopeRef, req.PrefKey, req.PrefValue); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalDeleteProject 处理 DELETE /api/personal/projects/{id}（objectives 级联删、
// delegations.project_id 置空——委派是事实记录，不随项目蒸发）。
func (s *Server) personalDeleteProject(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "project id 非法")
		return
	}
	if err := pg.DeletePersonalProject(id); err != nil {
		if strings.Contains(err.Error(), "不存在") {
			writeErr(w, 404, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalGetObjective 处理 GET /api/personal/objectives/{id}。
func (s *Server) personalGetObjective(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "objective id 非法")
		return
	}
	obj, err := pg.GetObjective(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if obj == nil {
		writeErr(w, 404, "目标不存在")
		return
	}
	writeJSON(w, 200, obj)
}

// ── J-03：委派生命周期 ───────────────────────────────────────────────────────

// delegationTaskBrief 是委派关联任务的只读快照（列表/详情共用）。
type delegationTaskBrief struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// delegationTaskBrief 读委派任务的活行快照（任务删除后零值 + ok=false）。
func delegationTaskSnapshot(pg *db.DB, taskID int64) (delegationTaskBrief, bool, error) {
	var b delegationTaskBrief
	if taskID <= 0 {
		return b, false, nil
	}
	err := pg.QueryRow(`SELECT id, COALESCE(name,''), status FROM tasks WHERE id=$1 AND deleted_at IS NULL`,
		taskID).Scan(&b.ID, &b.Name, &b.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil // 任务已删：详情留空任务，不报错
	}
	if err != nil {
		return b, false, err
	}
	return b, true, nil
}

// personalDelegationRow 是委派列表/详情的输出行。
type personalDelegationRow struct {
	*db.Delegation
	Task        delegationTaskBrief `json:"task"`
	BlockReason string              `json:"block_reason,omitempty"`
}

// personalListDelegations 处理 GET /api/personal/delegations?project_id=&state=。
func (s *Server) personalListDelegations(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	projID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("project_id")), 10, 64)
	list, err := pg.ListDelegations(projID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	state := strings.TrimSpace(q.Get("state"))
	rows := make([]personalDelegationRow, 0, len(list))
	for _, g := range list {
		if state != "" && g.State != state {
			continue
		}
		row := personalDelegationRow{Delegation: g}
		if g.TaskID != nil {
			b, ok, err := delegationTaskSnapshot(pg, *g.TaskID)
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			if ok {
				row.Task = b
			}
		}
		rows = append(rows, row)
	}
	writeJSON(w, 200, map[string]any{"delegations": rows})
}

// personalCreateDelegation 处理 POST /api/personal/delegations。
// 校验链：项目存在 → 任务存在 → 同任务无存活委派（一对一）→ 扩范围审批门
// （项目锚了 company 而任务 scope 里有锚外公司 = 扩大范围；无审批通过记录
// （delegation_scope_approved 审计行）时不建委派，403）。
func (s *Server) personalCreateDelegation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		ProjectID int64           `json:"project_id"`
		TaskID    int64           `json:"task_id"`
		Payload   json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if req.ProjectID <= 0 || req.TaskID <= 0 {
		writeErr(w, 400, "project_id 与 task_id 必填")
		return
	}
	proj, err := pg.GetPersonalProject(req.ProjectID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if proj == nil {
		writeErr(w, 404, "项目不存在")
		return
	}
	if !delegationTaskExists(pg, req.TaskID) {
		writeErr(w, 404, "任务不存在或已删除")
		return
	}
	// 一任务一存活委派（failed/reported 之后的重新委派是新事实，允许）。
	delegations, err := listAllDelegations(pg)
	if err != nil {
		writeErr(w, 500, "读取委派列表失败（唯一性检查未通过，已中止创建）："+err.Error())
		return
	}
	for _, g := range delegations {
		if g.TaskID != nil && *g.TaskID == req.TaskID && g.State != "failed" && g.State != "reported" {
			writeErr(w, 409, fmt.Sprintf("任务已有存活委派（id=%d state=%s）——先了结再重新委派", g.ID, g.State))
			return
		}
	}
	// 扩范围审批门：项目锚了公司而任务的公司 scope 超出锚 = 扩大范围。
	if proj.CompanyID != nil {
		expanded, extras, err := delegationScopeExpanded(pg, req.TaskID, *proj.CompanyID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if expanded {
			// 审批记录读面：audit_events.payload 是 TEXT（审计链字节级可复算纪律，
			// 不能 JSONB 落库），查询侧显式 cast。读失败按「无审批记录」处理
			//（fail-closed——卡面验收口径：无审批通过记录时不建委派）。
			var approved int
			err := pg.QueryRow(`SELECT count(*) FROM audit_events
				WHERE action='delegation_scope_approved' AND source='personal'
				AND (payload::jsonb)->>'project_id'=$1 AND (payload::jsonb)->>'task_id'=$2`,
				strconv.FormatInt(req.ProjectID, 10), strconv.FormatInt(req.TaskID, 10)).Scan(&approved)
			if err != nil || approved == 0 {
				writeErr(w, 403, fmt.Sprintf("委派扩大了项目授权范围（锚外公司: %v）——先经审批记录（POST /api/personal/delegations/approve-scope）再建委派", extras))
				return
			}
		}
	}
	id, err := pg.CreateDelegation(&req.ProjectID, &req.TaskID, req.Payload)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if _, err := pg.RecordPersonalEvent("delegation_created", &req.ProjectID, &req.TaskID,
		mustJSONValue(map[string]any{"delegation_id": id})); err != nil {
		log.Printf("[personal] 委派创建事件落库失败: %v", err)
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

// listAllDelegationsFiltered 列委派（projID≤0 = 全部项目）。
// PERSONAL-RESIDUAL-ERR-1：读失败必须上抛——展示位不得伪装成空列表，
// 「一任务一存活委派」唯一性检查更不能因读失败 fail-open 建出重复委派。
func listAllDelegationsFiltered(pg *db.DB, projID int64) ([]*db.Delegation, error) {
	return pg.ListDelegations(projID)
}

// listAllDelegations 是 ListDelegations(0) 的语义化别名（全部项目）。
func listAllDelegations(pg *db.DB) ([]*db.Delegation, error) {
	return listAllDelegationsFiltered(pg, 0)
}

// delegationScopeExpanded 报告任务的公司 scope 是否超出项目锚（锚外公司列表）。
// 任务没绑任何公司 = 无法比较 = 不算扩大（任务自身的授权面在任务创建路径把关）。
func delegationScopeExpanded(pg *db.DB, taskID, anchorCompany int64) (bool, []int64, error) {
	rows, err := pg.Query(`SELECT DISTINCT company_id FROM task_scope WHERE task_id=$1 AND kind='company'`, taskID)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	extras := []int64{}
	for rows.Next() {
		var cid int64
		if err := rows.Scan(&cid); err != nil {
			return false, nil, err
		}
		if cid != anchorCompany {
			extras = append(extras, cid)
		}
	}
	return len(extras) > 0, extras, rows.Err()
}

// personalApproveDelegationScope 处理 POST /api/personal/delegations/approve-scope
// （扩范围审批记录面：人工确认一次「任务 scope 超出项目锚」的事实，落审计链；
// POST delegations 的审批门读的就是这条记录——无记录不放行）。
func (s *Server) personalApproveDelegationScope(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		ProjectID int64  `json:"project_id"`
		TaskID    int64  `json:"task_id"`
		Reason    string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if req.ProjectID <= 0 || req.TaskID <= 0 {
		writeErr(w, 400, "project_id 与 task_id 必填")
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeErr(w, 400, "reason 必填（扩范围审批必须可追溯）")
		return
	}
	proj, err := pg.GetPersonalProject(req.ProjectID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if proj == nil {
		writeErr(w, 404, "项目不存在")
		return
	}
	if !delegationTaskExists(pg, req.TaskID) {
		writeErr(w, 404, "任务不存在或已删除")
		return
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "owner",
		ToolName: "personal_delegation",
		Action:   "delegation_scope_approved",
		Reason:   strings.TrimSpace(req.Reason),
		Source:   "personal",
		Payload: mustJSONValue(map[string]any{
			"project_id": strconv.FormatInt(req.ProjectID, 10),
			"task_id":    strconv.FormatInt(req.TaskID, 10),
		}),
	}); err != nil {
		writeErr(w, 500, "审批记录落链失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalGetDelegation 处理 GET /api/personal/delegations/{id}：先做 engine 镜像
// （确定性读时同步），再聚合四路监控——engine 状态 / finding 进展 / 复测结论 / 事件。
func (s *Server) personalGetDelegation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "delegation id 非法")
		return
	}
	g, err := pg.GetDelegation(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if g == nil {
		writeErr(w, 404, "委派不存在")
		return
	}
	SyncDelegationFromTask(pg, g)
	if g2, err := pg.GetDelegation(id); err == nil && g2 != nil {
		g = g2 // 镜像后取新行
	}
	row := personalDelegationRow{Delegation: g}
	if g.TaskID != nil {
		b, ok, err := delegationTaskSnapshot(pg, *g.TaskID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if ok {
			row.Task = b
		}
	}
	out := map[string]any{"delegation": row}
	if g.TaskID != nil {
		taskID := *g.TaskID
		// ② finding 进展。
		type findingRow struct {
			ID       int64  `json:"id"`
			Summary  string `json:"summary"`
			Severity string `json:"severity"`
			Status   string `json:"status"`
		}
		frows := []findingRow{}
		findingFacts := []DelegationFindingFact{}
		// 展示列表截前 20 条；推荐投影消费全部发现事实（避免 LIMIT 20 漏判未确认发现）。
		fk, err := pg.Query(`SELECT id, COALESCE(summary,''), COALESCE(severity,''), COALESCE(status,'')
			FROM findings WHERE task_id=$1 ORDER BY id DESC LIMIT 500`, taskID)
		if err != nil {
			writeErr(w, 500, "读取委派发现列表失败: "+err.Error())
			return
		}
		for fk.Next() {
			var f findingRow
			if err := fk.Scan(&f.ID, &f.Summary, &f.Severity, &f.Status); err != nil {
				fk.Close()
				writeErr(w, 500, "扫描委派发现失败: "+err.Error())
				return
			}
			if len(frows) < 20 {
				frows = append(frows, f)
			}
			findingFacts = append(findingFacts, DelegationFindingFact{ID: f.ID, Status: f.Status})
		}
		if err := fk.Err(); err != nil {
			fk.Close()
			writeErr(w, 500, "遍历委派发现失败: "+err.Error())
			return
		}
		fk.Close()
		out["findings"] = frows
		// ③ 复测结论（reproduced 三态口径，verified 门的同一数据源）。
		type retestRow struct {
			ID         int64   `json:"id"`
			FindingID  int64   `json:"finding_id"`
			Status     string  `json:"status"`
			Verdict    string  `json:"verdict"`
			Summary    string  `json:"summary"`
			Reproduced *bool   `json:"reproduced"`
			FinishedAt *string `json:"finished_at"`
		}
		rrows := []retestRow{}
		retestFacts := []DelegationRetestFact{}
		// 同理：展示截前 20 条，复测证据事实覆盖全部记录。
		rk, err := pg.Query(`SELECT fr.id, fr.finding_id, fr.status, COALESCE(fr.verdict,''), COALESCE(fr.summary,''),
			fr.reproduced, fr.finished_at
			FROM finding_retests fr JOIN findings f ON f.id=fr.finding_id
			WHERE f.task_id=$1 ORDER BY fr.id DESC LIMIT 500`, taskID)
		if err != nil {
			writeErr(w, 500, "读取委派复测列表失败: "+err.Error())
			return
		}
		for rk.Next() {
			var t retestRow
			var fin sql.NullTime
			if err := rk.Scan(&t.ID, &t.FindingID, &t.Status, &t.Verdict, &t.Summary, &t.Reproduced, &fin); err != nil {
				rk.Close()
				writeErr(w, 500, "扫描委派复测失败: "+err.Error())
				return
			}
			if fin.Valid {
				s := fin.Time.UTC().Format(time.RFC3339)
				t.FinishedAt = &s
			}
			if len(rrows) < 20 {
				rrows = append(rrows, t)
			}
			retestFacts = append(retestFacts, DelegationRetestFact{
				ID: t.ID, FindingID: t.FindingID, Reproduced: t.Reproduced != nil && *t.Reproduced,
			})
		}
		if err := rk.Err(); err != nil {
			rk.Close()
			writeErr(w, 500, "遍历委派复测失败: "+err.Error())
			return
		}
		rk.Close()
		out["retests"] = rrows
		// ④ 事件流（委派时间线同源，含未处理位）。
		events, err := pg.ListPersonalEvents(db.PersonalEventQuery{TaskID: taskID, Limit: 100})
		if err != nil {
			writeErr(w, 500, "读取委派事件流失败: "+err.Error())
			return
		}
		out["events"] = events
		// PA-DUET-4：只读确定性推荐投影与证据 ID 数组（状态机 TransitionDelegation 零改动）。
		evFacts := make([]DelegationEventFact, 0, len(events))
		for _, ev := range events {
			evFacts = append(evFacts, DelegationEventFact{ID: ev.ID, Type: ev.EventType, Handled: ev.Handled})
		}
		rec := RecommendDelegation(g, time.Now(), findingFacts, retestFacts, evFacts)
		out["recommendation"] = rec
		out["evidence_ids"] = rec.EvidenceIDs
	} else {
		rec := RecommendDelegation(g, time.Now(), nil, nil, nil)
		out["recommendation"] = rec
		out["evidence_ids"] = rec.EvidenceIDs
	}
	writeJSON(w, 200, out)
}

// personalPatchDelegation 处理 PATCH /api/personal/delegations/{id}
// （{state, reason} → TransitionDelegation——迁移表外 400 且库中状态不变）。
func (s *Server) personalPatchDelegation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "delegation id 非法")
		return
	}
	var req struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if err := TransitionDelegation(pg, id, strings.TrimSpace(req.State), strings.TrimSpace(req.Reason)); err != nil {
		if strings.Contains(err.Error(), "不存在") {
			writeErr(w, 404, err.Error())
			return
		}
		if DelegationStateValid(strings.TrimSpace(req.State)) {
			// 状态合法但迁移被拒（不在迁移表/证据门未过）→ 409 语义。
			writeErr(w, 409, err.Error())
			return
		}
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// delegationTransitionAllowed 在触碰 engine 之前先按确定性迁移表校验干预是否合法，
// 避免 409/非法迁移路径已经StopTask / pause / resume 产生任务状态副作用。
func delegationTransitionAllowed(from, to string) bool {
	for _, nxt := range delegationTransitions[from] {
		if nxt == to {
			return true
		}
	}
	return false
}

// auditDelegationActionRejected 记录干预被前置校验拒绝的事实（与 TransitionDelegation
// 的拒绝审计同口径，便于排障时区分「没动过 engine」与「engine 已动但迁移失败」）。
func auditDelegationActionRejected(pg *db.DB, id int64, action, from, to, reason string) error {
	_, err := appendSecurityAudit(pg, db.AuditEvent{
		Actor:    "owner",
		ToolName: "personal_delegation",
		Action:   "delegation_transition_rejected",
		Reason:   reason,
		Source:   "personal",
		Payload: mustJSONValue(map[string]any{
			"delegation_id": id, "action": action, "from": from, "to": to, "engine_touched": false,
		}),
	})
	return err
}

// delegationEngineAction 是 pause/resume/cancel 三个干预端点的公共骨架：
// 找到委派 → 先按迁移表前置校验终态/迁移合法性（拒绝时零 engine 副作用 + 落审计）
// → engine 控制走现有通道（applyTaskControl / StopTask，不另造取消/暂停逻辑）
// → 委派状态按迁移表走确定性一步；若并发迁移使落库失败则尽力回滚 engine 控制。
func (s *Server) delegationEngineAction(w http.ResponseWriter, r *http.Request, action string) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "delegation id 非法")
		return
	}
	g, err := pg.GetDelegation(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if g == nil {
		writeErr(w, 404, "委派不存在")
		return
	}
	var target, reason string
	switch action {
	case "pause":
		target, reason = "blocked", "人工暂停（engine 暂停通道）"
	case "resume":
		target, reason = "running", "人工恢复（engine 恢复通道）"
	case "cancel":
		target, reason = "failed", "人工取消"
	default:
		writeErr(w, 400, "unknown action")
		return
	}
	// 前置门：终态/非法迁移一律在 engine 动作之前拒绝，不产生任何任务状态副作用。
	if !delegationTransitionAllowed(g.State, target) {
		msg := fmt.Sprintf("非法状态迁移 %s -> %s（迁移表外一律拒绝）", g.State, target)
		if g.State == "failed" || g.State == "reported" {
			msg = "终态委派不可干预（" + action + "）"
		}
		if aerr := auditDelegationActionRejected(pg, id, action, g.State, target, msg); aerr != nil {
			msg += "（安全审计写入失败，audit_recorded=false）"
		}
		writeErr(w, 409, msg)
		return
	}
	if g.TaskID == nil {
		writeErr(w, 409, "委派没有关联任务，无 engine 动作可做")
		return
	}
	t, live := s.m.Task(strconv.FormatInt(*g.TaskID, 10))
	if action != "cancel" && !live {
		writeErr(w, 409, "任务不在运行缓存（未启动或已收尾），无需"+map[string]string{"pause": "暂停", "resume": "恢复"}[action])
		return
	}
	// 只有前置校验通过才触达 engine；取消走现有 StopTask 通道。
	engineDone := false
	compensate := func() {
		if !engineDone || action == "cancel" || t == nil {
			return
		}
		undo := map[string]string{"pause": "resume", "resume": "pause"}[action]
		if _, uerr := s.applyTaskControl(t, undo); uerr != nil {
			log.Printf("[personal] 委派 %d %s 迁移失败后 engine 补偿 %s 失败: %v", id, action, undo, uerr)
		}
	}
	switch action {
	case "pause", "resume":
		if _, err := s.applyTaskControl(t, action); err != nil {
			writeErr(w, 409, err.Error())
			return
		}
		engineDone = true
	case "cancel":
		if live && s.engine != nil {
			s.engine.StopTask(t.ID)
		}
	}
	if err := TransitionDelegation(pg, id, target, reason); err != nil {
		compensate()
		writeErr(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "action": action})
}

func (s *Server) personalPauseDelegation(w http.ResponseWriter, r *http.Request) {
	s.delegationEngineAction(w, r, "pause")
}

func (s *Server) personalResumeDelegation(w http.ResponseWriter, r *http.Request) {
	s.delegationEngineAction(w, r, "resume")
}

func (s *Server) personalCancelDelegation(w http.ResponseWriter, r *http.Request) {
	s.delegationEngineAction(w, r, "cancel")
}

// personalFlagDelegation 处理 POST /api/personal/delegations/{id}/flag（标记异常：
// 任意非终态 → failed，原因必填）。
func (s *Server) personalFlagDelegation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "delegation id 非法")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeErr(w, 400, "标记异常原因必填")
		return
	}
	if err := TransitionDelegation(pg, id, "failed", strings.TrimSpace(req.Reason)); err != nil {
		if strings.Contains(err.Error(), "不存在") {
			writeErr(w, 404, err.Error())
			return
		}
		writeErr(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalDelegationTimeline 处理 GET /api/personal/delegations/{id}/timeline
// （创建 → 迁移事件 → 当前状态，全确定性事实）。
func (s *Server) personalDelegationTimeline(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "delegation id 非法")
		return
	}
	g, err := pg.GetDelegation(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if g == nil {
		writeErr(w, 404, "委派不存在")
		return
	}
	rows, err := DelegationTimeline(pg, g)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"timeline": rows})
}

// ── J-03：事件 / 提醒 / 摘要 / Token ────────────────────────────────────────

// personalListEvents 处理 GET /api/personal/events?project_id=&task_id=&unhandled=。
func (s *Server) personalListEvents(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	query := db.PersonalEventQuery{
		ProjectID:     parseQueryInt(q.Get("project_id")),
		TaskID:        parseQueryInt(q.Get("task_id")),
		UnhandledOnly: q.Get("unhandled") == "1" || q.Get("unhandled") == "true",
	}
	events, err := pg.ListPersonalEvents(query)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"events": events})
}

// parseQueryInt 是 query int 的宽容解析（空/非法 = 0 = 不过滤）。
func parseQueryInt(raw string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return n
}

// personalAckEvent 处理 POST /api/personal/events/{id}/ack（未处理 → handled；
// 不存在 404）。
func (s *Server) personalAckEvent(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "event id 非法")
		return
	}
	var exists int
	if err := pg.QueryRow(`SELECT 1 FROM events WHERE id=$1`, id).Scan(&exists); err != nil {
		writeErr(w, 404, "事件不存在")
		return
	}
	if err := pg.MarkEventHandled(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// personalListReminders 处理 GET /api/personal/reminders：未处理事件的提醒视图
// （确定性派生，J-04 在此之上加主动推送通道；不搞常驻 LLM 轮询）。
func (s *Server) personalListReminders(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	events, err := pg.ListPersonalEvents(db.PersonalEventQuery{UnhandledOnly: true, Limit: 100})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type reminder struct {
		EventID   int64           `json:"event_id"`
		EventType string          `json:"event_type"`
		ProjectID *int64          `json:"project_id"`
		TaskID    *int64          `json:"task_id"`
		Payload   json.RawMessage `json:"payload"`
		Age       string          `json:"age"`
	}
	out := make([]reminder, 0, len(events))
	for _, e := range events {
		out = append(out, reminder{
			EventID: e.ID, EventType: e.EventType, ProjectID: e.ProjectID, TaskID: e.TaskID,
			Payload: e.Payload,
			Age:     time.Since(e.CreatedAt).Truncate(time.Second).String(),
		})
	}
	writeJSON(w, 200, map[string]any{"reminders": out})
}

// personalTaskSummaryRow 是进度摘要的一行（J-05 在此口径上扩总结面）。
type personalTaskSummaryRow struct {
	TaskID      int64   `json:"task_id"`
	TaskName    string  `json:"task_name"`
	TaskStatus  string  `json:"task_status"`
	GoalsMet    int64   `json:"goals_met"`
	GoalsTotal  int64   `json:"goals_total"`
	Findings    int64   `json:"findings"`
	Confirmed   int64   `json:"confirmed"`
	RetestsPass int64   `json:"retests_pass"`
	DelegState  *string `json:"delegation_state,omitempty"`
}

// personalSummaryRow 按 taskID 聚一行确定性摘要（goals/findings/复测同源同谓词）。
// PERSONAL-SUMMARY-ERR-1：三条计数 SQL 的失败必须上抛，不能把「库坏了」伪装成
// 0 目标 / 0 发现 / 0 复测；仅任务行不存在返回 (row, false, nil)。
func personalSummaryRow(pg *db.DB, taskID int64) (personalTaskSummaryRow, bool, error) {
	row := personalTaskSummaryRow{TaskID: taskID}
	err := pg.QueryRow(`SELECT COALESCE(name,''), status FROM tasks WHERE id=$1 AND deleted_at IS NULL`,
		taskID).Scan(&row.TaskName, &row.TaskStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	if err := pg.QueryRow(`
SELECT COUNT(*) FILTER (WHERE n.kind='goal'),
       COUNT(*) FILTER (WHERE n.kind='goal' AND n.state='met')
FROM tasks t JOIN exploration_nodes n ON n.exploration_id=t.exploration_id
WHERE t.id=$1`, taskID).Scan(&row.GoalsTotal, &row.GoalsMet); err != nil {
		return row, true, fmt.Errorf("统计任务目标失败: %w", err)
	}
	if err := pg.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE status='confirmed')
	FROM findings WHERE task_id=$1`, taskID).Scan(&row.Findings, &row.Confirmed); err != nil {
		return row, true, fmt.Errorf("统计任务发现失败: %w", err)
	}
	if err := pg.QueryRow(`SELECT COUNT(*) FROM finding_retests fr JOIN findings f ON f.id=fr.finding_id
	WHERE f.task_id=$1 AND fr.reproduced IS TRUE`, taskID).Scan(&row.RetestsPass); err != nil {
		return row, true, fmt.Errorf("统计任务复测失败: %w", err)
	}
	return row, true, nil
}

// personalListSummaries 处理 GET /api/personal/summaries?project_id=（按项目委派链
// 出每任务摘要；不带 project_id 时出全部存活委派的任务）。
func (s *Server) personalListSummaries(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	projID := parseQueryInt(r.URL.Query().Get("project_id"))
	rows := []personalTaskSummaryRow{}
	seen := map[int64]bool{}
	delegations, err := listAllDelegationsFiltered(pg, projID)
	if err != nil {
		writeErr(w, 500, "读取委派列表失败: "+err.Error())
		return
	}
	for _, g := range delegations {
		if g.TaskID == nil || seen[*g.TaskID] {
			continue
		}
		seen[*g.TaskID] = true
		row, ok, err := personalSummaryRow(pg, *g.TaskID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if ok {
			st := g.State
			row.DelegState = &st
			rows = append(rows, row)
		}
	}
	writeJSON(w, 200, map[string]any{"summaries": rows})
}

// personalGetSummary 处理 GET /api/personal/summaries/{task_id}。
func (s *Server) personalGetSummary(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID, ok := pathInt(r, "task_id")
	if !ok || taskID <= 0 {
		writeErr(w, 400, "task id 非法")
		return
	}
	row, ok, err := personalSummaryRow(pg, taskID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !ok {
		writeErr(w, 404, "任务不存在或已删除")
		return
	}
	writeJSON(w, 200, row)
}

// personalTokenSummary 处理 GET /api/personal/token/summary：J-03 时是转调
// UsageByProfile/UsageDaily 的两键读面；J-06（0.15.224）扩成 Token Intelligence
// 总览——总量（input+output，缓存含在 input 不重加，TotalTokensForTask 同口径）、
// 总成本（llm_profile_prices 单价×token，无单价按 0 计不猜价，priceOf 同口径）、
// 缓存命中率（cache_read/(cache_read+input)——分母 input 已含 cache_read，故该
// 比值 ≤1，口径在页面注明）、按模型/角色（lane=worker）/任务 Top-N 归因。既有
// by_profile/daily 两键保留（J-03 消费面不破坏）。全程只读聚合，不写库。
func (s *Server) personalTokenSummary(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	byProfile, err := pg.UsageByProfile()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	daily, err := pg.UsageDaily(30)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	byModel, err := pg.UsageByModelTop(10)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	byTask, err := pg.UsageByTaskTop(10)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	lanes, pricesMissing, err := pg.UsageLanesByWindow(0)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 总量/命中率/成本从 by_profile 汇总（与 UsageByProfile 同源，含归档合并的
	// 全史口径）；成本按 profile 单价配（缺价 profile 按 0 计）。
	var totalTokens, cacheRead, cacheWrite, input, output int64
	totalCost := 0.0
	prices, perr := pg.ProfilePrices()
	if perr != nil {
		writeErr(w, 500, "读取模型单价失败（不降级为 0 成本）: "+perr.Error())
		return
	}
	priceByName := map[string]db.ProfilePrice{}
	for _, p := range prices {
		priceByName[p.ProfileName] = p
	}
	missing := map[string]bool{}
	for _, p := range byProfile {
		totalTokens += int64(p.InputTokens) + int64(p.OutputTokens)
		input += int64(p.InputTokens)
		output += int64(p.OutputTokens)
		cacheRead += int64(p.CacheReadTokens)
		cacheWrite += int64(p.CacheWriteTokens)
		if price, ok := priceByName[p.ProfileName]; ok {
			totalCost += db.ComputeCost(int64(p.InputTokens), int64(p.OutputTokens),
				int64(p.CacheReadTokens), int64(p.CacheWriteTokens), price)
		} else if p.InputTokens+p.OutputTokens > 0 {
			missing[p.ProfileName] = true
		}
	}
	cacheHit := 0.0
	if input > 0 {
		cacheHit = float64(cacheRead) / float64(input)
	}
	missingList := make([]string, 0, len(missing))
	for m := range missing {
		missingList = append(missingList, m)
	}
	for _, m := range pricesMissing {
		missingList = append(missingList, m)
	}
	// 缓存分层（卡面口径）：prompt 层 = llm_usage cache_read/write（落地）；知识层
	// = knowledge_cache hit_count（G-04 落地）；schema 指纹层无落地表 → 前端显示
	// 「未启用」。
	kc, kerr := pg.KnowledgeCacheTotals()
	if kerr != nil {
		kc = db.KnowledgeCacheTotals{} // 统计读失败按零值呈现（展示位不是边界）
	}
	writeJSON(w, 200, map[string]any{
		"by_profile": byProfile, "daily": daily, // J-03 既有键
		"total": map[string]any{
			"tokens": totalTokens, "input": input, "output": output,
			"cache_read": cacheRead, "cache_write": cacheWrite,
			"cost": totalCost, "currency": "CNY",
			"cache_hit_rate": cacheHit, "prices_missing": missingList,
		},
		"top_by_model": byModel, "top_by_task": byTask, "by_role": lanes,
		"knowledge_cache": kc,
	})
}

// personalTokenDaily 处理 GET /api/personal/token/daily?days=30：近 N 天每日用量
// （UsageDaily 行是 (profile,day) 粒度，前端按日归并）+ 判官五项累计与日序列
// （JudgeUsageStats，worker='judge' 同源）。days 上限 365（UsageDaily 同界）。
func (s *Server) personalTokenDaily(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			days = n
		}
	}
	if days > 365 {
		days = 365
	}
	daily, err := pg.UsageDaily(days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	judge, err := pg.JudgeUsageStats(days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"days": days, "daily": daily, "judge": judge})
}

// personalTokenBudget 处理 GET /api/personal/token/budget：G-06 预算面直读——
// 各预算行（task/global × per_task/daily）按具体 taskID 归因评估用量与占比
// （TokenRatio/CostRatio，与 db.EvaluateTokenBudget 同口径），页面按占比上色
// （≥80% 黄、≥100% 红，只提示不停任务——停任务是 H-05 的职责）。全局行不把
// TaskID="" 喂给归因层，而是按实际有用量的具体任务取最紧水位。预算未配行返回
// 空表（不是错误）；单行评估读库失败上抛 500（与 personalBudgetPaused fail-closed 一致）。
func (s *Server) personalTokenBudget(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	budgets, err := pg.TokenBudgets()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type budgetRow struct {
		ID           int64    `json:"id"`
		Scope        string   `json:"scope"`
		TaskID       string   `json:"task_id"`
		TaskLabel    string   `json:"task_label"`
		Period       string   `json:"period"`
		TokenLimit   *int64   `json:"token_limit"`
		CostLimitCNY *float64 `json:"cost_limit_cny"`
		TokensUsed   int64    `json:"tokens_used"`
		CostUsedCNY  float64  `json:"cost_used_cny"`
		TokenRatio   float64  `json:"token_ratio"`
		CostRatio    float64  `json:"cost_ratio"`
		Level        string   `json:"level"`
	}
	rows := []budgetRow{}
	for _, b := range budgets {
		// 任务行按自身 TaskID 归因；全局行（TaskID=""）按有实际用量的具体任务
		// 归因取最紧水位，不得把 "" 喂给 attributionRows（恒 0 用量/ok）。
		u, err := evaluatePersonalBudgetRow(pg, b)
		if err != nil {
			// C6-P2-4：与 personalBudgetPaused 的 fail-closed 一致，DB 评估失败
			// 不得静默抹掉预算行并伪装成 200「没有该预算」，直接上抛 500。
			writeErr(w, 500, "评估预算行失败: "+err.Error())
			return
		}
		if u == nil {
			continue // 正常 (nil,nil) 无预算行语义不变
		}
		row := budgetRow{
			ID: b.ID, Scope: b.Scope, TaskID: b.TaskID, Period: b.Period,
			TokenLimit: b.TokenLimit, CostLimitCNY: b.CostLimitCNY,
			TokensUsed: u.TokensUsed, CostUsedCNY: u.CostUsedCNY,
			TokenRatio: u.TokenRatio, CostRatio: u.CostRatio, Level: u.Level,
		}
		if b.Scope == db.BudgetScopeTask {
			var name string
			if id, perr := strconv.ParseInt(b.TaskID, 10, 64); perr == nil {
				if err := pg.QueryRow(`SELECT COALESCE(NULLIF(name,''), '任务 '||id::text)
FROM tasks WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&name); err == nil {
					row.TaskLabel = name
				}
			}
		}
		if row.TaskLabel == "" {
			row.TaskLabel = row.TaskID
		}
		rows = append(rows, row)
	}
	writeJSON(w, 200, map[string]any{"budgets": rows})
}

// --- PA-DUET-2 / PA-DUET-6 主动工作控制与每日 Brief ---

// registerPersonalControlsRoutes 注册主动工作暂停开关、检视与每日 Brief 路由
// （3 条）+ PA-DUET-3 例行巡检 CRUD/启停（5 条）+ PA-DUET-8 PS 只读校验（1 条）
// = 共 9 条，requireAuth 之内；server/server.go 既有接线无需改动。
func (s *Server) registerPersonalControlsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/personal/controls", s.personalGetControls)
	mux.HandleFunc("PUT /api/personal/controls", s.personalPutControls)
	mux.HandleFunc("GET /api/personal/brief", s.personalGetBrief)
	// PA-DUET-3：5 条 CRUD/启停端点（恢复走 PATCH {enabled:true}）。
	mux.HandleFunc("GET /api/personal/routines", s.personalListRoutines)
	mux.HandleFunc("POST /api/personal/routines", s.personalCreateRoutine)
	mux.HandleFunc("PATCH /api/personal/routines/{id}", s.personalUpdateRoutine)
	mux.HandleFunc("POST /api/personal/routines/{id}/pause", s.personalPauseRoutine)
	mux.HandleFunc("DELETE /api/personal/routines/{id}", s.personalDeleteRoutine)
	// PA-DUET-8：只读编译校验，不写库、不喂 planner/worker、不调 LLM。
	mux.HandleFunc("POST /api/personal/ps/validate", s.personalValidatePS)
}

// personalControlsView 是控制面的只读呈现（预算联动状态只提示，不停任务）。
type personalControlsView struct {
	ProactivePaused      bool   `json:"proactive_paused"`
	BriefEnabled         bool   `json:"brief_enabled"`
	CheckinIntervalHours int64  `json:"checkin_interval_hours"`
	BudgetPaused         bool   `json:"budget_paused"`
	PriorityPolicy       string `json:"priority_policy"`
}

// personalControlsSnapshot 读取全部控制位与预算联动状态；任一读失败上抛 500。
func personalControlsSnapshot(pg *db.DB) (personalControlsView, error) {
	view := personalControlsView{}
	var err error
	if view.ProactivePaused, err = personalSettingBool(pg, settingProactivePaused, false); err != nil {
		return view, fmt.Errorf("读取主动暂停位失败: %w", err)
	}
	if view.BriefEnabled, err = personalSettingBool(pg, settingBriefEnabled, true); err != nil {
		return view, fmt.Errorf("读取每日 Brief 开关失败: %w", err)
	}
	if view.CheckinIntervalHours, err = settingCheckinHoursOr(pg); err != nil {
		return view, fmt.Errorf("读取 check-in 间隔失败: %w", err)
	}
	if view.BudgetPaused, err = personalBudgetPaused(pg); err != nil {
		return view, fmt.Errorf("读取预算联动状态失败: %w", err)
	}
	if view.PriorityPolicy, err = briefPolicy(pg); err != nil {
		return view, err
	}
	return view, nil
}

// personalGetControls 处理 GET /api/personal/controls。
func (s *Server) personalGetControls(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	view, err := personalControlsSnapshot(pg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, view)
}

// personalPutControls 处理 PUT /api/personal/controls：仅接受三个白名单控制字段，
// 原子写 settings + 落审计链。非法字段/值 400，写库或审计失败 500；审计失败时
// 补偿回滚已写 settings，补偿亦失败则明确 fail-visible（不静默半套状态）。
func (s *Server) personalPutControls(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		ProactivePaused      *bool  `json:"proactive_paused"`
		BriefEnabled         *bool  `json:"brief_enabled"`
		CheckinIntervalHours *int64 `json:"checkin_interval_hours"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if req.CheckinIntervalHours != nil && !settingCheckinHoursAllowed(*req.CheckinIntervalHours) {
		writeErr(w, 400, "checkin_interval_hours 仅支持 2/4/8/12/24")
		return
	}
	items := []db.SettingKV{}
	changed := map[string]any{}
	if req.ProactivePaused != nil {
		items = append(items, db.SettingKV{Key: settingProactivePaused, Value: strconv.FormatBool(*req.ProactivePaused)})
		changed[settingProactivePaused] = *req.ProactivePaused
	}
	if req.BriefEnabled != nil {
		items = append(items, db.SettingKV{Key: settingBriefEnabled, Value: strconv.FormatBool(*req.BriefEnabled)})
		changed[settingBriefEnabled] = *req.BriefEnabled
	}
	if req.CheckinIntervalHours != nil {
		items = append(items, db.SettingKV{Key: settingCheckinIntervalHours, Value: strconv.FormatInt(*req.CheckinIntervalHours, 10)})
		changed[settingCheckinIntervalHours] = *req.CheckinIntervalHours
	}
	if len(items) > 0 {
		// 先留存写前值，供审计失败时补偿回滚（settings 与 audit_events 无共事务接口）。
		type priorSetting struct {
			key string
			val string
			had bool
		}
		prior := make([]priorSetting, 0, len(items))
		for _, it := range items {
			old, had, err := pg.GetSetting(it.Key)
			if err != nil {
				writeErr(w, 500, "读取控制位写前值失败: "+err.Error())
				return
			}
			prior = append(prior, priorSetting{key: it.Key, val: old, had: had})
		}
		if err := pg.SetSettingsTx(items); err != nil {
			writeErr(w, 500, "控制位写入失败: "+err.Error())
			return
		}
		if _, err := pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "owner",
			ToolName: "personal_controls",
			Action:   "controls_updated",
			Source:   "personal",
			Payload:  mustJSONValue(map[string]any{"changed": changed}),
		}); err != nil {
			restore := []db.SettingKV{}
			absent := []string{}
			for _, p := range prior {
				if p.had {
					restore = append(restore, db.SettingKV{Key: p.key, Value: p.val})
				} else {
					absent = append(absent, p.key)
				}
			}
			var rbErr error
			if err2 := pg.SetSettingsTx(restore); err2 != nil {
				rbErr = err2
			}
			for _, key := range absent {
				if _, err2 := pg.Exec(`DELETE FROM settings WHERE key=$1`, key); err2 != nil && rbErr == nil {
					rbErr = err2
				}
			}
			if rbErr != nil {
				writeErr(w, 500, "控制变更审计落链失败且补偿回滚失败，控制位可能已变更（fail-visible，需人工核查）: "+
					err.Error()+"; "+rbErr.Error())
			} else {
				writeErr(w, 500, "控制变更审计落链失败，已补偿回滚控制位: "+err.Error())
			}
			return
		}
	}
	view, err := personalControlsSnapshot(pg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "controls": view})
}

// personalGetBrief 处理 GET /api/personal/brief：先读 brief_enabled 开关（与
// controls / 调度器同口径），关闭时不构建任何内容，返回空 Brief + enabled:false；
// 开启时纯确定性 BuildDailyBrief，SQL 失败上抛 500，不伪 0 空 Brief。
func (s *Server) personalGetBrief(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	enabled, err := personalSettingBool(pg, settingBriefEnabled, true)
	if err != nil {
		writeErr(w, 500, "读取每日 Brief 开关失败: "+err.Error())
		return
	}
	if !enabled {
		writeJSON(w, 200, map[string]any{
			"enabled": false,
			"brief": &DailyBrief{
				GeneratedAt: time.Now().UTC().Format(time.RFC3339),
				Sections: DailyBriefSections{
					NeedsDecision:       []DailyBriefItem{},
					Waitable:            []DailyBriefItem{},
					DraftsPendingReview: []DailyBriefItem{},
				},
				Items:  []DailyBriefItem{},
				Counts: map[string]int{},
			},
		})
		return
	}
	brief, err := BuildDailyBrief(pg, time.Now())
	if err != nil {
		writeErr(w, 500, "每日 Brief 构建失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"enabled": true, "brief": brief})
}

// ── PA-DUET-3：Routines CRUD / 启停（5 条，并入 registerPersonalControlsRoutes）──

// personalRoutineWriteErr 统一把「不存在」映射为 404，其余为 500。
func personalRoutineWriteErr(w http.ResponseWriter, prefix string, err error) {
	if strings.Contains(err.Error(), "不存在") {
		writeErr(w, 404, err.Error())
		return
	}
	writeErr(w, 500, prefix+err.Error())
}

// personalListRoutines 处理 GET /api/personal/routines（只读展示 + 冻结动作枚举元数据）。
func (s *Server) personalListRoutines(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	routines, err := pg.ListPersonalRoutines()
	if err != nil {
		writeErr(w, 500, "例行巡检列表读取失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"routines": routines,
		"actions":  personalRoutineActionOrder,
		"policy":   "仅产 events 与待审草稿；绝不自动创建或启动渗透任务、绝不直写任务状态；同 (routine, window) 幂等",
	})
}

// personalRoutineCredentialReject 对名称做凭据拦截并落审计（不放宽既有凭据纪律）。
// 返回 (是否拒绝, 审计写入错误)：审计失败时调用方须在响应明示 audit_recorded=false。
func personalRoutineCredentialReject(pg *db.DB, name string) (bool, error) {
	if hit := credentialHit(name); hit != "" {
		_, aerr := appendSecurityAudit(pg, db.AuditEvent{
			Actor: "owner", ToolName: "personal_routine", Action: "credential_rejected",
			Reason: "例行巡检名称命中凭据特征（" + hit + "），拒绝写入", Source: "personal",
			Payload: mustJSONValue(map[string]any{"field": "name"}),
		})
		return true, aerr
	}
	return false, nil
}

// personalCreateRoutine 处理 POST /api/personal/routines。
func (s *Server) personalCreateRoutine(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name          string `json:"name"`
		Action        string `json:"action"`
		IntervalHours int64  `json:"interval_hours"`
		Enabled       *bool  `json:"enabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len([]rune(req.Name)) > 120 {
		writeErr(w, 400, "name 必填且不超过 120 字")
		return
	}
	if !PersonalRoutineActionValid(req.Action) {
		writeErr(w, 400, "非法巡检动作: "+req.Action)
		return
	}
	if req.IntervalHours < 1 || req.IntervalHours > 168 {
		writeErr(w, 400, "interval_hours 须在 1..168 之间")
		return
	}
	if rejected, aerr := personalRoutineCredentialReject(pg, req.Name); rejected {
		msg := "例行巡检名称命中凭据特征，拒绝写入"
		if aerr != nil {
			msg += "（安全审计写入失败，audit_recorded=false）"
		}
		writeErr(w, 400, msg)
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	ro, err := pg.CreatePersonalRoutine(req.Name, req.Action, req.IntervalHours, enabled)
	if err != nil {
		personalRoutineWriteErr(w, "例行巡检创建失败: ", err)
		return
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor: "owner", ToolName: "personal_routine", Action: "routine_created",
		Reason: "人工创建例行巡检（仅待审草稿，不自动执行）", Source: "personal",
		Payload: mustJSONValue(map[string]any{"routine_id": ro.ID, "action": req.Action}),
	}); err != nil {
		log.Printf("[personal] 巡检 %d 创建审计落链失败: %v", ro.ID, err)
	}
	writeJSON(w, 200, map[string]any{"id": ro.ID, "routine": ro})
}

// personalUpdateRoutine 处理 PATCH /api/personal/routines/{id}（含 enabled 启停）。
func (s *Server) personalUpdateRoutine(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "routine id 非法")
		return
	}
	old, err := pg.GetPersonalRoutine(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if old == nil {
		writeErr(w, 404, "例行巡检不存在")
		return
	}
	var req struct {
		Name          *string `json:"name"`
		Action        *string `json:"action"`
		IntervalHours *int64  `json:"interval_hours"`
		Enabled       *bool   `json:"enabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	name, action, interval := old.Name, old.Action, old.IntervalHours
	changed := map[string]any{}
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
		if name == "" || len([]rune(name)) > 120 {
			writeErr(w, 400, "name 不可为空且不超过 120 字")
			return
		}
		if rejected, aerr := personalRoutineCredentialReject(pg, name); rejected {
			msg := "例行巡检名称命中凭据特征，拒绝写入"
			if aerr != nil {
				msg += "（安全审计写入失败，audit_recorded=false）"
			}
			writeErr(w, 400, msg)
			return
		}
		if name != old.Name {
			changed["name"] = true
		}
	}
	if req.Action != nil {
		if !PersonalRoutineActionValid(*req.Action) {
			writeErr(w, 400, "非法巡检动作: "+*req.Action)
			return
		}
		action = *req.Action
		if action != old.Action {
			changed["action"] = action
		}
	}
	if req.IntervalHours != nil {
		if *req.IntervalHours < 1 || *req.IntervalHours > 168 {
			writeErr(w, 400, "interval_hours 须在 1..168 之间")
			return
		}
		interval = *req.IntervalHours
		if interval != old.IntervalHours {
			changed["interval_hours"] = interval
		}
	}
	if len(changed) > 0 {
		if err := pg.SetPersonalRoutineConfig(id, name, action, interval); err != nil {
			personalRoutineWriteErr(w, "例行巡检更新失败: ", err)
			return
		}
	}
	if req.Enabled != nil && *req.Enabled != old.Enabled {
		if err := pg.SetPersonalRoutineEnabled(id, *req.Enabled); err != nil {
			personalRoutineWriteErr(w, "例行巡检启停失败: ", err)
			return
		}
		changed["enabled"] = *req.Enabled
	}
	if len(changed) > 0 {
		if _, err := pg.AppendAuditEvent(db.AuditEvent{
			Actor: "owner", ToolName: "personal_routine", Action: "routine_updated",
			Reason: "人工调整例行巡检配置或启停", Source: "personal",
			Payload: mustJSONValue(map[string]any{"routine_id": id, "changed": changed}),
		}); err != nil {
			log.Printf("[personal] 巡检 %d 更新审计落链失败: %v", id, err)
		}
	}
	ro, err := pg.GetPersonalRoutine(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "routine": ro})
}

// personalPauseRoutine 处理 POST /api/personal/routines/{id}/pause（即时生效）。
func (s *Server) personalPauseRoutine(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "routine id 非法")
		return
	}
	if err := pg.SetPersonalRoutineEnabled(id, false); err != nil {
		personalRoutineWriteErr(w, "例行巡检暂停失败: ", err)
		return
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor: "owner", ToolName: "personal_routine", Action: "routine_paused",
		Reason: "人工暂停例行巡检（即时生效）", Source: "personal",
		Payload: mustJSONValue(map[string]any{"routine_id": id}),
	}); err != nil {
		log.Printf("[personal] 巡检 %d 暂停审计落链失败: %v", id, err)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "enabled": false})
}

// personalDeleteRoutine 处理 DELETE /api/personal/routines/{id}（即时生效，run 行级联删）。
func (s *Server) personalDeleteRoutine(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "routine id 非法")
		return
	}
	if err := pg.DeletePersonalRoutine(id); err != nil {
		personalRoutineWriteErr(w, "例行巡检删除失败: ", err)
		return
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor: "owner", ToolName: "personal_routine", Action: "routine_deleted",
		Reason: "人工删除例行巡检（即时生效）", Source: "personal",
		Payload: mustJSONValue(map[string]any{"routine_id": id}),
	}); err != nil {
		log.Printf("[personal] 巡检 %d 删除审计落链失败: %v", id, err)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ── PA-DUET-8：PS 只读编译校验（并入 registerPersonalControlsRoutes）────────────

// personalValidatePS 处理 POST /api/personal/ps/validate：纯函数 AdaptPersonalPS，
// 零 DB 访问、零落库、零 LLM；确认写入仍逐条走既有白名单 + 审计端点。
func (s *Server) personalValidatePS(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if len([]rune(req.Text)) > 4000 {
		writeErr(w, 400, "PS 文本超长（上限 4000 字）")
		return
	}
	writeJSON(w, 200, AdaptPersonalPS(req.Text))
}
