package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/sodpolicy"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// judgeWorkerLane is the usage-ledger "worker" label for intercept fallback-judge
// calls, so judge spend can be queried apart from the worker/planner/main lanes.
const judgeWorkerLane = "judge"

// chatGuard returns a guard wired with the manager's interceptor, used for chat
// conversations. Called once per applyLLM so a new LLM config always gets a fresh guard.
func (s *Server) chatGuard() *guard.Guard {
	return guard.NewWithInterceptor(s.m.interceptor)
}

// wireInterceptReviewer installs the LLM fallback judge into the interceptor. The
// judge runs only on tool calls that matched no rule (see intercept.Judge). It
// resolves the configured judge profile (0 → active/default), builds a provider,
// runs a one-shot JSON classification with an explanation for every verdict.
func (s *Server) wireInterceptReviewer() {
	s.m.interceptor.SetReviewer(func(ctx context.Context, profileID int64, prompt string, input intercept.ReviewInput) (intercept.Decision, error) {
		if profileID == 0 {
			if p, err := s.m.pg.ActiveProfile(); err == nil && p != nil {
				profileID = p.ID
			}
		}
		if profileID == 0 {
			return intercept.Decision{}, fmt.Errorf("未配置可用的裁判模型")
		}
		prov, _, ok := s.providerForProfile(profileID)
		if !ok {
			return intercept.Decision{ProfileID: profileID}, fmt.Errorf("裁判模型 profile %d 不可用", profileID)
		}
		// Tag this call's usage as the "judge" lane so the config page can report
		// how much the fallback approval has spent, separate from model profiles.
		ctx = llmrec.WithWorker(ctx, judgeWorkerLane)
		text, err := reviewCompletion(ctx, prov, prompt, input)
		if err != nil {
			return intercept.Decision{ProfileID: profileID}, err
		}
		v := intercept.ParseVerdict(text)
		if v.Action == "" {
			return intercept.Decision{ProfileID: profileID}, fmt.Errorf("模型裁决格式无效，必须包含裁决、实际操作、成功后的后果和命中规则")
		}
		return intercept.Decision{Action: v.Action, Message: v.Reason, ProfileID: profileID}, nil
	})
}

func reviewCompletion(ctx context.Context, prov llm.Provider, prompt string, input intercept.ReviewInput) (string, error) {
	user, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return streamCollectText(ctx, prov, prompt, string(user))
}

// streamCollectText runs a single non-streaming-style completion (thinking off,
// low temperature, bounded output) and returns the concatenated text. The
// budget includes the explanation and complete closing JSON delimiters.
func streamCollectText(ctx context.Context, prov llm.Provider, system, user string) (string, error) {
	temp := 0.0
	req := llm.CompletionRequest{
		System:      []string{system},
		Messages:    []llm.Message{llm.UserText(user)},
		MaxTokens:   1024,
		Temperature: &temp,
		// 0.15.9：不硬编码 Thinking:"disabled"——同 cold_digest.compress，
		// 「必须 adaptive thinking」的模型（MiniMax-M3.1-Flash）直接 400 ⇒
		// 对抗复核裁判整条瘫。不带该字段走网关默认。
	}
	var sb strings.Builder
	for ev, err := range prov.Stream(ctx, req) {
		if err != nil {
			return "", err
		}
		if ev.Type == llm.SETextDelta {
			sb.WriteString(ev.Text)
		}
	}
	return sb.String(), nil
}

// --- intercept rule CRUD ---

func (s *Server) interceptListRules(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	rules, err := pg.ListInterceptRules()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rules == nil {
		rules = []db.InterceptRule{}
	}
	writeJSON(w, 200, map[string]any{"rules": rules})
}

func (s *Server) interceptCreateRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req interceptRuleReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateInterceptRuleReq(req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	normalizeAskTimeout(&req)
	rule, err := pg.CreateInterceptRule(req.Name, req.MatchTarget, req.MatchType, req.Pattern, req.Action, req.Message, req.Priority, req.Enabled, req.TimeoutEnabled, req.TimeoutSeconds, req.TimeoutAction, req.ToolScope)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, rule)
}

func (s *Server) interceptUpdateRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad rule id")
		return
	}
	var req interceptRuleReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateInterceptRuleReq(req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	normalizeAskTimeout(&req)
	rule, err := pg.UpdateInterceptRule(id, req.Name, req.MatchTarget, req.MatchType, req.Pattern, req.Action, req.Message, req.Priority, req.Enabled, req.TimeoutEnabled, req.TimeoutSeconds, req.TimeoutAction, req.ToolScope)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, rule)
}

func (s *Server) interceptDeleteRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad rule id")
		return
	}
	if err := pg.DeleteInterceptRule(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, map[string]any{"deleted": id})
}

func (s *Server) interceptToggleRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad rule id")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := pg.ToggleInterceptRule(id, req.Enabled); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, map[string]any{"ok": true, "enabled": req.Enabled})
}

// --- pending (ask) ---

// interceptListPending 列审批/拦截记录（方案 v3 缺陷 F1）：
//
//	?status 缺省或 pending → 只列待审批（旧行为，UI 徽标口径不变）；
//	?status=all            → 全部（含 allowed/denied/timeout 的 resolved 行）；
//	?status=allowed|denied|timeout → 按终态过滤。
//
// resolved 行此前在审批页完全不可见（黑洞）：ask 一旦被处理，UI 再也找不到
// 「刚才批了什么」——现在一行状态参数就能回放。
func (s *Server) interceptListPending(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", "pending":
		pending, err := pg.ListPendingIntercepts()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if pending == nil {
			pending = []db.InterceptPending{}
		}
		writeJSON(w, 200, map[string]any{"pending": pending})
	case "all", "allowed", "denied", "timeout":
		q := status
		if q == "all" {
			q = ""
		}
		rows, err := pg.ListInterceptsByStatus(q, 200)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"pending": rows, "total": len(rows)})
	default:
		writeErr(w, 400, "status 只支持 all|pending|allowed|denied|timeout")
	}
}

func (s *Server) interceptGetOne(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad pending id")
		return
	}
	p, err := pg.GetInterceptPending(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) interceptListTaskItems(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID := r.PathValue("taskID")
	if taskID == "" {
		writeErr(w, 400, "bad task id")
		return
	}
	q := r.URL.Query()
	filter, err := interceptFilterParams(q)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if q.Get("page") == "" && q.Get("size") == "" && filter == (db.InterceptApprovalFilter{}) {
		items, err := pg.ListTaskIntercepts(taskID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if items == nil {
			items = []db.InterceptApprovalRow{}
		}
		writeJSON(w, 200, map[string]any{"items": items, "total": len(items)})
		return
	}
	page, size := interceptPageParams(q)
	items, total, err := pg.ListTaskInterceptsPage(taskID, page, size, filter)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if items == nil {
		items = []db.InterceptApprovalRow{}
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "page_size": size})
}

func (s *Server) interceptHistory(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	filter, err := interceptFilterParams(q)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if q.Get("page") == "" && q.Get("size") == "" && filter == (db.InterceptApprovalFilter{}) {
		items, err := pg.ListAllIntercepts(200)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if items == nil {
			items = []db.InterceptApprovalRow{}
		}
		writeJSON(w, 200, map[string]any{"items": items, "total": len(items)})
		return
	}
	page, size := interceptPageParams(q)
	items, total, err := pg.ListAllInterceptsPage(page, size, filter)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if items == nil {
		items = []db.InterceptApprovalRow{}
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "page_size": size})
}

func interceptFilterParams(q url.Values) (db.InterceptApprovalFilter, error) {
	filter := db.InterceptApprovalFilter{Status: q.Get("status"), DecisionSource: q.Get("decision_source"), DecisionKind: q.Get("decision_kind")}
	switch filter.Status {
	case "", "pending", "allowed", "denied", "timeout":
	default:
		return filter, fmt.Errorf("status 必须是 pending、allowed、denied 或 timeout")
	}
	switch filter.DecisionSource {
	case "", "model", "rule", "shortcircuit", "unknown":
	default:
		return filter, fmt.Errorf("decision_source 必须是 model、rule、shortcircuit 或 unknown")
	}
	// 三档口径筛选（L-01）：与 decision_source 细分过滤可叠加（如
	// decision_kind=ai&decision_source=model）。
	if filter.DecisionKind != "" && !db.ValidDecisionKind(filter.DecisionKind) {
		return filter, fmt.Errorf("decision_kind 必须是 human、auto 或 ai")
	}
	return filter, nil
}

func interceptPageParams(q url.Values) (int, int) {
	page := atoiDefault(q.Get("page"), 1)
	size := atoiDefault(q.Get("size"), 20)
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	return page, size
}

func (s *Server) interceptDecide(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad pending id")
		return
	}
	var req struct {
		Decision string `json:"decision"` // "allowed" | "denied"
		// E1-5（方案 v10 §9）：批准时可选「同时放行本任务后续同类调用」——签发
		// (task, tool, agent) 级 task_tool 通配凭据；仅限非基线工具，随任务终态过期。
		TaskTool bool `json:"task_tool"`
		// P2 前端：客户端自报的裁决者文本（如 feishu:<open_id>）仅作可选显示备注，
		// 不进权威审计链 Actor；鉴权边界与审计归因均来自 requireAuth 已验签身份。
		Actor string `json:"actor"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Decision != "allowed" && req.Decision != "denied" {
		writeErr(w, 400, "decision 必须是 allowed 或 denied")
		return
	}
	if err := s.m.interceptor.Decide(id, req.Decision == "allowed"); err != nil {
		if errors.Is(err, intercept.ErrAlreadyDecided) {
			writeErr(w, 409, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	// task_tool 通配凭据：取 pending 行的任务/工具/agent，非基线工具才可签。
	issued := false
	if req.Decision == "allowed" && req.TaskTool && s.m != nil && s.m.pg != nil {
		if p, err := s.m.pg.GetInterceptPending(id); err == nil && p != nil && p.TaskID != nil {
			if taskID, perr := strconv.ParseInt(strings.TrimSpace(*p.TaskID), 10, 64); perr == nil && taskID > 0 {
				if reason, _ := sodpolicy.BaselineHit(p.ToolName, []byte(p.ToolInput)); reason == "" {
					if _, cerr := s.m.pg.CreateSodManualOverride(&db.SodManualOverride{
						ToolKey:   p.ToolName,
						TaskID:    taskID,
						AgentKey:  p.AgentName,
						Scope:     "task_tool",
						Reason:    "ask 批准·同类放行（E1-5）",
						CreatedBy: "operator",
					}); cerr == nil {
						issued = true
					}
				}
			}
		}
	}
	// FEISHU-APPROVAL-1（0.18.88）：裁决归因写审计链，保留既有 AuditEvent 结构。
	// P2 前端：权威 Actor 从已认证 JWT 的 sub 派生（单账号恒 ARTEX），绝不采信
	// 请求体自报 actor（客户端 localStorage / 外部通道可任意伪造）；req.Actor 仅作
	// 可选显示备注落在 payload.reported_actor，不参与权威归因。审计失败只记日志，
	// 不回滚已原子的裁决。
	if s.m != nil && s.m.pg != nil {
		actor := runProfileOperator(r, s.jwtKey)
		payload := map[string]any{
			"pending_id":       id,
			"task_tool_issued": issued,
		}
		if note := strings.TrimSpace(req.Actor); note != "" {
			if runes := []rune(note); len(runes) > 128 {
				note = string(runes[:128])
			}
			payload["reported_actor"] = note
		}
		payloadJSON, merr := json.Marshal(payload)
		if merr != nil {
			log.Printf("[intercept] 裁决审计载荷序列化失败 pending=%d: %v", id, merr)
		} else if _, aerr := s.m.pg.AppendAuditEvent(db.AuditEvent{
			Actor:    actor,
			ToolName: "intercept_decide",
			Action:   req.Decision,
			Reason:   fmt.Sprintf("拦截审批人工裁决 #%d", id),
			Payload:  json.RawMessage(payloadJSON),
			Source:   "server",
		}); aerr != nil {
			log.Printf("[intercept] 裁决审计写入失败 pending=%d: %v", id, aerr)
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "task_tool_issued": issued})
}

// --- tool-config (全局工具拦截范围) ---

// interceptGetToolConfig returns the list of tool names that are currently
// configured to enter the intercept rule system.
func (s *Server) interceptGetToolConfig(w http.ResponseWriter, r *http.Request) {
	tools, err := s.m.interceptor.GetEnabledTools()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"enabled_tools": tools})
}

// interceptSetToolConfig replaces the list of tool names that should enter
// the intercept rule system.
func (s *Server) interceptSetToolConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EnabledTools []string `json:"enabled_tools"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.EnabledTools == nil {
		req.EnabledTools = []string{}
	}
	if err := s.m.interceptor.SetEnabledTools(req.EnabledTools); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --- LLM fallback judge config (全局模型兜底) ---

// interceptGetJudgeConfig returns the resolved judge configuration. Prompt is the
// effective prompt (built-in template when unset), so the UI can prefill it.
func (s *Server) interceptGetJudgeConfig(w http.ResponseWriter, r *http.Request) {
	if err := s.checkSettingsReadable(); err != nil {
		writeErr(w, 500, "读取判官配置失败: "+err.Error())
		return
	}
	writeJSON(w, 200, judgeConfigResponse{
		JudgeConfig: s.m.interceptor.GetJudgeConfig(),
		AskTimeout:  s.buildAskTimeoutConfigView(s.m.pg),
	})
}

// judgeConfigResponse 是判官配置 + SD-7 的 ask 超时 / auditor 兜底生效配置。
// 内嵌 JudgeConfig 保持既有的扁平形状：老 UI 与本文件原有的写入口径都不变。
type judgeConfigResponse struct {
	intercept.JudgeConfig
	AskTimeout askTimeoutConfigView `json:"ask_timeout_config"`
}

// judgeConfigUpdateReq 是 PUT /api/intercept/judge 的请求体。
//
// 一次请求只做一类写入：带 ask_timeout_config 时按它写，judge 字段一律不碰 ——
// 否则「只改 ask 超时」的请求会把 JudgeConfig 的零值当成管理员意图写库
// （enabled=false、profile_id=0、prompt=""），静默把判官关掉。
type judgeConfigUpdateReq struct {
	intercept.JudgeConfig
	AskTimeoutConfig *askTimeoutConfigUpdate `json:"ask_timeout_config"`
}

// interceptSetJudgeConfig persists the judge configuration.
func (s *Server) interceptSetJudgeConfig(w http.ResponseWriter, r *http.Request) {
	var req judgeConfigUpdateReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 一次请求只做一类写入：带 ask_timeout_config 时按它写，judge 字段一律不碰
	// （否则「只改 ask 超时」的请求会把 JudgeConfig 的零值当成管理员意图写库：
	// enabled=false、profile_id=0、prompt=""，静默把判官关掉）。
	if req.AskTimeoutConfig != nil {
		s.applyAskTimeoutConfig(w, req.AskTimeoutConfig)
		return
	}
	cfg := req.JudgeConfig
	switch cfg.FailAction {
	case "allow", "ask", "deny":
	default:
		writeErr(w, 400, "fail_action 必须是 allow、ask 或 deny")
		return
	}
	switch cfg.AskTimeoutAction {
	case "allow", "deny":
	default:
		writeErr(w, 400, "ask_timeout_action 必须是 allow 或 deny")
		return
	}
	// 0.18.86：判官 ask 超时同样补下界钳制（口径同 normalizeAskTimeoutSeconds：
	// <=0→60、1..9→10、>=10 原样保留）。只改 server 写入口，不改
	// intercept.SetJudgeConfig —— 该包级入口被 agent 测试直接以 1 秒写库。
	cfg.AskTimeoutSeconds = normalizeAskTimeoutSeconds(cfg.AskTimeoutSeconds)
	// APPROVAL-2（0.18.125）：判官禁用时不允许保留 allow 超时动作；启用 allow
	// 且存在 ask 规则时，必须先有一次显式确认（否则 400）。
	if !cfg.Enabled {
		cfg.AskTimeoutAction = "deny"
	} else if cfg.AskTimeoutAction == "allow" {
		if !s.m.pg.GetBool(askTimeoutAllowConfirmedSetting, false) {
			// JUDGE-CONFIRM-STALE-2：读 ask 规则失败必须 fail-closed 中止写入，
			// 不能把读错当成「没有 ask 规则」绕过显式确认闸。
			hasAsk, err := s.m.pg.HasEnabledAskRule()
			if err != nil {
				writeErr(w, 500, "读取 ask 规则失败（已中止写入）："+err.Error())
				return
			}
			if hasAsk {
				writeErr(w, 400, "存在 ask 规则时启用超时放行（allow）必须先确认 "+askTimeoutAllowConfirmedSetting)
				return
			}
		}
	}
	if err := s.m.interceptor.SetJudgeConfig(cfg); err != nil {
		// Audit #42：未带显式确认写 allow 是客户端错误（400），不是服务端错误。
		if errors.Is(err, intercept.ErrFailOpenConfirmRequired) {
			writeErr(w, 400, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	// JUDGE-CONFIRM-STALE-2：判官关停或改 deny 后，按最终库态清掉陈旧确认位，
	// 与 applyAskTimeoutConfig 的清理口径一致（无 allow ⇒ 确认位必须为空）。
	anyAllow, err := s.effectiveAskTimeoutAllows(s.m.pg, nil)
	if err != nil {
		writeErr(w, 500, "计算生效超时动作失败（判官配置已写入）："+err.Error())
		return
	}
	if !anyAllow {
		if err := s.m.pg.SetSetting(askTimeoutAllowConfirmedSetting, ""); err != nil {
			writeErr(w, 500, "清理陈旧 allow 确认位失败："+err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// interceptJudgeUsage returns the fallback judge's cumulative token spend plus a
// recent daily series, for the config page. ?days bounds the daily series (default 30).
func (s *Server) interceptJudgeUsage(w http.ResponseWriter, r *http.Request) {
	pg := s.m.PG()
	if pg == nil {
		writeJSON(w, 200, db.JudgeUsage{Daily: []db.JudgeDayUsage{}})
		return
	}
	days := atoiDefault(r.URL.Query().Get("days"), 30)
	usage, err := pg.JudgeUsageStats(days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, usage)
}

// --- helpers ---

type interceptRuleReq struct {
	Name           string   `json:"name"`
	Enabled        bool     `json:"enabled"`
	Priority       int      `json:"priority"`
	MatchTarget    string   `json:"match_target"`
	MatchType      string   `json:"match_type"`
	Pattern        string   `json:"pattern"`
	Action         string   `json:"action"`
	Message        string   `json:"message"`
	TimeoutEnabled bool     `json:"timeout_enabled"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	TimeoutAction  string   `json:"timeout_action"`
	ToolScope      []string `json:"tool_scope"` // A-10：空 = 全局；非空 = 仅对列出的工具生效
}

func validateInterceptRuleReq(req interceptRuleReq) error {
	if req.Name == "" {
		return fmt.Errorf("name 不能为空")
	}
	switch req.MatchTarget {
	case "tool_name", "tool_input":
	default:
		return fmt.Errorf("match_target 必须是 tool_name 或 tool_input")
	}
	switch req.MatchType {
	case "string", "regex":
	default:
		return fmt.Errorf("match_type 必须是 string 或 regex")
	}
	if req.Pattern == "" {
		return fmt.Errorf("pattern 不能为空")
	}
	switch req.Action {
	case "allow", "deny", "ask":
	default:
		return fmt.Errorf("action 必须是 allow、deny 或 ask")
	}
	if req.MatchType == "regex" {
		if _, err := regexp.Compile(req.Pattern); err != nil {
			return fmt.Errorf("pattern 不是有效正则：%w", err)
		}
	}
	return nil
}

// normalizeAskTimeout 给 ask 类规则补上默认超时。
//
// ask 规则若不配超时，人工审批一直没人确认就是「无限等待」—— 而 ask 的语义
// 本来是「拿不准就问人」，问不到人就等于变相放行。给 ask 补一个与短路表
// 侧一致的 60s 超时（到点按 deny 处理），把「等不到人」从放行改成拒绝。
//
// 超时对 ask 规则是强制的：timeout_enabled 传 false 也照样启用。原因是
// timeout_enabled 是 bool，JSON 里「未指定」与「显式 false」不可区分 ——
// 既然分不清，就不能把它当成「管理员明确要无限等」的凭据。管理员仍可
// 通过 timeout_seconds 调等待时长、通过 timeout_action 调到点后的动作。
func normalizeAskTimeout(req *interceptRuleReq) {
	if req.Action != "ask" {
		return
	}
	req.TimeoutEnabled = true
	req.TimeoutSeconds = normalizeAskTimeoutSeconds(req.TimeoutSeconds)
	if req.TimeoutAction == "" {
		req.TimeoutAction = "deny"
	}
}

// normalizeAskTimeoutSeconds 是 ask 超时秒数的写入面统一口径（0.18.86）：
//
//	<=0  → 60（未配置 / 负值，沿用统一 ask 默认；绝不能把 0 直接钳成 10）
//	1..9 → 10（钳到下界，不制造「秒拒」——运行时 timer 只看这一秒数）
//	>=10 → 原样保留（含 >900：本卡只补下界，不改既有的上界行为）
//
// 为什么钳制而不是 400 拒绝：前端保存会回写整份配置，旧库存着 5 时改任何字段
// 都会被整份回传，拒绝语义会让「改任何字段都失败」；钳制让存量值在下次保存时
// 自然收敛到安全下界。
func normalizeAskTimeoutSeconds(secs int) int {
	if secs <= 0 {
		return askRuleDefaultTimeoutSeconds
	}
	if secs < askTimeoutMinSeconds {
		return askTimeoutMinSeconds
	}
	return secs
}

// askRuleDefaultTimeoutSeconds 是 ask 规则未显式配置时的默认等待上限。
//
// SD-2（0.18.32）：不再自成一个 300 的漂移值，直接引用统一 ask 超时常量
// askDefaultTimeoutSeconds（60s）。理由：同一张表的 DDL 默认（db/schema.sql 的
// intercept_rules.timeout_seconds DEFAULT 60）、运行时兜底（intercept 包的
// defaultAskTimeoutSecs）、判官默认（intercept 包的 defaultJudgeAskTimeoutSecs）
// 全是 60，只有这个写入面常量是 300 —— 它会让「未配置」的 ask 规则被判得比
// 代码默认更宽，属于写入面漂移而非设计值。管理员仍可按规则显式覆盖。
// 存量里被旧写入面补过 300 的规则行由启动期迁移改写（db/ask_timeout_migration.go）。
const askRuleDefaultTimeoutSeconds = askDefaultTimeoutSeconds

// ---------- 统一 ask 超时解析器（SD-1：方案 §2「方案 A」）----------
//
// 四类 ask 来源共用一套设置键与一套优先级：
//
//	调用方显式意图 > 分来源设置 > 全局设置 > 代码默认（60s / deny）
//
// 纯函数部分（resolveAskTimeout 及其解析/钳制辅助）不碰 DB，可直接单测；
// 读 settings 表的壳（askTimeoutSettingsFor / resolveAskTimeoutFor）另放一层。

// ask 超时来源：前三档沿用 intercept.AskSource*（与 decision_source 落库口径
// 一致），merged_gate 是本卡新增的唯一值——合并闸的人工 ask。
const (
	askSourceRule         = intercept.AskSourceRule
	askSourceShortCircuit = intercept.AskSourceShortCircuit
	askSourceModel        = intercept.AskSourceModel
	askSourceMergedGate   = "merged_gate"
)

const (
	// askDefaultTimeoutSeconds 是全部 ask 通路的代码默认等待上限（唯一常量）。
	askDefaultTimeoutSeconds = 60
	// askDefaultTimeoutAction 是超时后的代码默认动作：一律不放行。
	askDefaultTimeoutAction = "deny"
	// askTimeoutMinSeconds / askTimeoutMaxSeconds 是运维可配区间的钳制边界。
	askTimeoutMinSeconds = 10
	askTimeoutMaxSeconds = 900

	// 设置键：分来源为 "<prefix>.<source>"，全局为 "<prefix>"。
	askTimeoutSecondsSettingPrefix = "intercept_ask_timeout_seconds"
	askTimeoutActionSettingPrefix  = "intercept_ask_timeout_action"
	// askTimeoutAllowConfirmedSetting 是 action=allow 的一次性确认标记
	// （形态同 Audit #42 的 confirm_fail_open：没有标记就不放行）。
	askTimeoutAllowConfirmedSetting = "intercept_ask_timeout_allow_confirmed"
)

// askTimeoutIntent 是调用方的显式意图（DB 规则行的 timeout_*、判官配置里的
// ask_timeout_*）。零值 = 无显式意图：seconds=0 与 action="" 都按「未指定」处理，
// 与 normalizeAskTimeout / HandleAsk 既有的 <=0 判定同口径。
type askTimeoutIntent struct {
	Seconds int
	Action  string
}

// askTimeoutSettings 是解析器要的设置快照（settings 表里的原始字符串）。
// 抽成结构体是为了让优先级与钳制逻辑不依赖 DB，可单测。
type askTimeoutSettings struct {
	SourceSeconds  string
	GlobalSeconds  string
	SourceAction   string
	GlobalAction   string
	AllowConfirmed bool
}

// askSettingKind 表示一级设置字符串的三种形态。
type askSettingKind int

const (
	askSettingAbsent  askSettingKind = iota // 空白：该级未配置，看下一级
	askSettingValid                         // 解析成功
	askSettingInvalid                       // 非空但不可用：直接按代码默认执行
)

// askTimeoutAllowWarnOnce 保证「未确认的 allow」只 WARN 一次（热路径不刷屏）。
var askTimeoutAllowWarnOnce sync.Once

// parseAskTimeoutSecondsSetting 解析一级秒数设置：空白 = 未配置；可解析且 >0 =
// 有效（交 clampAskTimeoutSeconds 钳制）；其余（非数字 / ≤0）= 非法。
func parseAskTimeoutSecondsSetting(raw string) (int, askSettingKind) {
	txt := strings.TrimSpace(raw)
	if txt == "" {
		return 0, askSettingAbsent
	}
	n, err := strconv.Atoi(txt)
	if err != nil || n <= 0 {
		return 0, askSettingInvalid
	}
	return n, askSettingValid
}

// parseAskTimeoutActionSetting 解析一级动作设置：白名单 deny|allow（大小写不敏感）。
func parseAskTimeoutActionSetting(raw string) (string, askSettingKind) {
	txt := strings.ToLower(strings.TrimSpace(raw))
	if txt == "" {
		return "", askSettingAbsent
	}
	switch txt {
	case "allow", "deny":
		return txt, askSettingValid
	default:
		return "", askSettingInvalid
	}
}

// clampAskTimeoutSeconds 把秒数夹到 [10, 900]：写 5 也至少等 10s（不制造「秒拒」），
// 写 5000 也只等 900s（不回到「无限等」）。
func clampAskTimeoutSeconds(secs int) int {
	if secs < askTimeoutMinSeconds {
		return askTimeoutMinSeconds
	}
	if secs > askTimeoutMaxSeconds {
		return askTimeoutMaxSeconds
	}
	return secs
}

// resolveAskTimeout 是统一 ask 超时解析器（纯函数）：
// 优先级 调用方显式意图 > 分来源设置 > 全局设置 > 代码默认 60s / deny。
//
// 纪律：
//   - 某一级「非空但不可用」（非数字 / ≤0 / 动作不在白名单）时直接落到代码默认，
//     不静默回落到下一级——写坏的键不该悄悄把等待窗口拉长。
//   - 动作只有 deny|allow 两个合法值；allow 需一次性确认标记
//     intercept_ask_timeout_allow_confirmed=1，未确认按 deny 执行（WARN 一次）。
//   - 默认动作恒为 deny：本卡只改「等多久」，不改「批不批」。
func resolveAskTimeout(source string, intent askTimeoutIntent, st askTimeoutSettings) (int, string) {
	secs := askDefaultTimeoutSeconds
	if intent.Seconds > 0 {
		secs = clampAskTimeoutSeconds(intent.Seconds)
	} else {
		switch raw, kind := parseAskTimeoutSecondsSetting(st.SourceSeconds); kind {
		case askSettingValid:
			secs = clampAskTimeoutSeconds(raw)
		case askSettingInvalid:
			secs = askDefaultTimeoutSeconds
		default:
			switch rawGlobal, kindGlobal := parseAskTimeoutSecondsSetting(st.GlobalSeconds); kindGlobal {
			case askSettingValid:
				secs = clampAskTimeoutSeconds(rawGlobal)
			case askSettingInvalid:
				secs = askDefaultTimeoutSeconds
			}
		}
	}

	action := askDefaultTimeoutAction
	if a := strings.ToLower(strings.TrimSpace(intent.Action)); a != "" {
		switch a {
		case "allow", "deny":
			action = a
		default:
			action = askDefaultTimeoutAction
		}
	} else {
		switch raw, kind := parseAskTimeoutActionSetting(st.SourceAction); kind {
		case askSettingValid:
			action = raw
		case askSettingInvalid:
			action = askDefaultTimeoutAction
		default:
			switch rawGlobal, kindGlobal := parseAskTimeoutActionSetting(st.GlobalAction); kindGlobal {
			case askSettingValid:
				action = rawGlobal
			case askSettingInvalid:
				action = askDefaultTimeoutAction
			}
		}
	}

	if action == "allow" && !st.AllowConfirmed {
		askTimeoutAllowWarnOnce.Do(func() {
			log.Printf("[intercept] ask 超时动作 allow 未确认（需 %s=1）——来源 %s 按 deny 执行", askTimeoutAllowConfirmedSetting, source)
		})
		action = askDefaultTimeoutAction
	}
	return secs, action
}

// askTimeoutSettingValue 读一个设置键；读失败按「未配置」处理（可用性优先，
// 读不到就走代码默认，而代码默认是最严的一档）。
func askTimeoutSettingValue(pg *db.DB, key string) string {
	if pg == nil {
		return ""
	}
	v, _, err := pg.GetSetting(key)
	if err != nil {
		return ""
	}
	return v
}

// askTimeoutSettingsFor 组装某一来源的解析输入（settings 表读取层）。
func (s *Server) askTimeoutSettingsFor(source string) askTimeoutSettings {
	var st askTimeoutSettings
	if s == nil || s.m == nil || s.m.pg == nil {
		return st
	}
	if src := strings.TrimSpace(source); src != "" {
		st.SourceSeconds = askTimeoutSettingValue(s.m.pg, askTimeoutSecondsSettingPrefix+"."+src)
		st.SourceAction = askTimeoutSettingValue(s.m.pg, askTimeoutActionSettingPrefix+"."+src)
	}
	st.GlobalSeconds = askTimeoutSettingValue(s.m.pg, askTimeoutSecondsSettingPrefix)
	st.GlobalAction = askTimeoutSettingValue(s.m.pg, askTimeoutActionSettingPrefix)
	st.AllowConfirmed = strings.TrimSpace(askTimeoutSettingValue(s.m.pg, askTimeoutAllowConfirmedSetting)) == "1"
	return st
}

// resolveAskTimeoutFor 是调用点落点：读设置 + 解析。
func (s *Server) resolveAskTimeoutFor(source string, intent askTimeoutIntent) (int, string) {
	return resolveAskTimeout(source, intent, s.askTimeoutSettingsFor(source))
}

// ---------- SD-7：ask 超时与 auditor 兜底的配置面（读生效值 / 写校验）----------
//
// 为什么需要这一层：SD-1/SD-6 把设置键接进了判定面，但管理员在 UI 上既看不到
// 也改不了 —— 不知道默认是多少、不知道 allow 到底有没有生效、不知道 auditor 的
// 第二档是否已确认。本层只做「看得见 + 改得对」：
//
//   - 读：走与运行时同一套口径（resolveAskTimeout / auditorFailActionView），返回
//     **生效值**而不是 settings 里的原始字符串 —— 否则「库里写 5000、运行时钳到
//     900」「库里写 allow、实际按 deny 执行」这类差异在页面上看不出来；
//   - 写：一律走 db.GetSetting/SetSetting（既有封装、既有存储路径），先把整份请求
//     验完再落库（半写的配置比不写更坏），非法值一律 400，不静默写入。
//
// 本层不改任何判定语义：默认仍是 60s/deny，钳制与降级规则一个字都没动。

const (
	// settingAuditorFailAction / settingAuditorLowriskPassConfirmed 与
	// internal/sod/mergedgate.go 的同名常量**同键**（那边是 Tier-0，既不能改也
	// 未导出）。这里必然重复字面量：改键必须两边一起改，否则是静默失效。
	settingAuditorFailAction           = "sod.auditor_fail_action"
	settingAuditorLowriskPassConfirmed = "sod.auditor_lowrisk_pass_confirmed"

	// auditor 失败动作的两个合法值（与 internal/sod 的 failAction* 常量同值）。
	auditorFailActionRetryAsk         = "retry_ask"
	auditorFailActionRetryPassLowrisk = "retry_pass_lowrisk"
)

// askTimeoutConfigSources 是可配的来源档；全局档用空字符串代表。
var askTimeoutConfigSources = []string{askSourceRule, askSourceShortCircuit, askSourceModel, askSourceMergedGate}

// askTimeoutDefaultsView 是代码默认值与钳制边界：UI 要能说清「未配置时按什么
// 执行」，否则管理员看到的 60 会像是「有人配过 60」。
type askTimeoutDefaultsView struct {
	Seconds    int    `json:"seconds"`
	Action     string `json:"action"`
	MinSeconds int    `json:"min_seconds"`
	MaxSeconds int    `json:"max_seconds"`
}

// askTimeoutLevelView 是一档（全局或某个来源）的 ask 超时现状。
//
// Seconds/Action 是**生效值**；Configured 说明 settings 里这一档到底写过没有；
// AllowUnconfirmed 说明「写了 allow 但缺确认标记，运行时按 deny 执行」。
// SettingsApplied / RuntimeSource 说明「这一档的设置当前到底有没有人读」——
// 见 askTimeoutRuntimeSource 的说明。
type askTimeoutLevelView struct {
	Source           string `json:"source"`
	Seconds          int    `json:"seconds"`
	Action           string `json:"action"`
	Configured       bool   `json:"configured"`
	AllowUnconfirmed bool   `json:"allow_unconfirmed"`
	SettingsApplied  bool   `json:"settings_applied"`
	RuntimeSource    string `json:"runtime_source"`
}

type askTimeoutJudgeView struct {
	AskTimeoutSeconds int    `json:"ask_timeout_seconds"`
	AskTimeoutAction  string `json:"ask_timeout_action"`
}

type askTimeoutAuditorView struct {
	FailAction           string `json:"fail_action"`        // 生效值
	FailActionStored     string `json:"fail_action_stored"` // settings 原值（看清「写了但没确认」）
	LowriskPassConfirmed bool   `json:"lowrisk_pass_confirmed"`
	LowriskUnconfirmed   bool   `json:"lowrisk_unconfirmed"` // 写了第二档但缺确认 → 按 retry_ask 执行
}

// askTimeoutConfigView 是 GET 返回的整块生效配置。
type askTimeoutConfigView struct {
	Defaults       askTimeoutDefaultsView         `json:"defaults"`
	Global         askTimeoutLevelView            `json:"global"`
	Sources        map[string]askTimeoutLevelView `json:"sources"`
	AllowConfirmed bool                           `json:"allow_confirmed"`
	Judge          askTimeoutJudgeView            `json:"judge"`
	Auditor        askTimeoutAuditorView          `json:"auditor"`
}

// askTimeoutRuntimeSource 说明某一档的等待时长「实际由谁决定」。
//
// 现状（0.18.37）：只有合并闸的人工 ask 读 settings（server/merged_gate_wiring.go
// 的 elevateAsk 走 resolveAskTimeoutFor）。规则 ask 吃规则行的 timeout_seconds、
// 短路 ask 吃短路表、判官 ask 吃 llm_judge_ask_timeout_*（intercept 包）。
// 把这件事在接口里说清楚，比让管理员以为「写了一组没人读的键」要好 —— 本卡只
// 呈现，不接线（接线会改各通路的判定输入，属于另一张卡的语义改动）。
func askTimeoutRuntimeSource(source string) string {
	switch source {
	case askSourceRule:
		return "rule_row"
	case askSourceShortCircuit:
		return "short_circuit_table"
	case askSourceModel:
		return "judge_config"
	}
	return "settings"
}

// askTimeoutLevelOf 把一档的 settings 快照换算成生效视图。
func askTimeoutLevelOf(source string, st askTimeoutSettings) askTimeoutLevelView {
	secs, action := resolveAskTimeout(source, askTimeoutIntent{}, st)
	view := askTimeoutLevelView{
		Source:          source,
		Seconds:         secs,
		Action:          action,
		SettingsApplied: source == "" || source == askSourceMergedGate,
		RuntimeSource:   askTimeoutRuntimeSource(source),
	}
	if source == "" {
		view.Configured = strings.TrimSpace(st.GlobalSeconds) != "" || strings.TrimSpace(st.GlobalAction) != ""
	} else {
		view.Configured = strings.TrimSpace(st.SourceSeconds) != "" || strings.TrimSpace(st.SourceAction) != ""
	}
	// allow 被降级：拿同一份快照、只把确认标记改成 true 再解析一次（同一个纯函数，
	// 不改语义）。若此时是 allow 而真实快照解析出 deny，这一档就是「写了 allow 但
	// 没确认」—— UI 据此提示，而不是让管理员以为放行已经开了。
	if !st.AllowConfirmed {
		probe := st
		probe.AllowConfirmed = true
		if _, probeAction := resolveAskTimeout(source, askTimeoutIntent{}, probe); probeAction == "allow" {
			view.AllowUnconfirmed = true
		}
	}
	return view
}

// auditorFailActionView 把 settings 里存的 auditor 失败动作换算成运行时生效值。
//
// 纯函数，口径与 internal/sod 的 auditorFailActionEffective **逐条一致**（那边是
// Tier-0 且未导出，此处必然重复一份）：默认 retry_ask；只有显式第二档 + 确认标记
// "1" 才生效为 retry_pass_lowrisk。改一边不改另一边 = 页面显示与运行时不一致。
func auditorFailActionView(stored, confirmed string) (effective string, unconfirmed bool) {
	if strings.TrimSpace(stored) != auditorFailActionRetryPassLowrisk {
		return auditorFailActionRetryAsk, false
	}
	if strings.TrimSpace(confirmed) != "1" {
		return auditorFailActionRetryAsk, true
	}
	return auditorFailActionRetryPassLowrisk, false
}

// buildAskTimeoutConfigView 组装生效配置。pg 可能为 nil（DB 未装配）：这是只读面，
// 读不到就诚实显示代码默认，不报错。
func (s *Server) buildAskTimeoutConfigView(pg *db.DB) askTimeoutConfigView {
	view := askTimeoutConfigView{
		Defaults: askTimeoutDefaultsView{
			Seconds:    askDefaultTimeoutSeconds,
			Action:     askDefaultTimeoutAction,
			MinSeconds: askTimeoutMinSeconds,
			MaxSeconds: askTimeoutMaxSeconds,
		},
		Sources: make(map[string]askTimeoutLevelView, len(askTimeoutConfigSources)),
		Judge:   askTimeoutJudgeView{AskTimeoutSeconds: askDefaultTimeoutSeconds, AskTimeoutAction: askDefaultTimeoutAction},
		Auditor: askTimeoutAuditorView{FailAction: auditorFailActionRetryAsk},
	}
	globalSettings := s.askTimeoutSettingsFor("")
	view.AllowConfirmed = globalSettings.AllowConfirmed
	view.Global = askTimeoutLevelOf("", globalSettings)
	for _, src := range askTimeoutConfigSources {
		view.Sources[src] = askTimeoutLevelOf(src, s.askTimeoutSettingsFor(src))
	}
	// 判官 ask 超时：拦截层交给 HandleAsk 的就是 llm_judge_ask_timeout_* 的这两个
	// 值（未配置即 60s/deny），与运行时逐字一致，因此不再过 resolveAskTimeout。
	if s.m != nil && s.m.interceptor != nil {
		jc := s.m.interceptor.GetJudgeConfig()
		view.Judge = askTimeoutJudgeView{AskTimeoutSeconds: jc.AskTimeoutSeconds, AskTimeoutAction: jc.AskTimeoutAction}
	}
	if pg != nil {
		stored, _, _ := pg.GetSetting(settingAuditorFailAction)
		confirmed, _, _ := pg.GetSetting(settingAuditorLowriskPassConfirmed)
		effective, unconfirmed := auditorFailActionView(stored, confirmed)
		view.Auditor = askTimeoutAuditorView{
			FailAction:           effective,
			FailActionStored:     strings.TrimSpace(stored),
			LowriskPassConfirmed: strings.TrimSpace(confirmed) == "1",
			LowriskUnconfirmed:   unconfirmed,
		}
	}
	return view
}

// askTimeoutLevelUpdate 是一档的写入意图。字段用指针区分「未指定」与「显式值」：
// JSON 里 0 / "" / 缺省必须分得开（0 是非法值，不是「清空」）。
type askTimeoutLevelUpdate struct {
	Seconds *int    `json:"seconds"`
	Action  *string `json:"action"`
	Clear   bool    `json:"clear"`
}

// askTimeoutAuditorUpdate 是 auditor 兜底的写入意图。
type askTimeoutAuditorUpdate struct {
	FailAction           *string `json:"fail_action"`
	LowriskPassConfirmed *bool   `json:"lowrisk_pass_confirmed"`
}

// askTimeoutConfigUpdate 是 ask_timeout_config 段的请求体。
type askTimeoutConfigUpdate struct {
	Global         *askTimeoutLevelUpdate            `json:"global"`
	Sources        map[string]*askTimeoutLevelUpdate `json:"sources"`
	AllowConfirmed *bool                             `json:"allow_confirmed"`
	Auditor        *askTimeoutAuditorUpdate          `json:"auditor"`
}

// askTimeoutLevelKeys 返回一档的两个设置键（全局档不带后缀）。
func askTimeoutLevelKeys(source string) (secondsKey, actionKey string) {
	if source == "" {
		return askTimeoutSecondsSettingPrefix, askTimeoutActionSettingPrefix
	}
	return askTimeoutSecondsSettingPrefix + "." + source, askTimeoutActionSettingPrefix + "." + source
}

// askTimeoutLevelName 是 400 文案里的档位名。
func askTimeoutLevelName(source string) string {
	if source == "" {
		return "全局 ask 超时"
	}
	return "来源 " + source + " 的 ask 超时"
}

func isKnownAskTimeoutSource(source string) bool {
	for _, src := range askTimeoutConfigSources {
		if src == source {
			return true
		}
	}
	return false
}

// settingWrite 是一次设置写入（空值 = 清空该键，回到继承/默认）。
type settingWrite struct{ key, value string }

// applyAskTimeoutConfig 校验并落库 ask_timeout_config 段。
//
// 纪律（本卡验收口径）：
//   - 先把整份请求验完再写第一条 —— 半写的配置比不写更坏；
//   - action=allow 必须**本次请求**带 allow_confirmed=true，否则 400（形态照
//     Audit #42 的 confirm_fail_open：存量/手滑都不得悄悄恢复放行默认）；
//   - auditor 第二档必须本次带 lowrisk_pass_confirmed=true，否则 400；
//   - 非法值（未知来源 / 动作不在白名单 / 秒数超出钳制区间）一律 400，不静默
//     写入 —— 写坏的键会拉长等待窗口，或让页面看起来「已经配好」。
func (s *Server) applyAskTimeoutConfig(w http.ResponseWriter, upd *askTimeoutConfigUpdate) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if upd.Global == nil && len(upd.Sources) == 0 && upd.Auditor == nil && upd.AllowConfirmed == nil {
		writeErr(w, 400, "没有可写入的配置项")
		return
	}

	var writes []settingWrite
	wantsAllow := false

	// ---- 1) ask 超时各档：先全验，再统一落库 ----
	levels := map[string]*askTimeoutLevelUpdate{}
	if upd.Global != nil {
		levels[""] = upd.Global
	}
	for src, lv := range upd.Sources {
		if !isKnownAskTimeoutSource(src) {
			writeErr(w, 400, fmt.Sprintf("未知的 ask 超时来源 %q（只接受 %s）", src, strings.Join(askTimeoutConfigSources, "、")))
			return
		}
		if lv != nil {
			levels[src] = lv
		}
	}
	ordered := append([]string{""}, askTimeoutConfigSources...)
	for _, src := range ordered {
		lv := levels[src]
		if lv == nil {
			continue
		}
		secKey, actKey := askTimeoutLevelKeys(src)
		if lv.Clear {
			if lv.Seconds != nil || lv.Action != nil {
				writeErr(w, 400, fmt.Sprintf("%s：clear 不能与 seconds/action 同时给出", askTimeoutLevelName(src)))
				return
			}
			writes = append(writes, settingWrite{secKey, ""}, settingWrite{actKey, ""})
			continue
		}
		if lv.Seconds != nil {
			n := *lv.Seconds
			if n < askTimeoutMinSeconds || n > askTimeoutMaxSeconds {
				writeErr(w, 400, fmt.Sprintf("%s 的秒数需在 [%d, %d] 之间（收到 %d）：超界值运行时会被钳制，写入面直接拒绝，免得页面显示与生效值不一致",
					askTimeoutLevelName(src), askTimeoutMinSeconds, askTimeoutMaxSeconds, n))
				return
			}
			writes = append(writes, settingWrite{secKey, strconv.Itoa(n)})
		}
		if lv.Action != nil {
			switch act := strings.ToLower(strings.TrimSpace(*lv.Action)); act {
			case "allow", "deny":
				if act == "allow" {
					wantsAllow = true
				}
				writes = append(writes, settingWrite{actKey, act})
			case "":
				// 空串 = 清空该键，回到「继承全局 / 代码默认」。
				writes = append(writes, settingWrite{actKey, ""})
			default:
				writeErr(w, 400, fmt.Sprintf("%s 的动作必须是 allow 或 deny（收到 %q）", askTimeoutLevelName(src), *lv.Action))
				return
			}
		}
	}
	if wantsAllow && (upd.AllowConfirmed == nil || !*upd.AllowConfirmed) {
		writeErr(w, 400, "超时动作 allow 需显式确认：请求需带 allow_confirmed=true（未确认的 allow 运行时按 deny 执行）")
		return
	}

	// ---- 2) auditor 故障兜底 ----
	if a := upd.Auditor; a != nil {
		failAction := ""
		if a.FailAction != nil {
			failAction = strings.ToLower(strings.TrimSpace(*a.FailAction))
			switch failAction {
			case auditorFailActionRetryAsk, auditorFailActionRetryPassLowrisk:
				if failAction == auditorFailActionRetryPassLowrisk && (a.LowriskPassConfirmed == nil || !*a.LowriskPassConfirmed) {
					writeErr(w, 400, "sod.auditor_fail_action=retry_pass_lowrisk 需显式确认：请求需带 auditor.lowrisk_pass_confirmed=true（未确认时运行时按 retry_ask 执行）")
					return
				}
				if failAction == auditorFailActionRetryAsk && a.LowriskPassConfirmed != nil && *a.LowriskPassConfirmed {
					writeErr(w, 400, "auditor 失败动作 retry_ask 与 lowrisk_pass_confirmed=true 矛盾")
					return
				}
			case "":
				// 清空 = 回到默认 retry_ask。
			default:
				writeErr(w, 400, fmt.Sprintf("auditor 失败动作必须是 retry_ask 或 retry_pass_lowrisk（收到 %q）", *a.FailAction))
				return
			}
			writes = append(writes, settingWrite{settingAuditorFailAction, failAction})
			if failAction != auditorFailActionRetryPassLowrisk {
				// 离开第二档就清确认标记（形态照 Audit #42：离开 allow 清 confirm_fail_open）。
				writes = append(writes, settingWrite{settingAuditorLowriskPassConfirmed, ""})
			}
		}
		if a.LowriskPassConfirmed != nil && (a.FailAction == nil || failAction == auditorFailActionRetryPassLowrisk) {
			v := ""
			if *a.LowriskPassConfirmed {
				v = "1"
			}
			writes = append(writes, settingWrite{settingAuditorLowriskPassConfirmed, v})
		}
	}

	// ---- 3) ask 超时 allow 的确认标记 ----
	if upd.AllowConfirmed != nil {
		v := ""
		if *upd.AllowConfirmed {
			v = "1"
		}
		writes = append(writes, settingWrite{askTimeoutAllowConfirmedSetting, v})
	}

	// ASK-TIMEOUT-CONFIRM-STALE-1：按本次写入后的最终生效配置重算 allow 确认位。
	// 清空/改 deny 且未显式带 allow_confirmed 时，必须清除陈旧的确认标记，
	// 否则下一次启用 allow 会沿用旧确认绕过显式确认闸。
	if upd.AllowConfirmed == nil {
		anyAllow, err := s.effectiveAskTimeoutAllows(pg, writes)
		if err != nil {
			writeErr(w, 500, "计算生效超时动作失败（已中止写入）："+err.Error())
			return
		}
		if !anyAllow {
			writes = append(writes, settingWrite{askTimeoutAllowConfirmedSetting, ""})
		}
	}

	// ---- 4) 落库（验完全部之后在单事务内原子写；ASK-TIMEOUT-TX-1） ----
	txWrites := make([]db.SettingKV, 0, len(writes))
	for _, wr := range writes {
		txWrites = append(txWrites, db.SettingKV{Key: wr.key, Value: wr.value})
	}
	if err := pg.SetSettingsTx(txWrites); err != nil {
		writeErr(w, 500, "写入审批超时配置失败（已整体回滚）："+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// effectiveAskTimeoutAllows 按「现有设置 + 本次待写 writes」计算最终是否仍有
// 任一档（含已启用的判官配置）生效动作为 allow。
func (s *Server) effectiveAskTimeoutAllows(pg *db.DB, writes []settingWrite) (bool, error) {
	actions := map[string]string{}
	for _, src := range append([]string{""}, askTimeoutConfigSources...) {
		_, actKey := askTimeoutLevelKeys(src)
		v, _, err := pg.GetSetting(actKey)
		if err != nil {
			return false, err
		}
		actions[actKey] = strings.ToLower(strings.TrimSpace(v))
	}
	for _, wr := range writes {
		if _, ok := actions[wr.key]; ok {
			actions[wr.key] = strings.ToLower(strings.TrimSpace(wr.value))
		}
	}
	for _, act := range actions {
		if act == "allow" {
			return true, nil
		}
	}
	// 已启用的判官配置的 allow 也依赖同一个确认位（server/intercept.go:559），
	// 不得因为清空某个超时档而误清它的确认标记。
	// 键名与 intercept/intercept.go 的 settingJudgeEnabled /
	// settingJudgeAskTimeoutAction 一致（那两个常量在 intercept 包内未导出）。
	enabled, _, err := pg.GetSetting("llm_judge_enabled")
	if err != nil {
		return false, err
	}
	// SetBool 落库 "true"/"false"（db/settings.go），历史也有 "1" 形态；两者都认，
	// 避免判官已启用时误把 allow 确认位清掉。
	v := strings.TrimSpace(enabled)
	if v == "1" || strings.EqualFold(v, "true") {
		act, _, err := pg.GetSetting("llm_judge_ask_timeout_action")
		if err != nil {
			return false, err
		}
		if strings.ToLower(strings.TrimSpace(act)) == "allow" {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) interceptDetail(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad approval id")
		return
	}
	detail, err := pg.GetInterceptDetail(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if detail == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, detail)
}

// The navigation endpoint returns only the original call and its paired result.
func (s *Server) interceptExecution(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad approval id")
		return
	}
	target, err := pg.GetInterceptExecution(id)
	if errors.Is(err, db.ErrInterceptTaskDeleted) || errors.Is(err, db.ErrInterceptSessionDeleted) {
		writeErr(w, http.StatusGone, err.Error())
		return
	}
	if errors.Is(err, db.ErrInterceptExecutionUnavailable) {
		writeErr(w, 409, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if target == nil {
		// Conversation deletion cascades approval rows. A stale source link still
		// carries its conversation ID, allowing a precise message without retaining
		// deleted conversations or changing their deletion semantics.
		if convID, parseErr := strconv.ParseInt(r.URL.Query().Get("conversation"), 10, 64); parseErr == nil && convID > 0 {
			conv, getErr := pg.GetConversation(convID)
			if getErr != nil {
				writeErr(w, 500, getErr.Error())
				return
			}
			if conv == nil {
				writeErr(w, http.StatusGone, "对话已被删除")
				return
			}
		}
		writeErr(w, 404, "审批记录已被删除或不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"conversation_id": target.ConversationID, "task_id": target.TaskID, "session": target.Session, "seq": target.Seq, "items": activityDTOs(target.Items)})
}
