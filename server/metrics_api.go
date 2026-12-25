package server

// ---------- 运行度量 API（P0 评估基线）----------
//
// GET /api/metrics                 —— Prometheus 文本格式（0.14.0 批次一：调度面
//                                     过程计数器；抓取方用 token query 或 Bearer）
// GET /api/metrics/run?task_id=N   —— run 快照 JSON（tokens by lane / $ / judge 单列 /
//                                     blocked 数 / planner 扫描构成）
// GET /api/metrics/prices          —— 读单价表
// PUT /api/metrics/prices          —— 覆盖一个模型档的单价（经济配置，可运维编辑）
// GET /api/metrics/adjudicator     —— 模型判官五项按天（K-07，0.15.233：llm_usage
//                                     worker='adjudicator' 分账，零填充日序列）
//
// 前端暂无页面（F 线后续）；接口供脚本与 curl 使用，与 v3.1 §4「快照 JSON 齐全」对齐。

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func (s *Server) registerMetricsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/metrics", s.metricsPrometheus)
	mux.HandleFunc("GET /api/metrics/run", s.metricsRun)
	mux.HandleFunc("GET /api/metrics/prices", s.metricsPricesGet)
	mux.HandleFunc("PUT /api/metrics/prices", s.metricsPricesPut)
	mux.HandleFunc("GET /api/metrics/adjudicator", s.adjudicatorMetrics) // K-07：模型判官五项按天
}

// adjudicatorMetrics 处理 GET /api/metrics/adjudicator?days=30（K-07，0.15.233）：
// 模型判官（审批/裁决 lane，llm_usage worker='adjudicator'）五项按天累计——
// 调用次数/输入/输出/缓存读/缓存写，与普通 worker/planner 分账互不混淆。
// days 夹取 1..90（卡面钉死上界）；序列零填充（含 0 的天），逐日求和与窗口内
// 库内 SUM 一致（db.AdjudicatorDailyStats 窗口精确对齐保证）。
func (s *Server) adjudicatorMetrics(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	days := clampInt(queryInt(r, "days", 30), 1, 90)
	daily, err := pg.AdjudicatorDailyStats(days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	total := db.AdjudicatorDay{Day: "total"}
	for _, d := range daily {
		total.Calls += d.Calls
		total.InputTokens += d.InputTokens
		total.OutputTokens += d.OutputTokens
		total.CacheRead += d.CacheRead
		total.CacheWrite += d.CacheWrite
	}
	writeJSON(w, 200, map[string]any{"days": days, "total": total, "daily": daily})
}

// metricsPrometheus 输出调度面过程计数器（Prometheus 文本格式）。
func (s *Server) metricsPrometheus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	renderSchedMetrics(w)
	s.renderCredBreakerMetrics(w)
	renderProgressStallMetrics(w)
	renderAgentGateMetrics(w)
}

// renderCredBreakerMetrics 输出凭据熔断器的即时状态（A-13，0.15.83）：
// credbreaker_open{profile_id,host} 1 = 该凭据对该 host 处于断路窗口内。
// 标签值是数字 id 与小写 host（不含转义序列），按 Prometheus 文本格式直出。
func (s *Server) renderCredBreakerMetrics(w http.ResponseWriter) {
	if s.credBreaker == nil {
		return
	}
	open := 0
	for k, st := range s.credBreaker.Snapshot() {
		if !st.Open() {
			continue
		}
		if open == 0 {
			fmt.Fprint(w, "# HELP credbreaker_open Credential breaker windows currently open (2 consecutive 401/403 → 30min).\n# TYPE credbreaker_open gauge\n")
		}
		fmt.Fprintf(w, "credbreaker_open{profile_id=%d,host=%q} 1\n", k.ProfileID, k.Host)
		open++
	}
}

// renderAgentGateMetrics 输出三个 agent 侧闸门（loopguard / idlestop / finding
// 质量门）的进程内累计判定计数（OBS-1，0.18.65）。判定与计数写入仍在 agent 包
// 内，这里只渲染只读快照；重启归零。finding 门计数还包含存量评级检查经
// agent/grading.go 调 CheckFindingGate 的次数（如实计入，不只 report_finding
// 写回路径）。
func renderAgentGateMetrics(w http.ResponseWriter) {
	fmt.Fprint(w, "# HELP artex_agent_gate_decisions_total Agent-side gate decisions since process start by gate and action (loopguard, idlestop, finding quality gate). finding counts also include legacy grading checks via CheckFindingGate.\n# TYPE artex_agent_gate_decisions_total counter\n")
	for _, smp := range agent.GateMetricsSnapshot() {
		fmt.Fprintf(w, "artex_agent_gate_decisions_total{gate=%q,action=%q} %d\n", smp.Gate, smp.Action, smp.Value)
	}
}

func (s *Server) metricsRun(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID, err := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "task_id 必须为正整数")
		return
	}
	snap, err := pg.RunMetricsSnapshot(taskID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, snap)
}

func (s *Server) metricsPricesGet(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	prices, err := pg.ProfilePrices()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"prices": prices})
}

func (s *Server) metricsPricesPut(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		ProfileName  string  `json:"profile_name"`
		Currency     string  `json:"currency"`
		PerMInput    float64 `json:"per_m_input"`
		PerMOutput   float64 `json:"per_m_output"`
		PerMCacheRd  float64 `json:"per_m_cache_read"`
		PerMCacheWrt float64 `json:"per_m_cache_write"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.ProfileName == "" {
		writeErr(w, 400, "profile_name 必填")
		return
	}
	if req.PerMInput < 0 || req.PerMOutput < 0 || req.PerMCacheRd < 0 || req.PerMCacheWrt < 0 {
		writeErr(w, 400, "单价不能为负")
		return
	}
	if err := pg.SaveProfilePrice(db.ProfilePrice{
		ProfileName:    req.ProfileName,
		Currency:       req.Currency,
		PerMInput:      req.PerMInput,
		PerMOutput:     req.PerMOutput,
		PerMCacheRead:  req.PerMCacheRd,
		PerMCacheWrite: req.PerMCacheWrt,
	}); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
