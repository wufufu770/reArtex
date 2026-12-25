package agent

// idlestop（H-04，0.15.200）—— 空转停止：先 1 条缓冲 nudge、再次空转才冻结，
// 避免「空转烧 token」与「误杀正在思考的长任务」两个极端。
//
// 与仓内既有机器的分工（不重叠，登记于派发顺序.md H-1 现状核对）：
//   - loopguard：拦【同签名】重复调用（参数逐字节相同）；本守卫拦【换参数但
//     零进展】的磨蹭——互补不合并（卡面原话）。
//   - 空转回合 nudge（engine steerHooks）：拦【thinking-only 无正文无工具】轮；
//     本守卫看的是工具执行后的进展信号。
//   - D1 活跃度软着陆（engine 结算）：run 到线后按写回量决定延期——终态层，
//     不在执行中。
//
// 挂点与卡面「每轮末判定」的映射：本仓 harness 的 Stop 钩子只在自然收场边界
// 触发（非每轮），「本轮所有工具结果都已返回」的可观测点是 PostToolUse——
// 进展信号在工具结果返回后统计（绝不在轮中途、结果未回时判定，卡面铁律）；
// nudge/冻结经 PreToolUse 注入（norma 分发器放行分支不透传 message，block+
// 文本是宿主唯一的模型可见注入通道——与 steer/loopguard 同通道）。
//
// 「轮」的口径：本仓 run≈卡面的轮（engine 每次意图执行新建一枚 IdleStop，
// run 结束丢弃）；卡面的「连续两轮零进展」映射为【两个连续的零进展窗口】，
// 窗口 = idleStopWindowCalls 次连续零进展工具调用。

import (
	"context"
	"fmt"
	"log"
	"sync"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

const (
	// idleStopWindowCalls 是一个「空转窗口」的长度：连续这么多次工具调用零进展
	// ⇒ 记一次空转（触发 nudge / 冻结）。6 = 渗透节奏里两个探测步的常见粒度，
	// 太小会误伤慢扫描工具的等待链，太大烧 token——源码常量，不进热改面。
	idleStopWindowCalls = 6
	// errorStreakHaltCalls 是「换参数也一直失败」的连续错误阈值：不同于
	// loopguard（同签名）与空转窗口（成功重复读），本阈值只看工具错误连击，
	// 防止 agent 在错误循环里按不同参数反复烧 token 直到 maxTurns。
	errorStreakHaltCalls = 12
)

// idleStateChangeTools 是状态变更类工具（成功即进展信号③）。写/改/建面——
// 以仓内实际注册名为准（agent/tools_insert.go / tools.go 的写族）。
var idleStateChangeTools = map[string]bool{
	"Write": true, "Edit": true, "MultiEdit": true,
	"report_finding": true, "record_fact": true, "record_progress": true,
	"insert_assets": true, "add_task_scope": true, "add_company_scope": true,
	"add_intent": true, "propose_intent": true, "record_memory": true,
	"add_hint": true, "set_goals": true, "set_constraints": true,
	"prove_goal": true, "goal_met": true, "kill_work": true, "steer_work": true,
	"propose_task_escalation": true, "submit_decision": true, "submit_verdict": true,
}

// idleSearchTools 是检索类工具（进展信号④：非重复搜索结果——签名去重复用
// loopguard 的 loopSignature）。
var idleSearchTools = map[string]bool{
	"Grep": true, "Glob": true,
	"list_assets": true, "list_findings": true, "list_facts": true,
	"search_all_worker_traces": true, "list_untested_assets": true,
	"strategy_search": true, "node_detail": true, "graph_overview": true,
	"http_probe": true, "get_worker_output": true, "get_worker_trace": true,
}

// idlestopKeyOf 归一化进展键：读类取路径参数、检索类取调用签名（与 loopguard
// 同源 SHA-256）、状态变更类固定 "state"（任何成功写回都算进展）。
func idlestopKeyOf(tool string, input []byte) string {
	switch {
	case idleStateChangeTools[tool]:
		return "state:" + tool
	case tool == "Read" || tool == "LS":
		return "path:" + loopSignature(tool, input)
	default:
		return "sig:" + loopSignature(tool, input)
	}
}

// IdleStop 是一次 run 的空转状态机（per-run 生命周期，engine/chat 每次 run
// 新建一枚；内部锁防御性——hooks 链串行调用）。
type IdleStop struct {
	mu        sync.Mutex
	seen      map[string]bool // 本 run 已见过的进展键（去重）
	idle      int             // 当前连续零进展调用数
	nudged    bool            // 是否已发过缓冲 nudge
	frozen    bool            // 是否已冻结（第二窗口空转或错误连击）
	errStreak int             // 连续工具错误数（成功即清零）
	errHalted bool            // 是否由错误连击触发冻结（文案区分用）
}

// NewIdleStop 建空状态机。
func NewIdleStop() *IdleStop { return &IdleStop{seen: map[string]bool{}} }

// ObserveResult 在工具结果返回后调用（PostToolUse——卡面时序铁律的落点）。
// isErr=true 不算进展、不推进空转窗口，但累计错误连击：单个工具错误重试是常态，
// 连续 12 次不同参数的失败则是确定性烧 token 循环，冻结后续工具调用。
func (s *IdleStop) ObserveResult(tool string, input []byte, isErr bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen {
		return
	}
	if isErr {
		s.errStreak++
		if s.errStreak >= errorStreakHaltCalls {
			s.frozen = true
			s.errHalted = true
			gateCounters.idleFreeze.Add(1)
		}
		return
	}
	s.errStreak = 0
	key := idlestopKeyOf(tool, input)
	if idleStateChangeTools[tool] || !s.seen[key] {
		// 进展：状态变更成功，或读/检索出了新键。复位窗口与 nudge（卡面：
		// 有进展即回到 normal）。
		s.seen[key] = true
		s.idle = 0
		s.nudged = false
		return
	}
	// 重复读/重复检索：零进展，推进窗口。
	s.idle++
}

// ObserveCall 在工具即将执行前调用（PreToolUse）：返回拦截判定。
//   - 连续零进展窗口满 + 未 nudge ⇒ 放行本次调用但注入 nudge（缓冲一轮——
//     卡面「给模型一个 grace 轮」；本仓注入通道是 block+文本，模型重规划）；
//   - 已 nudge 且又攒满一个零进展窗口 ⇒ 冻结：后续工具调用全部确定性拒绝，
//     文本指路最终综合（模型只能产出文字 ⇒ run 自然收场）。
func (s *IdleStop) ObserveCall() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen {
		gateCounters.idleFrozenRepeat.Add(1)
		if s.errHalted {
			return true, fmt.Sprintf("[idlestop] 连续 %d 次工具调用返回错误（含不同参数）——不再执行新工具调用。"+
				"请立即停止试错，综合已有信息给出失败原因与建议的下一步，结束本轮。", errorStreakHaltCalls)
		}
		return true, "[idlestop] 本意图已判定空转（连续两个窗口零进展）——不再执行新工具调用。" +
			"请立即综合已有信息给出结论与建议的下一步，结束本轮。"
	}
	if s.idle >= idleStopWindowCalls {
		if !s.nudged {
			// 首个空转窗口：nudge 一次，窗口清零重新计量（grace 轮）。
			s.nudged = true
			s.idle = 0
			gateCounters.idleNudge.Add(1)
			return true, fmt.Sprintf("[idlestop] 最近 %d 次工具调用没有产生新进展（没有新文件读、新发现、状态变更或新的检索结果）。"+
				"本次调用未执行：请综合已有信息给出结论，或换一个有依据的策略；若确实无事可做，请直接结束本轮。", idleStopWindowCalls)
		}
		// grace 轮仍空转 ⇒ 冻结（卡面：干净 halt，不删上下文；转录即快照）。
		s.frozen = true
		gateCounters.idleFreeze.Add(1)
		return true, "[idlestop] 缓冲轮后仍无新进展——判定本意图空转，冻结新工具调用。" +
			"请输出已有部分结论与结构化摘要（已做工作、未完成原因），结束本轮；后续可由规划者换角度重开。"
	}
	gateCounters.idleAllow.Add(1)
	return false, ""
}

// Frozen 报告是否已冻结（测试/观测面）。
func (s *IdleStop) Frozen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frozen
}

// IdleStopRunner 把 IdleStop 包成 harness.HookRunner。位置：loopguard 之内、
// guard 链之外（卡面顺序 budget→loopguard→idle；loopguard 拦掉的同签名重复
// 不进本守卫——那是它的领地）。
type IdleStopRunner struct {
	Inner harness.HookRunner
	Stop_ *IdleStop // 命名避开 HookRunner.Stop 方法名
}

// NewIdleStopRunner 组装（stop 为 nil 时纯透传——防御性）。
func NewIdleStopRunner(inner harness.HookRunner, stop *IdleStop) *IdleStopRunner {
	return &IdleStopRunner{Inner: inner, Stop_: stop}
}

// PreToolUse 先问空转状态机，未拦再进内层。
func (r *IdleStopRunner) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if r.Stop_ != nil {
		if block, msg := r.Stop_.ObserveCall(); block {
			return true, msg, nil
		}
	}
	if r.Inner != nil {
		return r.Inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

// PostToolUse 把结果喂给状态机（进展判定的唯一入口——结果返回后才判）。
func (r *IdleStopRunner) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if r.Stop_ != nil {
		r.Stop_.ObserveResult(name, input, isErr)
	}
	if r.Inner != nil {
		r.Inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

// Stop 透传内层（冻结后的收场由模型文字自然完成；loopguard 已有自己的 halt）。
func (r *IdleStopRunner) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	if r.Stop_ != nil && r.Stop_.Frozen() {
		log.Printf("[idlestop] 冻结态收场（后续可由规划者换角度重开）")
	}
	if r.Inner != nil {
		return r.Inner.Stop(ctx, messages)
	}
	return false, nil, ""
}
