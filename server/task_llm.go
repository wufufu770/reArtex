package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

type taskAgentBundle struct {
	runtime        *taskLLMRuntime // goal decomposition runtime
	plannerRuntime *taskLLMRuntime
	workerRuntime  *taskLLMRuntime
	mainRuntime    *taskLLMRuntime
	pl             *agent.Planner
	wk             *agent.Worker
	main           *agent.MainAgent
}

type llmAuditProfile struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Format string `json:"format"`
	Model  string `json:"model"`
}

type llmTransitionAudit struct {
	Mode     string           `json:"mode"` // automatic | manual | exhausted
	Reason   string           `json:"reason"`
	Previous *llmAuditProfile `json:"previous,omitempty"`
	Next     *llmAuditProfile `json:"next,omitempty"`
}

type llmActivityMetadata struct {
	LLMTransition llmTransitionAudit `json:"llm_transition"`
}

type taskLLMRuntime struct {
	s        *Server
	taskID   string
	agentKey string
}

type taskLLMError struct {
	taskID         string
	chainExhausted bool
	cause          error
}

func (e *taskLLMError) Error() string {
	if e.chainExhausted {
		return fmt.Sprintf("task %s LLM profile chain exhausted: %v", e.taskID, e.cause)
	}
	return e.cause.Error()
}

func (e *taskLLMError) Unwrap() error { return e.cause }

func isTaskLLMRuntimeError(err error) bool {
	var target *taskLLMError
	return errors.As(err, &target)
}

func isTaskLLMChainExhausted(err error) bool {
	var target *taskLLMError
	return errors.As(err, &target) && target.chainExhausted
}

// isQuotaExhaustedError is intentionally strict. A generic 429, auth error,
// network failure, or 5xx does not rotate providers; the response must explicitly
// identify quota, credits, billing balance, or payment exhaustion.
func isQuotaExhaustedError(err error) bool {
	return err != nil && agent.IsQuotaExhaustedMessage(err.Error())
}

type taskLLMSelection struct {
	task      *Task
	profileID int64
	revision  int64
	provider  llm.Provider
	// retry 是这次选中的配置解析出来的重试参数(profile 覆盖 → 全局策略 → 内置默认)。
	// 同 provider 安全窗口重试按它走,所以换了 profile 就换一套重试节奏。
	retry agent.RetryConfig
	// lanePolicy 非 nil 表示本次 selection 来自 role_policy（P2 分层经济，
	// server/role_policy.go）：failover 走 lane 游标推进，不触碰任务链表。
	// profileID 恒为 0（任务链推进的既有闸以 profileID==0 透传，正好绕开）。
	lanePolicy *RoleLanePolicy
}

type taskLLMStreamHooks struct {
	current    func() (taskLLMSelection, error)
	exhaust    func(taskLLMSelection, error) (db.TaskLLMTransition, error)
	transition func(taskLLMSelection, db.TaskLLMTransition, error)
	// quotaOutcome 记录本次调用的最终结局（C2 预算僵尸闸的计数点）：nil=成功
	// 清零；群组预算拒绝=计数 +1（连续达标 ⇒ 任务落终态）。其它错误不碰计数。
	// 为 nil 时（部分测试直接构造 hooks）跳过计数。
	quotaOutcome func(err error)
}

// current resolves the provider this role runs on, by precedence:
// Agent 绑定 → 任务 LLM 配置链 → 全局/环境配置。
// 绑定优先于任务链：某个角色被显式指定了模型，就一直跑在那个模型上；绑定不存在或
// 构建失败时才降级到任务链，任务链为空时再降级到全局配置。
// 返回的 profile id 只有走任务链时才非零 —— streamTaskLLM 以此判断额度错误是否
// 应该推进任务的故障转移状态（绑定/全局路径不改任务链状态，沿用既有语义）。
func (r *taskLLMRuntime) current() (taskLLMSelection, error) {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return taskLLMSelection{}, err
	}
	// CARD-01：用「1 条窄联查」替代 GetTask + GetSetting 两次全行读；
	// llm_chain_revision 单调递增（db/task_context.go），仅 revision 前进时才
	// 全量 GetTask + syncTaskLLMState，热改 settings 由 raw JSON 即时生效。
	var rev int64
	var roleRaw sql.NullString
	if err := r.s.m.pg.QueryRow(`SELECT t.llm_chain_revision, s.value
FROM tasks t LEFT JOIN settings s ON s.key=$2 WHERE t.id=$1 AND t.deleted_at IS NULL`,
		taskNum, RolePolicySettingKey).Scan(&rev, &roleRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return taskLLMSelection{}, fmt.Errorf("task %s not found", r.taskID)
		}
		return taskLLMSelection{}, err
	}
	t, _ := r.s.m.Task(r.taskID)
	var pt *db.Task
	if t == nil || rev > t.LLMChainRevision {
		var err error
		pt, err = r.s.m.pg.GetTask(taskNum)
		if err != nil {
			return taskLLMSelection{}, err
		}
		if pt == nil {
			return taskLLMSelection{}, fmt.Errorf("task %s not found", r.taskID)
		}
		r.s.syncTaskLLMState(pt)
		t, _ = r.s.m.Task(r.taskID)
	}
	sel := taskLLMSelection{task: t, revision: rev}
	if prov, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		sel.provider, sel.retry = prov, cfg.Retry
		return sel, nil
	}
	// P2 分层经济：role_policy lane（server/role_policy.go）。无显式绑定时，
	// 策略档优先于任务链；耗尽返回 chainExhausted（决策槽位=暂停+通知）。
	if handled, perr := r.currentRoleLaneWithRaw(&sel, roleRaw.String); handled {
		return sel, perr
	}
	// 稳态直接读内存态任务链的 revision 快照（与 GetTask 同步口径一致）；
	// 任务未进内存管理器时退回本轮 GetTask 结果，语义等价且无 nil 解引用。
	var st taskLLMState
	if t != nil {
		st = t.llmStateSnapshot()
	} else if pt != nil {
		st = taskLLMState{
			ProfileIDs:    append([]int64(nil), pt.LLMProfileIDs...),
			ActiveID:      cloneInt64Ptr(pt.ActiveLLMProfileID),
			ChainRevision: pt.LLMChainRevision,
		}
	}
	if len(st.ProfileIDs) > 0 {
		if st.ActiveID == nil {
			return sel, &taskLLMError{taskID: r.taskID, chainExhausted: true, cause: errors.New("all selected profiles are quota exhausted")}
		}
		sel.profileID = *st.ActiveID
		prov, cfg, ok := r.s.providerForProfile(sel.profileID)
		if !ok {
			return sel, fmt.Errorf("LLM profile #%d is missing or invalid", sel.profileID)
		}
		sel.provider, sel.retry = prov, cfg.Retry
		return sel, nil
	}
	prov, cfg, ok := r.s.globalProvider()
	if !ok {
		return sel, fmt.Errorf("task %s has no available fallback LLM provider", r.taskID)
	}
	sel.provider, sel.retry = prov, cfg.Retry
	return sel, nil
}

// activeCfg resolves the task's currently-active LLM config, mirroring current()'s
// source precedence (agent binding → active chain profile → global). Read-only and
// best-effort: ok=false when nothing resolves, leaving the per-setting fallback to
// the caller. If failover switches profiles, the change takes effect on the next
// agent run (a fresh Session is built per run in captureRun).
func (r *taskLLMRuntime) activeCfg() (agent.Config, bool) {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return agent.Config{}, false
	}
	pt, err := r.s.m.pg.GetTask(taskNum)
	if err != nil || pt == nil {
		return agent.Config{}, false
	}
	if _, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		return cfg, true
	}
	if len(pt.LLMProfileIDs) > 0 && pt.ActiveLLMProfileID != nil {
		if _, cfg, ok := r.s.providerForProfile(*pt.ActiveLLMProfileID); ok {
			return cfg, true
		}
	}
	if _, cfg, ok := r.s.globalProvider(); ok {
		return cfg, true
	}
	return agent.Config{}, false
}

// nonStreaming reports whether the task's currently-active LLM source is set to
// non-streaming. Unresolvable → streaming (false), the safe default.
func (r *taskLLMRuntime) nonStreaming() bool {
	cfg, ok := r.activeCfg()
	return ok && !cfg.Stream
}

// maxTokens returns the currently-active source's per-reply output cap.
// Unresolvable → 0, i.e. send no cap, matching the pre-setting behaviour.
func (r *taskLLMRuntime) maxTokens() int {
	cfg, _ := r.activeCfg() // 未解析出配置时是零值 0
	return cfg.MaxTokens
}

func parseTaskID(id string) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid task id %q", id)
	}
	return n, nil
}

// streamHooks builds the failover/exhaustion callbacks shared by Stream and
// Complete: how to read the current profile selection, how to mark it quota
// exhausted, and how to emit a failover transition.
func (r *taskLLMRuntime) streamHooks() taskLLMStreamHooks {
	return taskLLMStreamHooks{
		current: r.current,
		exhaust: func(selection taskLLMSelection, cause error) (db.TaskLLMTransition, error) {
			// role_policy lane：走 lane 游标推进（不碰任务链表——红队 P0-2 修正）。
			if selection.lanePolicy != nil {
				transition, err := r.rotateRoleLane(selection, cause)
				if err == nil && transition.ChainExhausted && decisionLanes[r.agentKey] {
					// 决策槽位暂停：显式事件（toast 通道同款），语义=等人工改档。
					r.s.emitRoleLanePaused(selection.task, r.agentKey, *selection.lanePolicy, cause)
				}
				return transition, err
			}
			taskNum, _ := parseTaskID(r.taskID)
			transition, err := r.s.m.pg.MarkTaskLLMProfileQuotaExhaustedAtRevision(taskNum, selection.profileID, selection.revision, cause.Error())
			if err != nil {
				return transition, err
			}
			if pt, getErr := r.s.m.pg.GetTask(taskNum); getErr == nil && pt != nil {
				r.s.syncTaskLLMState(pt)
			}
			return transition, nil
		},
		transition: func(selection taskLLMSelection, transition db.TaskLLMTransition, cause error) {
			r.s.emitTaskLLMTransition(selection.task, transition, cause)
		},
		quotaOutcome: func(err error) { r.s.noteTaskQuotaOutcome(r.taskID, err) },
	}
}

func (r *taskLLMRuntime) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	ctx = llmrec.WithTaskID(ctx, r.taskID)
	return streamTaskLLM(ctx, r.taskID, req, r.streamHooks())
}

// Complete is the non-streaming counterpart of Stream. A non-streaming call is
// atomic — it never delivers partial output — so every failure is safe to retry
// on the same provider or fail over to the next profile without risking
// duplicated model output or tool execution (the "committed" bookkeeping the
// streaming path needs is unnecessary here).
func (r *taskLLMRuntime) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	ctx = llmrec.WithTaskID(ctx, r.taskID)
	return completeTaskLLM(ctx, r.taskID, req, r.streamHooks())
}

func completeTaskLLM(ctx context.Context, taskID string, req llm.CompletionRequest, hooks taskLLMStreamHooks) (llm.Message, string, llm.Usage, error) {
	for {
		selection, err := hooks.current()
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		var (
			msg     llm.Message
			sr      string
			usage   llm.Usage
			callErr error
		)
		// 同 provider 安全窗口重试:非流式调用要么整体成功、要么整体失败,没有
		// 中途已交付输出的问题,所以任何瞬时失败都可原样重试。
		retries, backoffOf := sameProviderRetryPolicy(selection.retry)
		for attempt := 0; ; attempt++ {
			msg, sr, usage, callErr = selection.provider.Complete(ctx, req)
			if callErr != nil && ctx.Err() == nil &&
				attempt < retries && isRetryableStreamError(callErr) {
				backoff := backoffOf(attempt)
				log.Printf("[task-llm] task %s 非流式调用失败,%v 后同 provider 重试 (%d/%d): %v",
					taskID, backoff, attempt+1, retries, callErr)
				if sleepCtx(ctx, backoff) {
					break // 退避期间 ctx 取消 → 停止重试
				}
				continue
			}
			break
		}
		if callErr == nil {
			if hooks.quotaOutcome != nil {
				hooks.quotaOutcome(nil)
			}
			return msg, sr, usage, nil
		}
		if hooks.quotaOutcome != nil {
			hooks.quotaOutcome(callErr)
		}
		// T4（X8）闸：role_policy lane（lanePolicy 非 nil，profileID 恒 0）的额度/
		// 认证失败进 exhaust 分流（rotateRoleLane 按分类重派并封顶）——此前
		// profileID==0 一刀切透传，lane 游标在生产路径上是死代码，本次修正。
		// 任务链/绑定/全局路径维持原语义：只有额度错误推进，其余透传。
		if selection.lanePolicy != nil {
			if _, switchable := classifyLaneFailure(callErr); !switchable {
				return llm.Message{}, "", llm.Usage{}, callErr
			}
		} else if selection.profileID == 0 || !isQuotaExhaustedError(callErr) {
			// profileID=0: 显式链已被清空;非额度错误:透传。二者都不改任务 failover 状态。
			return llm.Message{}, "", llm.Usage{}, callErr
		}
		transition, markErr := hooks.exhaust(selection, callErr)
		if markErr != nil {
			return llm.Message{}, "", llm.Usage{}, fmt.Errorf("mark profile quota exhausted after %v: %w", callErr, markErr)
		}
		if transition.Advanced && !transition.Stale && hooks.transition != nil {
			hooks.transition(selection, transition, callErr)
		}
		if !transition.Stale && transition.NextProfileID == nil {
			return llm.Message{}, "", llm.Usage{}, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: callErr}
		}
		// 没有任何输出交付给调用方,换下一个 profile 重放同一逻辑请求是安全的。
	}
}

func streamTaskLLM(ctx context.Context, taskID string, req llm.CompletionRequest, hooks taskLLMStreamHooks) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		for {
			selection, err := hooks.current()
			if err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
			committed := false
			var pending []llm.StreamEvent
			var streamErr error
			retries, backoffOf := sameProviderRetryPolicy(selection.retry)
			// 同 provider 安全窗口重试:committed 之前(还没向调用方交付任何输出)
			// 的瞬时失败可以原样重放,不会重复模型输出或工具执行。committed 之后、
			// ctx 取消、或确定性/额度错误则跳出,交给下方原有的透传/故障转移逻辑。
			for attempt := 0; ; attempt++ {
				committed = false
				pending = nil
				streamErr = nil
				for event, err := range selection.provider.Stream(ctx, req) {
					if err != nil {
						streamErr = err
						break
					}
					if !committed && !streamEventCommitsOutput(event) {
						pending = append(pending, event)
						continue
					}
					if !committed {
						for _, buffered := range pending {
							if !yield(buffered, nil) {
								return
							}
						}
						pending = nil
						committed = true
					}
					if !yield(event, nil) {
						return
					}
				}
				if streamErr != nil && !committed && ctx.Err() == nil &&
					attempt < retries && isRetryableStreamError(streamErr) {
					backoff := backoffOf(attempt)
					log.Printf("[task-llm] task %s 提交前流失败,%v 后同 provider 重试 (%d/%d): %v",
						taskID, backoff, attempt+1, retries, streamErr)
					if sleepCtx(ctx, backoff) {
						break // 退避期间 ctx 取消 → 停止重试
					}
					continue
				}
				break
			}
			if streamErr == nil {
				for _, buffered := range pending {
					if !yield(buffered, nil) {
						return
					}
				}
				if hooks.quotaOutcome != nil {
					hooks.quotaOutcome(nil)
				}
				return
			}
			if hooks.quotaOutcome != nil {
				hooks.quotaOutcome(streamErr)
			}
			// T4（X8）闸：role_policy lane 的额度/认证失败进 exhaust 分流（同
			// Complete 侧的修正——lane 游标此前被 profileID==0 挡成死代码）。
			// 任务链/绑定/全局路径维持原语义：只有额度错误推进。
			if selection.lanePolicy != nil {
				if _, switchable := classifyLaneFailure(streamErr); !switchable {
					for _, buffered := range pending {
						if !yield(buffered, nil) {
							return
						}
					}
					yield(llm.StreamEvent{}, streamErr)
					return
				}
			} else if selection.profileID == 0 || !isQuotaExhaustedError(streamErr) {
				// profileID=0 means the explicit chain was cleared while this stable task
				// bundle was still in use. Agent/global fallback errors follow the legacy
				// behavior and never mutate task failover state.
				for _, buffered := range pending {
					if !yield(buffered, nil) {
						return
					}
				}
				yield(llm.StreamEvent{}, streamErr)
				return
			}
			transition, markErr := hooks.exhaust(selection, streamErr)
			if markErr != nil {
				cause := fmt.Errorf("mark profile quota exhausted after %v: %w", streamErr, markErr)
				if committed {
					// Output may already have driven tool execution. Report the persistence
					// failure, but classify it as router-handled so the worker does not
					// replay the entire intent and duplicate those side effects.
					yield(llm.StreamEvent{}, &taskLLMError{taskID: taskID, cause: cause})
				} else {
					yield(llm.StreamEvent{}, cause)
				}
				return
			}
			if transition.Advanced && !transition.Stale && hooks.transition != nil {
				hooks.transition(selection, transition, streamErr)
			}
			if committed || (!transition.Stale && transition.NextProfileID == nil) {
				yield(llm.StreamEvent{}, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: streamErr})
				return
			}
			// No event reached the caller, so replaying the same logical request on
			// the next profile cannot duplicate model output or tool execution.
		}
	}
}

func streamEventCommitsOutput(event llm.StreamEvent) bool {
	switch event.Type {
	case llm.SETextDelta, llm.SEThinkingDelta, llm.SEToolInputJSON:
		return event.Text != ""
	case llm.SEToolUseStart, llm.SEMessageDelta, llm.SEMessageStop:
		return true
	default:
		return false
	}
}

// 提交前安全窗口内、对同一 provider 的【默认】重试次数。SDK 的 doStream 只重试建连
// 阶段(拿到 200 之前);流一旦开始,中途断流 / overloaded / 流内 429 等瞬时故障会直接
// 冒泡成 model_error,零重试。只要一个 token 都还没交给调用方(!committed),重放
// 完全相同的请求就不会重复模型输出或工具副作用,因此这里补一层同 provider 退避重试,
// 把这类抖动挡在意图整体重跑之前。可被 LLM 配置的重试覆盖/全局重试策略改写。
const sameProviderStreamRetries = 2

// sameProviderRetryBackoff 是第 attempt 次重试前的【默认】退避(0.5s、1s…,上限 4s),
// 与 SDK 的指数梯度同风格但封顶更小,避免拖住 worker 的收尾/取消响应。
// 以变量形式暴露,便于测试将退避置零。
var sameProviderRetryBackoff = func(attempt int) time.Duration {
	return min(500*time.Millisecond*(1<<attempt), 4*time.Second)
}

// sameProviderRetryPolicy 解析这次调用用哪套同 provider 重试参数:配置里设了次数就
// 用配置的(负数 = 关掉这层重试),设了间隔就把指数退避换成固定间隔,两者都没设时
// 与改可配之前逐字节一致。
func sameProviderRetryPolicy(r agent.RetryConfig) (retries int, backoff func(int) time.Duration) {
	retries, backoff = sameProviderStreamRetries, sameProviderRetryBackoff
	if r.StreamAttempts != 0 {
		retries = max(r.StreamAttempts, 0)
	}
	if r.StreamInterval > 0 {
		d := r.StreamInterval
		backoff = func(int) time.Duration { return d }
	}
	return retries, backoff
}

// isRetryableStreamError 判断「提交前的流失败」是否值得在同一 provider 上重放。
// 瞬时的传输中断 / 供应商过载 / 限流会自行恢复,可安全重试;而以下三类不重试:
//   - 额度耗尽:交给 profile 故障转移处理,别在这里白烧重试
//   - 上下文过长:相同请求重放也没用,交给 harness 的 reactive 压缩兜底
//   - 4xx 确定性拒绝(400/401/403/404/422):到哪个 provider 都一样会失败
func isRetryableStreamError(err error) bool {
	if err == nil {
		return false
	}
	if isQuotaExhaustedError(err) {
		return false
	}
	// 群组预算拒绝是平台自己的确定性失败（C2）：预算不会在毫秒级退避窗口内
	// 回来，同 provider 重试只会把同一笔预扣打满拒绝计数。交给上层按
	// 「连续拒绝」处理（预算僵尸闸），这里不做无意义的重试。
	if llmrec.IsGroupQuotaMessage(err.Error()) {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "too long") || strings.Contains(s, "context length") ||
		strings.Contains(s, "context_length") || strings.Contains(s, "maximum context") ||
		strings.Contains(s, "status 413") {
		return false
	}
	for _, code := range []string{"status 400", "status 401", "status 403", "status 404", "status 422"} {
		if strings.Contains(s, code) {
			return false
		}
	}
	// 其余(传输 reset/EOF/timeout、408/429/5xx、流内 error 事件如 anthropic
	// overloaded_error 等)一律视为瞬时,允许重试。
	return true
}

// CompactionWindow mirrors current()'s precedence so the context window always
// matches the provider the role will actually stream on.
func (r *taskLLMRuntime) CompactionWindow() int {
	if _, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		return cfg.CompactionWindow()
	}
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	chain, err := r.s.m.pg.TaskLLMProfiles(taskNum)
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	if len(chain) == 0 {
		if _, cfg, ok := r.s.globalProvider(); ok {
			return cfg.CompactionWindow()
		}
		return (agent.Config{}).CompactionWindow()
	}
	minimum := 0
	for _, entry := range chain {
		if cfg, ok := r.s.loadProfileConfig(entry.ProfileID); ok {
			window := cfg.CompactionWindow()
			if minimum == 0 || window < minimum {
				minimum = window
			}
		}
	}
	if minimum == 0 {
		return (agent.Config{}).CompactionWindow()
	}
	return minimum
}

// agentBindingProvider resolves the profile a role is explicitly bound to
// (agents.llm_profile_id) — the highest-precedence level for task agents. ok=false
// when the role has no binding or the bound profile no longer builds, so callers
// fall through to the task chain. A bound profile stays exclusive unless
// llm_pool_bind_fallback is on, which is what poolForBinding encodes.
func (s *Server) agentBindingProvider(agentKey string) (llm.Provider, agent.Config, bool) {
	id := s.effectiveProfileForAgent(agentKey, nil)
	if id == nil {
		return nil, agent.Config{}, false
	}
	prov, cfg, ok := s.providerForProfile(*id)
	if !ok {
		return nil, agent.Config{}, false
	}
	return s.poolForBinding(*id, prov, cfg), cfg, true
}

// globalProvider returns the process-wide provider (persisted active profile or
// environment config) — the last resort once a role has neither a binding nor a
// task chain.
func (s *Server) globalProvider() (llm.Provider, agent.Config, bool) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if !s.llmOn || s.llmProv == nil {
		return nil, agent.Config{}, false
	}
	return s.llmProv, s.llmCfg, true
}

// taskRuntimeAvailable reports whether every listed role can resolve a provider
// under the runtime precedence in current(): the role's own binding first, then
// the task chain, then global. An exhausted chain is a hard stop for unbound
// roles rather than a silent fall through to global — same as current().
func (s *Server) taskRuntimeAvailable(t *Task, agentKeys ...string) bool {
	if t == nil || len(agentKeys) == 0 {
		return false
	}
	state := t.llmStateSnapshot()
	unboundReady := false
	if len(state.ProfileIDs) > 0 {
		if state.ActiveID != nil {
			_, _, unboundReady = s.providerForProfile(*state.ActiveID)
		}
	} else {
		_, _, unboundReady = s.globalProvider()
	}
	for _, key := range agentKeys {
		if _, _, ok := s.agentBindingProvider(key); ok {
			continue
		}
		if !unboundReady {
			return false
		}
	}
	return true
}

func (s *Server) invalidateTaskAgents() {
	s.taskAgentMu.Lock()
	s.taskAgents = map[string]*taskAgentBundle{}
	s.taskAgentMu.Unlock()
}

// ---------- 按任务类别的 worker 纪律段（方案 v4 §3-C2）----------
//
// 任务 14 实锤：goal 文本写了「严禁渗透，只做资产收集」，但通用 worker 提示词没有
// 收集纪律，worker 跑着跑着就开始对登录接口伪造 token 做漏洞验证——goal 约束只在
// 任务文本里，worker 的系统提示词（每次 run 重新拼、永不入 compaction）里没有结构
// 性支撑。类别纪律段就是那个支撑：任务绑「资产收集」类别 ⇒ 每轮 worker 的系统提示
// 词尾部追加收集纪律。其它类别不追加（渗透/验证任务沿用通用纪律，一字不动）。

// workerReconDiscipline 是「资产收集」类别的收集纪律段正文。
//
// 首行带 \n\n：与 constraintBlock 同一套追加法（拼在系统提示词尾部）。
const workerReconDiscipline = "\n\n【收集纪律（本任务是「资产收集」类，最高优先级）】\n" +
	"- **只收集，不利用**：禁止 sqlmap/nuclei/hydra/msf/metasploit 等利用类动作，禁止口令爆破、" +
	"payload 注入、伪造 token/cookie、反弹 shell——一切验证/利用语义的动作都不做。\n" +
	"- **发现即入库**：每个新发现（子域/IP/服务/端点/指纹）立即 insert_assets 结构化入库，" +
	"来源（被动情报源/字典枚举/端口扫描/内容提取）与置信度如实标注；禁止只在文字总结里记发现——" +
	"没入库 = 没发生。入库前先 list_assets 查重，不产生重复资产。\n" +
	"- **被动优先**：被动源（证书透明/搜索引擎/公开档案/测绘反查）没榨干之前不发起任何主动探测；" +
	"主动动作一次只对一个目标、限速进行，遇 429/封锁退避等待，绝不加倍重试。\n" +
	"- **每轮以 insert_assets 为主要产出**：收工前先盘点本轮发现全部入库，再按通用纪律写 record_fact " +
	"（含否定结论）；发现疑似漏洞只写 record_fact 交规划者，**不调 report_finding、不验证**。\n" +
	"- **范围外只记录不探测**：任务范围外的资产登记时如实标注，不解析、不访问、不枚举。\n" +
	"- **指纹不确定标 uncertain**：一切结论必须有工具原始输出为证据，禁止编造。"

// workerCategoryDiscipline 按任务类别名返回要追加进 worker 系统提示词的纪律段。
//
// 纯函数（无 IO、无 LLM），表驱动单测钉住：资产收集 → 纪律段；其它类别/未分类 → ""。
// 类别名按 nkey 口径比较（折叠空白+小写，db.SameTaskCategoryName），与 task_categories
// 唯一键同一口径——用户改名「资产收集」为「资产收集 」不影响判定，改成别的名字则
// 是显式选择、纪律随之不注入。
func workerCategoryDiscipline(categoryName string) string {
	if db.SameTaskCategoryName(categoryName, db.TaskCategoryAssetCollection) {
		return workerReconDiscipline
	}
	// 偏锋探索（EDGE E4）：偏锋任务的 worker 纪律段——偏锋假设由 edge_dispatch
	// 下发（带溯因三件套），worker 领到后的执行纪律是「按 prediction 采集、
	// 对照 falsifier 下三选一结论」。与资产收集类别一样是结构性约束：goal 文本
	// 拦不住的事（证伪被当失败、顺手改道）由提示词结构兜住。
	if db.SameTaskCategoryName(categoryName, db.TaskCategoryEdgeExploration) {
		return workerEdgeDiscipline
	}
	return ""
}

// workerEdgeDiscipline 是「偏锋探索」类别任务的 worker 纪律段（EDGE E4）。
const workerEdgeDiscipline = `

## 偏锋探索纪律（本任务是方法论驱动的偏锋线）

- 你领到的意图是偏锋假设的验证任务：intent payload 里有 prediction（期待观察到什么）与 edge_falsifier（看到什么算这条假设被反驳）。执行时先采集对照 prediction，结论时明确判定「证实 / 证伪 / 无法判定」三选一，不许含糊。
- 结论无论正负都写回：record_fact 的 confidence 口径照旧（observed=直接看到，inferred=据现象推断）；**假设被证伪是有效产出，不是失败**——格点判据靠正负结论推进。
- 你不做超出本假设范围的自由探索；发现顺手线索时写成 fact（供下一轮偏锋选题），不自行改道。
`

// workerCategoryDisciplineOf returns the per-run resolver handed to the worker:
// it reads the task's LIVE category name each run (lifecycleMu-guarded), so
// re-categorizing a running task via SetTaskCategory re-targets the next intent
// without rebuilding the agent bundle.
func (s *Server) workerCategoryDisciplineOf(t *Task) func() string {
	return func() string {
		return workerCategoryDiscipline(t.lifecycleSnapshot().CategoryName)
	}
}

func (s *Server) agentsForTask(t *Task) *taskAgentBundle {
	s.taskAgentMu.Lock()
	defer s.taskAgentMu.Unlock()
	if bundle := s.taskAgents[t.ID]; bundle != nil {
		return bundle
	}
	goalRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "goals"}
	plannerRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "planner"}
	workerRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "worker"}
	mainRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "mainagent"}
	tx := transcript.NewStore(filepath.Join(s.m.dir, "transcripts"))
	// 执行档位窗口帽（0.15.17）：resolver 每轮现取——Simple 难度 256K 帽即时生效，
	// 切档不改 system/tools（缓存纪律）。
	taskIDInt, _ := strconv.ParseInt(t.ID, 10, 64)
	profileWindow := func(base int) int { return agent.ClampCompactionWindow(taskIDInt, base) }
	window := profileWindow(workerRuntime.CompactionWindow())
	wk := agent.NewWorker(workerRuntime, "task-router", s.m.dir, tx, window, s.agentMaxTurns("worker"))
	wk.SetFindingRecorder(s.evidenceStore())
	wk.SetCompactionWindowResolver(func() int { return profileWindow(workerRuntime.CompactionWindow()) })
	wk.SetNonStreaming(workerRuntime.nonStreaming) // 按任务当前激活 profile 的流式开关(每轮读)
	wk.SetMaxTokens(workerRuntime.maxTokens)       // 同上,输出上限也跟随当前激活 profile
	wk.SetNoaEnabled(s.m.NoaCompactionEnabled)     // 实验功能:noa 上下文压缩(平台级开关,每 run 读)
	wk.SetRunTimeout(time.Duration(s.agentRunSeconds("worker")) * time.Second)
	wk.SetProxy(s.m.ProxyAddr(), s.m.ProxyCACert())
	// A-01 一期：worker 代理环境校验失败 → 审计链留痕（拒绝本身已在 worker 侧
	// 生效，这里补「哪个任务、为什么」的对账记录；审计失败不回传——拒绝不依赖审计）。
	wk.SetEgressAudit(func(taskID int64, action, reason string) {
		payload, _ := json.Marshal(map[string]any{"task_id": taskID})
		if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
			Actor: "worker", ToolName: "worker", Action: action,
			Reason:  reason,
			Payload: payload,
		}); err != nil {
			log.Printf("[audit] 代理环境违规审计写入失败（拒绝已生效，忽略）task=%d: %v", taskID, err)
		}
	})
	wk.SetWebSearch(s.webSearchFor("worker"))
	wk.SetConstraintInject(s.constraintInjectWorker)          // 操作约束注入 worker(可配置,默认开)
	wk.SetCategoryDiscipline(s.workerCategoryDisciplineOf(t)) // 任务类别纪律段(资产收集类追加,每轮读)
	pl := agent.NewPlanner(plannerRuntime, "task-router", s.m.dir, tx, profileWindow(plannerRuntime.CompactionWindow()), s.agentMaxTurns("planner"))
	pl.SetFindingRecorder(s.evidenceStore())
	pl.SetCompactionWindowResolver(func() int { return profileWindow(plannerRuntime.CompactionWindow()) })
	pl.SetNonStreaming(plannerRuntime.nonStreaming)
	pl.SetMaxTokens(plannerRuntime.maxTokens)
	pl.SetNoaEnabled(s.m.NoaCompactionEnabled) // 实验功能:noa 上下文压缩(平台级开关,每 run 读)
	pl.SetKillWork(s.engine.KillWork)
	pl.SetSteerWork(s.engine.SteerWork)
	pl.SetMarkGoalUnreachable(func(gid int64, reason string) error {
		c := s.exceptionCenter()
		if c == nil {
			return fmt.Errorf("异常中心未装配")
		}
		return c.RaiseGoalUnreachable(t, gid, reason)
	})
	pl.SetProxy(s.m.ProxyAddr(), s.m.ProxyCACert())
	pl.SetWebSearch(s.webSearchFor("planner"))
	pl.SetConstraintInject(s.constraintInjectPlanner) // 操作约束注入 planner(可配置,默认开)
	// cold-digest §7: 冷节点后台压缩。引擎经权威解析器实际驱动的就是这套 per-task planner
	// (agentsForTask),Compactor 必须接在这里。走任务路由的 planner provider(§4:与 agent
	// 同模型,随任务 LLM 链解析),压缩用 Complete 一次性生成 body。
	pl.SetCompactor(agent.NewCompactor(plannerRuntime, "task-router"))
	main := agent.NewMainAgent(mainRuntime, "task-router", s.m.dir, tx, mainRuntime.CompactionWindow(), s.agentMaxTurns("mainagent"))
	main.SetFindingRecorder(s.evidenceStore())
	// 0.15.13：主 agent 补挂任务 guard hook——基线预检/短路表/拦截规则/审计链
	// 此前只盖 worker 与 chat，主 agent 带 Bash/Write 却全部绕过（SoD 覆盖边界
	// 文档留档的最大缺口）。
	// SEC-01（A-03 第一批，0.15.95）：guard 外再套 SoD 链（WrapHookRunner；链未
	// 安装时原样返回）——mainagent 的工具调用与 worker 同链同凭证口径。
	if t.Guard != nil {
		main.SetGuardProvider(func(int64) harness.HookRunner { return WrapHookRunner(t.Guard.Hooks()) })
	}
	// P4 fact 三态：mainagent lane 是复核槽位（异层——facts 由 worker 产出，复核
	// 决不落在产出者手里）。转移本体是 db.SetFactState 的确定性层。
	if store := t.Store; store != nil {
		main.SetFactStateReviewer(func(factID int64, state, reason, reviewer string) error {
			return store.SetFactState(factID, state, reason, reviewer)
		})
	}
	main.SetCompactionWindowResolver(func() int { return profileWindow(mainRuntime.CompactionWindow()) })
	main.SetNonStreaming(mainRuntime.nonStreaming)
	main.SetMaxTokens(mainRuntime.maxTokens)
	main.SetNoaEnabled(s.m.NoaCompactionEnabled) // 实验功能:noa 上下文压缩(平台级开关,每 run 读)
	main.SetProxy(s.m.ProxyAddr(), s.m.ProxyCACert())
	main.SetWebSearch(s.webSearchFor("mainagent"))
	main.SetSteerWork(s.engine.SteerWork) // steer_work：人对运行中 work 实时纠偏
	bundle := &taskAgentBundle{
		runtime: goalRuntime, plannerRuntime: plannerRuntime, workerRuntime: workerRuntime,
		mainRuntime: mainRuntime, pl: pl, wk: wk, main: main,
	}
	s.taskAgents[t.ID] = bundle
	return bundle
}

func (s *Server) syncTaskLLMState(pt *db.Task) {
	if pt == nil {
		return
	}
	id := fmt.Sprintf("%d", pt.ID)
	s.m.mu.Lock()
	if task := s.m.tasks[id]; task != nil {
		task.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision, pt.LLMFailoverState, pt.LLMFailoverReason)
	}
	s.m.mu.Unlock()
}

func (s *Server) emitTaskLLMTransition(t *Task, transition db.TaskLLMTransition, cause error) {
	if t == nil {
		return
	}
	previous := s.llmAuditProfile(transition.PreviousProfileID)
	var next *llmAuditProfile
	if transition.NextProfileID != nil {
		next = s.llmAuditProfile(*transition.NextProfileID)
	}
	mode := "automatic"
	kind := "llm_switch"
	summary := fmt.Sprintf("%s 额度不足", llmAuditProfileLabel(previous))
	if transition.NextProfileID != nil {
		summary += fmt.Sprintf("，后续调用切换到 %s", llmAuditProfileLabel(next))
	} else {
		mode = "exhausted"
		kind = "llm_failover"
		summary += "，配置链已耗尽"
	}
	metadata, _ := json.Marshal(llmActivityMetadata{LLMTransition: llmTransitionAudit{
		Mode: mode, Reason: cause.Error(), Previous: previous, Next: next,
	}})
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: kind, IsError: transition.ChainExhausted, Summary: summary, Detail: cause.Error(), Metadata: metadata})
	log.Printf("[llm-failover] task %s: %s", t.ID, summary)
}

func (s *Server) llmAuditProfile(id int64) *llmAuditProfile {
	if id <= 0 || s.m == nil || s.m.pg == nil {
		return nil
	}
	p, err := s.m.pg.ProfileByID(id)
	if err != nil || p == nil {
		return &llmAuditProfile{ID: id, Name: fmt.Sprintf("配置 #%d", id)}
	}
	return &llmAuditProfile{ID: p.ID, Name: p.Name, Format: p.Format, Model: p.Model}
}

func llmAuditProfileLabel(profile *llmAuditProfile) string {
	if profile == nil {
		return "默认配置"
	}
	name := profile.Name
	if name == "" {
		name = fmt.Sprintf("配置 #%d", profile.ID)
	}
	detail := []string{}
	if profile.Format != "" {
		detail = append(detail, profile.Format)
	}
	if profile.Model != "" {
		detail = append(detail, profile.Model)
	}
	if len(detail) == 0 {
		return name
	}
	return fmt.Sprintf("%s（%s）", name, strings.Join(detail, " / "))
}

func sameOptionalID(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s *Server) emitManualTaskLLMSwitch(t *Task, previousID, nextID *int64) db.Activity {
	previous := (*llmAuditProfile)(nil)
	next := (*llmAuditProfile)(nil)
	if previousID != nil {
		previous = s.llmAuditProfile(*previousID)
	}
	if nextID != nil {
		next = s.llmAuditProfile(*nextID)
	}
	summary := fmt.Sprintf("用户手动将任务 LLM 从 %s 切换到 %s", llmAuditProfileLabel(previous), llmAuditProfileLabel(next))
	metadata, _ := json.Marshal(llmActivityMetadata{LLMTransition: llmTransitionAudit{
		Mode: "manual", Reason: "用户手动切换任务 LLM", Previous: previous, Next: next,
	}})
	return s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "llm_switch", Summary: summary, Detail: summary, Metadata: metadata})
}
