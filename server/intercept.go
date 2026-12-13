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
	writeJSON(w, 200, s.m.interceptor.GetJudgeConfig())
}

// interceptSetJudgeConfig persists the judge configuration.
func (s *Server) interceptSetJudgeConfig(w http.ResponseWriter, r *http.Request) {
	var req intercept.JudgeConfig
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	switch req.FailAction {
	case "allow", "ask", "deny":
	default:
		writeErr(w, 400, "fail_action 必须是 allow、ask 或 deny")
		return
	}
	switch req.AskTimeoutAction {
	case "allow", "deny":
	default:
		writeErr(w, 400, "ask_timeout_action 必须是 allow 或 deny")
		return
	}
	if err := s.m.interceptor.SetJudgeConfig(req); err != nil {
		// Audit #42：未带显式确认写 allow 是客户端错误（400），不是服务端错误。
		if errors.Is(err, intercept.ErrFailOpenConfirmRequired) {
			writeErr(w, 400, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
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
	if req.TimeoutSeconds <= 0 {
		req.TimeoutSeconds = askRuleDefaultTimeoutSeconds
	}
	if req.TimeoutAction == "" {
		req.TimeoutAction = "deny"
	}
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
