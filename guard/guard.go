// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through the PreToolUse hook before executing.
// (The RoE authorization-scope mechanism was removed; a replacement may be added
// later.) Destructive/exfil gating is no longer hard-coded here — it lives in the
// DB intercept rules (seeded as ordinary [内置] rules, so users can disable or
// delete them), evaluated via applyIntercept.
package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"sync"
	"time"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/sodpolicy"
	"github.com/Autumn-27/norma/hook"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// Guard enforces the side-effect policy via agent-core hooks.
type Guard struct {
	mu          sync.Mutex
	audit       []AuditEntry
	attrib      map[string]int // failure attribution counts (Observer / G5)
	reg         *hook.Registry
	interceptor *intercept.Interceptor // optional; nil disables user-configured rules
}

// New creates a Guard without user-configured intercept rules (used for pentest
// tasks where the Interceptor is not yet available).
func New() *Guard { return newGuard(nil) }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard { return newGuard(ic) }

func newGuard(ic *intercept.Interceptor) *Guard {
	g := &Guard{attrib: map[string]int{}, interceptor: ic}
	g.reg = hook.NewRegistry().
		On(hook.PreToolUse, g.preToolUse).
		On(hook.PostToolUse, g.postToolUse)
	return g
}

// Hooks returns the hook registry to attach to an agent session.
func (g *Guard) Hooks() *hook.Registry { return g.reg }

func (g *Guard) preToolUse(ctx context.Context, ev hook.Event) hook.Result {
	// 延迟工具解包前置（P1-2）：锁定基线、短路表与后续 DB 规则必须按【实际执行】
	// 的内层工具名与参数求值——外层 ExecuteExtraTool 名会让 baselineDestructiveRes、
	// platformDenyTools 与平台凭据正则全部失明。解包失败/不可判定回退外层名与原载荷
	// （执行侧同拒，fail-closed）。
	effName, effInput := intercept.UnwrapDeferredName(ev.ToolName, ev.Input)
	ev.ToolName, ev.Input = effName, effInput
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating is no
	// longer hard-coded here — it now lives in the DB intercept rules, evaluated by
	// applyIntercept below. Other tools record an empty command.
	var cmd string
	switch ev.ToolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Text
	}
	g.record(ev.ToolName, "allow", "", cmd)
	return g.applyInterceptEffective(ctx, ev, effName, effInput)
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
func (g *Guard) applyIntercept(ctx context.Context, ev hook.Event) hook.Result {
	// 兼容直接调用本方法的路径（如单测）：同样先解包再做基线/短路判定；
	// 来自 preToolUse 的事件已解包，此处非转发器名原样返回，不重复解包。
	effName, effInput := intercept.UnwrapDeferredName(ev.ToolName, ev.Input)
	ev.ToolName, ev.Input = effName, effInput
	return g.applyInterceptEffective(ctx, ev, effName, effInput)
}

// applyInterceptEffective 是解包后的求值本体：effName/effInput 为【实际执行】的
// 工具名与参数，基线 / 短路表 / 启用名单 / DB 规则 / 判官 / 审计与审批记录全链共用。
func (g *Guard) applyInterceptEffective(ctx context.Context, ev hook.Event, effName string, effInput json.RawMessage) hook.Result {
	// 锁定基线预检（方案 v4.1 §10-F1）：必须先于一切 allow 短路 / allow 规则。
	// 基线凌驾于具名规则之上——allow 短路没有放行删除/破坏/平台自身配置的权利；
	// 平台凭据另有 pathguard 在 Stage-1 更早拦（双保险）。
	if bv := sodpolicy.BaselineHitDetail(effName, effInput); bv.Reason != "" {
		// C-MSG-1（0.18.120）：结构化文案（规则/命中/段/判定面/继续方式）。
		msg := sodpolicy.BaselineBlockMessage(bv)
		if g.interceptor != nil {
			dec := intercept.Decision{Action: "deny", Message: msg}
			g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, effName, effInput, "denied")
			g.interceptor.AppendDecisionEvent(ctx, dec, effName, effInput, "deny")
		}
		g.record(effName, "block", msg, "")
		return g.block(effName, msg, "")
	}
	// 短路表须先于 IsToolEnabled 求值：不在 intercept_enabled_tools 名单内的工具
	// 会在下一行直接放行，表排其后即失效。代码常量，不受 settings 覆盖。
	if dec := shortCircuit(effName, effInput); dec != nil {
		switch dec.Action {
		case "allow":
			// 显式放行也要留痕：平台工具调用量小，进审计链无压力；
			// 事后要能回答「谁在何时建过什么」。
			if g.interceptor != nil {
				logCtx := intercept.WithCall(ctx, effName, effInput)
				g.interceptor.Log(logCtx, intercept.ConvIDFromContext(logCtx), *dec, effName, effInput, "allowed")
				g.interceptor.AppendDecisionEvent(logCtx, *dec, effName, effInput, "allow")
			}
			g.record(effName, "allow", dec.Message, "")
			return hook.Result{}
		case "ask":
			// 审批防疲劳：同一 agent 在窗口内反复对同一高危面请求审批，
			// 达阈值后直接拒绝，不再打扰人（也堵住「疲劳点 allow」的循环）。
			// A-08（0.15.75）：显式走三档统一口径的短路表档；DB 规则/判官两档
			// 由 intercept.HandleAsk 入口按各自来源检查。
			if g.interceptor != nil && g.interceptor.AskBurstExceededFor(ctx, effName, intercept.AskSourceShortCircuit) {
				esc := *dec
				esc.Action = "deny"
				esc.RuleName = "[代码常量] 审批请求超阈值（同一 agent 重复请求）"
				esc.Message = "同一 agent 在时间窗内对本工具的审批请求已超阈值，按防疲劳策略直接拒绝。"
				logCtx := intercept.WithCall(ctx, effName, effInput)
				g.interceptor.Log(logCtx, intercept.ConvIDFromContext(logCtx), esc, effName, effInput, "denied")
				g.interceptor.AppendDecisionEvent(logCtx, esc, effName, effInput, "denied")
				g.record(effName, "block", esc.Message, "")
				return g.block(effName, systemBlockMessage(esc.Message), "")
			}
			if g.interceptor == nil {
				return g.block(effName, systemBlockMessage("人工审批通道不可用（"+dec.Message+"）"), "")
			}
			ctx = intercept.WithCall(ctx, effName, effInput)
			if !g.interceptor.HandleAsk(ctx, intercept.ConvIDFromContext(ctx), *dec, effName, effInput) {
				return g.block(effName, systemBlockMessage("人工审批未通过（用户拒绝或审批超时）"), "")
			}
			return hook.Result{}
		default:
			// 短路表的 deny 也要落库。此前它只进内存 audit 切片（上限 2000、
			// 进程退出即失），于是「谁在何时想干什么」查无实据 —— 而短路表
			// 恰恰是唯一一道不受 DB 热改面影响的防线，最需要留痕。
			// Log 是 best-effort：DB 写失败不影响本次调用结果。
			if g.interceptor != nil {
				logCtx := intercept.WithCall(ctx, effName, effInput)
				g.interceptor.Log(logCtx, intercept.ConvIDFromContext(logCtx), *dec, effName, effInput, "denied")
			}
			g.record(effName, "block", dec.Message, "")
			return g.block(effName, systemBlockMessage(dec.Message), "")
		}
	}
	if g.interceptor == nil {
		return hook.Result{}
	}
	// 延迟工具解包已在入口完成（0.11.9 §四-G）：skill 门控的延迟 MCP 工具经
	// ExecuteExtraTool 转发，取内层【实际执行】的工具名与参数做整条求值——
	// 审计与审批记录里看到的就是实际执行的工具（保真性见 intercept.UnwrapDeferredName）。
	enabled, err := g.interceptor.IsToolEnabled(effName)
	if err != nil {
		return g.blockOnInterceptReadError(ctx, ev, effName, effInput, err)
	}
	if !enabled {
		return hook.Result{}
	}
	ctx = intercept.WithCall(ctx, effName, effInput)
	dec, matched, err := g.interceptor.Match(effName, effInput)
	if err != nil {
		return g.blockOnInterceptReadError(ctx, ev, effName, effInput, err)
	}
	if !matched {
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(ctx, effName, effInput)
		if !judged {
			return hook.Result{}
		}
		dec = d
	}
	switch dec.Action {
	case "deny":
		// 观测:deny 命中不阻塞审批,直接记一条 denied（历史/任务拦截页可见）。
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, effName, effInput, "denied")
		return g.block(effName, systemBlockMessage(ruleBlockReason(dec)), "")
	case "allow":
		// Record explicit rule and model approvals so review details remain auditable.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, effName, effInput, "allowed")
		return hook.Result{}
	case "ask":
		// If the worker context is already cancelled (task stopped / killed), block
		// immediately without creating a pending record — avoids orphaned DB entries
		// and makes execOne complete fast, reducing the race against drainSynthetic.
		if ctx.Err() != nil {
			return g.block(effName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), "")
		}
		convID := intercept.ConvIDFromContext(ctx)
		if !g.interceptor.HandleAsk(ctx, convID, dec, effName, effInput) {
			return g.block(effName, systemBlockMessage(ruleBlockReason(dec)+"；人工审批未通过（用户拒绝或审批超时）"), "")
		}
		return hook.Result{}
	}
	return hook.Result{}
}

// blockOnInterceptReadError：拦截规则面读库失败时按 fail-closed 拒绝（0.18.5，A6）。
//
// 旧实现两处叠加成 fail-open：IsToolEnabled 吞掉 loadLocked 错误后读 nil map 得
// false（当「不在名单内」放行），Match 把读库错误当「未命中」（随后判官不可用即
// 放行）。DB 一抖，整套 DB 规则静默失效、全部放行。错误详情只进服务端日志，
// 不回给 agent（避免把库结构信息带进模型上下文）。
func (g *Guard) blockOnInterceptReadError(ctx context.Context, ev hook.Event, toolName string, input []byte, err error) hook.Result {
	log.Printf("[guard] 拦截规则读取失败，按 fail-closed 拒绝 %s: %v", toolName, err)
	msg := "拦截规则读取失败（数据库不可用），按 fail-closed 拒绝本次调用；请稍后重试。"
	dec := intercept.Decision{Action: "deny", Message: msg}
	logCtx := intercept.WithCall(ctx, toolName, input)
	g.interceptor.Log(logCtx, intercept.ConvIDFromContext(logCtx), dec, toolName, input, "denied")
	g.interceptor.AppendDecisionEvent(logCtx, dec, toolName, input, "deny")
	g.record(ev.ToolName, "block", msg, "")
	return g.block(toolName, systemBlockMessage(msg), "")
}

// systemBlockMessage frames an intercept block as an ARTEX platform-governance
// decision so the agent does not mistake it for a target-side defense.
//
// The bare reasons ("禁止执行此工具" / "用户拒绝") read exactly like a WAF/403 on
// the target, so a pentest agent's instinct is to bypass them — rewrite the
// command, swap the payload, re-encode, retry. That is both futile (the platform
// blocks the class of action, not one string) and wrong (it's a policy decision,
// not an obstacle to defeat). This prefix states plainly that the block comes
// from the platform, is not the target's protection, and that the operation is
// forbidden — so the agent pivots to another approach instead of evading it.
// Audit/history rows keep the raw reason (see Interceptor.Log); only the
// model-facing tool_result carries this framing.
func systemBlockMessage(reason string) string {
	return "【ARTEX 平台管控·非目标防御】此调用被平台拦截。" +
		"原因：" + reason + "。此操作被禁止。"
}

// ruleBlockReason 给 DB 规则的拒绝补上规则身份（名称/编号）（C-MSG-1，0.18.120）：
// 模型面能区分「哪条策略」，而不是一句泛泛的拒绝。
func ruleBlockReason(dec intercept.Decision) string {
	if dec.RuleName == "" && dec.RuleID == 0 {
		return dec.Message
	}
	if dec.RuleID != 0 {
		return fmt.Sprintf("%s（规则：%s #%d）", dec.Message, dec.RuleName, dec.RuleID)
	}
	return fmt.Sprintf("%s（规则：%s）", dec.Message, dec.RuleName)
}

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// postToolUse is the Observer failure-attribution hook (G5): it classifies tool
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
func (g *Guard) postToolUse(_ context.Context, ev hook.Event) hook.Result {
	if ev.ToolName != "Bash" {
		return hook.Result{}
	}
	class := "ok"
	switch {
	case reBlocked.Match(ev.Result):
		class = "blocked"
	case ev.IsError:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
	return hook.Result{}
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) block(tool, reason, cmd string) hook.Result {
	g.record(tool, "block", reason, cmd)
	return hook.Result{Decision: "block", Message: reason}
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}
