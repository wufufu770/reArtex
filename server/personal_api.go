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
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// registerPersonalRoutes 注册 Personal Agent 项目/目标路由（requireAuth 之内）。
func (s *Server) registerPersonalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/personal/projects", s.personalListProjects)
	mux.HandleFunc("POST /api/personal/projects", s.personalCreateProject)
	mux.HandleFunc("GET /api/personal/projects/{id}", s.personalGetProject)
	mux.HandleFunc("PATCH /api/personal/projects/{id}", s.personalUpdateProject)
	mux.HandleFunc("GET /api/personal/objectives", s.personalListObjectives)
	mux.HandleFunc("POST /api/personal/objectives", s.personalCreateObjective)
	mux.HandleFunc("PATCH /api/personal/objectives/{id}", s.personalUpdateObjective)
	mux.HandleFunc("POST /api/personal/objectives/{id}/evaluate", s.personalEvaluateObjective)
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
func personalProjectAgg(pg *db.DB, projectID int64, projUpdatedAt time.Time) personalProjectStats {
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
		// 读失败按零活动处理（聚合是展示位不是边界），但要留痕。
		log.Printf("[personal] 项目 %d 聚合读取失败: %v", projectID, err)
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
	return stats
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
		row := projectRow{PersonalProject: p, Stats: personalProjectAgg(pg, p.ID, p.UpdatedAt)}
		_ = pg.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE status='met') FROM objectives WHERE project_id=$1`, p.ID).
			Scan(&row.ObjectivesTotal, &row.ObjectivesMet)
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
	writeJSON(w, 200, map[string]any{
		"project":    p,
		"objectives": objectives,
		"tasks":      tasks,
		"stats":      personalProjectAgg(pg, id, p.UpdatedAt),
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
