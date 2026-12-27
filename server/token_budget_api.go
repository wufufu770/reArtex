package server

// G-06 Token 预算——管理接口（operator 专用配置面）。
//
// 铁律：预算写路径**只挂这里**，绝不注册为 agent 工具（卡面验收第 2 条：
// grep 工具注册无写预算工具）。读路径供 J-06 Token Intelligence 页与 G-08
// 优化顾问消费。度量层只告警不拦截（拦截归 H-05）。
//
// 路由注册在 server.go 的 LLM 度量路由区（与 /api/llm/records/* 同款直书）。

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// pgListTokenBudgets GET /api/llm/budgets —— 列全部预算配置。
func (s *Server) pgListTokenBudgets(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	budgets, err := pg.TokenBudgets()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"budgets": budgets})
}

// pgSetTokenBudget POST /api/llm/budgets —— upsert 一条预算（任务级或全局默认）。
func (s *Server) pgSetTokenBudget(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var body struct {
		Scope        string   `json:"scope"`
		TaskID       string   `json:"task_id"`
		Period       string   `json:"period"`
		TokenLimit   *int64   `json:"token_limit"`
		CostLimitCNY *float64 `json:"cost_limit_cny"`
		WarnRatio    float64  `json:"warn_ratio"`
		CreatedBy    string   `json:"created_by"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, 400, "请求体非法: "+err.Error())
		return
	}
	if body.WarnRatio == 0 {
		body.WarnRatio = 0.8 // 缺省告警线（与 H-05 的 80% 同值）
	}
	b := db.TokenBudget{
		Scope: strings.TrimSpace(body.Scope), TaskID: strings.TrimSpace(body.TaskID),
		Period: strings.TrimSpace(body.Period), TokenLimit: body.TokenLimit,
		CostLimitCNY: body.CostLimitCNY, WarnRatio: body.WarnRatio,
		CreatedBy: strings.TrimSpace(body.CreatedBy),
	}
	if err := pg.SetTokenBudget(b); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// pgDeleteTokenBudget DELETE /api/llm/budgets?scope=task&task=7&period=per_task
func (s *Server) pgDeleteTokenBudget(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	taskID := strings.TrimSpace(r.URL.Query().Get("task"))
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if scope == "" {
		writeErr(w, 400, "missing scope")
		return
	}
	if err := pg.DeleteTokenBudget(scope, taskID, period); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// pgTaskAttribution GET /api/llm/attribution?task=NN —— 一个任务的三维归因
// （通道×角色）+ 生效预算评估快照。G-08 顾问与 J-06 页共用此读口径；
// total_tokens 一并回带，供页面对齐 TotalTokensForTask 的复核锚。
func (s *Server) pgTaskAttribution(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID := strings.TrimSpace(r.URL.Query().Get("task"))
	if taskID == "" {
		writeErr(w, 400, "missing task")
		return
	}
	rows, err := pg.AttributionByTask(taskID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// METRICS-ERR-VIS-1：用量/预算评估失败必须记日志并暴露错误，不得吞成
	// 缺字段或 0 冒充真实值（C-P2-11）。
	total, err := pg.TotalTokensForTask(taskID)
	if err != nil {
		writeErr(w, 500, "任务 token 用量统计失败: "+logMetricError("pgTaskAttribution TotalTokensForTask", err).Error())
		return
	}
	usage, err := pg.EvaluateTokenBudget(taskID)
	if err != nil {
		writeErr(w, 500, "任务预算评估失败: "+logMetricError("pgTaskAttribution EvaluateTokenBudget", err).Error())
		return
	}
	resp := map[string]any{"attribution": rows, "total_tokens": total}
	if usage != nil {
		resp["budget"] = usage
	}
	writeJSON(w, 200, resp)
}
