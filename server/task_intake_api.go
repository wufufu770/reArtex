package server

// 会话任务入口的 HTTP 出口（把 server/task_intake.go 的 TaskIntake 接进生产）。
//
// 为什么是**显式入口**而不是从 chat 消息流自动识别任务请求：TaskIntake 的
// scope 门要求请求携带显式授权面（company_ids），「从自然语言里猜出授权范围」
// 正是该模块红线禁止的事（ErrScopeRequired = 停止并请求补充，不猜）。所以
// 生产接线只做一件事：把「用户已经明确给出目标 + 授权面」这个动作变成一个
// 宿主调用点。**不**新增任何 agent 工具——agent 仍无权为自己建任务
// （server/task_intake_test.go 的 TestTaskIntakeNotATool 钉住）。
//
// 与既有路径的关系（不造第二条建任务链）：
//   - 建任务/绑定/判定：全在 TaskIntake.EnsureTask 里，本文件只解析入参；
//   - 建后流程：走共享的 launchTask（与 POST /api/tasks、总控会话、spawn_task
//     同一条），不在这里复制 seed/分解/引擎启动；
//   - 播报：走共享的 say（与 spawn 绑回同款）。
//
// 如实登记：agent.ClassifierModel 在生产**没有实现**（只有测试里的 fake），
// 所以本入口用 NewTaskIntake(s, nil) —— 判定走规则回退面并落库
// （res.Fallback=true）。这不是漏接线，是当前分类器模型的真实状态：
// 接一个真模型属于独立改动，不在本入口里顺手发明。

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// taskIntakeFeaturesRequest 是 AUTO-04 特征面的 HTTP 形状（宿主解析结果，
// 不是模型填的）。
//
// 刻意**不**暴露两个字段：
//   - NewAssetsFound：运行时信号（执行中发现新资产），创建时点恒 false，
//     开放它等于让调用方伪造「执行中复评」的输入；
//   - UserDifficultyLock：锁定语义由宿主层 + db 层 manual 档处理
//     （AUTO-03 第 6 步），本入口不接难度锁定面，避免「传了却没真锁定」。
type taskIntakeFeaturesRequest struct {
	SinglePublicPage bool   `json:"single_public_page"`
	StandardWebAPI   bool   `json:"standard_web_api"`
	ComplexAuthRoles bool   `json:"complex_auth_roles"`
	MultiStageChain  bool   `json:"multi_stage_chain"`
	UserWantsQuick   bool   `json:"user_wants_quick"`
	UserWantsFull    bool   `json:"user_wants_full"`
	SerialWorkflows  bool   `json:"serial_workflows"`
	ParallelBranches int    `json:"parallel_branches"`
	UserDepthHint    string `json:"user_depth_hint"`
}

// taskIntakeRequest 是入口请求体。company_ids 缺失/空 ⇒ ErrScopeRequired
// （由 EnsureTask 判定，本文件不复制这条规则）。
type taskIntakeRequest struct {
	Description          string                    `json:"description"`
	Goal                 string                    `json:"goal"`
	CompanyIDs           []int64                   `json:"company_ids"`
	LLMProfileIDs        []int64                   `json:"llm_profile_ids"`
	TimeoutSeconds       int                       `json:"timeout_seconds"`
	PlanHeartbeatSeconds int                       `json:"plan_heartbeat_seconds"`
	Features             taskIntakeFeaturesRequest `json:"features"`
}

// sessionTaskIntake 处理 POST /api/sessions/{id}/task-intake：
// 用户显式要求「在本会话里起一个任务」并给出授权面时，宿主调 TaskIntake
// 建任务 + 绑回会话 + 自动判定落库，随后走共享的 launchTask 开工。
//
// 状态码：
//   - 201：新建并绑定成功，已开工（started=true）；
//   - 200：会话已有主绑定任务，直接复用（不重判、不重播报、不重启）；
//   - 400：goal 空 / LLM 配置 id 非法 / 侧问题会话 / scope 缺失
//     （ErrScopeRequired，一个任务都不建）；
//   - 404：会话不存在；500：其他失败。
func (s *Server) sessionTaskIntake(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	sessionID, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, http.StatusBadRequest, "会话 id 不合法")
		return
	}
	sess, err := pg.GetSession(sessionID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读会话失败: "+err.Error())
		return
	}
	if sess == nil {
		writeErr(w, http.StatusNotFound, "会话不存在")
		return
	}
	// 侧问题会话是「问一句就散」的临时面，不承载任务绑定与播报。
	if sess.Kind == db.SessionKindSideQuestion {
		writeErr(w, http.StatusBadRequest, "侧问题会话不能起任务：请在会话（chat/总控/任务大厅）里发起")
		return
	}
	var req taskIntakeRequest
	if !decodeSessionRequest(w, r, &req) {
		return
	}
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		writeErr(w, http.StatusBadRequest, "goal 不能为空")
		return
	}
	description := strings.TrimSpace(req.Description)
	if description == "" {
		description = firstLine(goal, 40)
	}
	if err := s.validateTaskProfileIDs(req.LLMProfileIDs); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	branches := req.Features.ParallelBranches
	if branches < 0 {
		branches = 0
	}

	res, err := NewTaskIntake(s, nil).EnsureTask(r.Context(), sessionID, UserTaskRequest{
		Description: description,
		Goal:        goal,
		CompanyIDs:  req.CompanyIDs,
		// 授权面来自持 JWT 的操作者显式请求 ⇒ 来源记 operator（db 层归一成
		// manual + "[operator]" 前缀），与 POST /api/tasks 同口径。
		ScopeSource:          "operator",
		ScopeReason:          "operator 会话任务入口显式授权范围",
		LLMProfileIDs:        req.LLMProfileIDs,
		TimeoutSeconds:       req.TimeoutSeconds,
		PlanHeartbeatSeconds: req.PlanHeartbeatSeconds,
		Features: agent.TaskAutoFeatures{
			SinglePublicPage: req.Features.SinglePublicPage,
			StandardWebAPI:   req.Features.StandardWebAPI,
			ComplexAuthRoles: req.Features.ComplexAuthRoles,
			MultiStageChain:  req.Features.MultiStageChain,
			UserWantsQuick:   req.Features.UserWantsQuick,
			UserWantsFull:    req.Features.UserWantsFull,
			SerialWorkflows:  req.Features.SerialWorkflows,
			ParallelBranches: branches,
			UserDepthHint:    strings.TrimSpace(req.Features.UserDepthHint),
		},
	})
	if err != nil {
		if errors.Is(err, ErrScopeRequired) {
			// scope 是唯一不可猜的前置：400 + 原文理由，且一个任务都没建。
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "任务入口失败: "+err.Error())
		return
	}

	taskID, _ := strconv.ParseInt(res.Task.ID, 10, 64)
	started := false
	warning := ""
	switch {
	case res.Reused:
		// 复用腿：不重判、不重播报、不重启（任务已在跑或已终态）。
	case !res.Bound:
		// 首个为准：会话已绑别的任务，新任务绑不上。任务已创建（模块契约
		// 不回滚），但**不开工**——不启动一个播报不到本会话的自主执行。
		warning = "任务已创建但未绑定到本会话（会话已绑定其他任务，首个为准）：未启动，请先解绑或到任务列表处理"
		log.Printf("[task-intake] session %d 已有主绑定任务，新任务 %d 未绑定且未启动", sessionID, taskID)
	default:
		s.say(sessionID, taskID, "", "", fmt.Sprintf(
			"【任务】#%d 已创建并绑定本会话。\n描述：%s\n目标：%s\n后续的规划、认领与执行进展会直接播报在这里。",
			taskID, description, goal))
		s.launchTask(res.Task, description+" "+goal, false)
		started = true
	}

	code := http.StatusCreated
	if res.Reused {
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{
		"task_id":  taskID,
		"task":     taskDTO(res.Task, s.resolvedTaskStatus(res.Task)),
		"reused":   res.Reused,
		"bound":    res.Bound,
		"decided":  res.Decided,
		"fallback": res.Fallback,
		"started":  started,
		"warning":  warning,
	})
}
