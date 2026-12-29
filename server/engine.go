package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/jackc/pgx/v5/pgconn"
)

// isFKViolation reports whether err is a Postgres foreign-key violation (SQLSTATE
// 23503) — e.g. an activity insert whose exploration_id has no parent row.
func isFKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// dropReason classifies why an activity write was dropped, so the log can be
// grouped/analysed by cause rather than by raw error text.
func dropReason(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23503":
			return "fk_violation(23503,父exploration不存在)"
		case "23505":
			return "unique_violation(23505)"
		default:
			return "pg_error(" + pgErr.Code + ")"
		}
	}
	return "write_error"
}

// bumpDrop increments and returns the running count of dropped (unpersistable)
// activity records for a task. Concurrent planner + worker emits race here, so the
// counter is an atomic behind sync.Map. The count in the log shows loss scale at a
// glance instead of forcing a grep-and-count.
func (e *Engine) bumpDrop(taskID string) int64 {
	v, _ := e.dropCnt.LoadOrStore(taskID, new(int64))
	return atomic.AddInt64(v.(*int64), 1)
}

// preview collapses newlines and trims s to a short rune-safe snippet for one-line
// log output (avoids dumping a multi-KB summary/detail into the log).
func preview(s string, n int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

// model_error（provider/API 故障：LLM 层瞬时重试耗尽，或流已开始后中途断流）
// 收场的 work 不是「试过没做完」也不是真失败，而是外部抖动。默认把它当永久
// blocked 会白丢一条意图，所以这里对该终态额外重跑几次，每次之间退避一下，给
// provider 恢复的时间；重试期间若被暂停/终止/取消则立即让位给对应分支处理。
const (
	modelErrorRetries      = 2               // model_error 收场后额外重试的次数
	modelErrorRetryBackoff = 3 * time.Second // 每次重试前的退避
	workControlWaitTimeout = 30 * time.Second
	steerMsgMaxRunes       = 2000
	steerQueueMax          = 10
)

// KillSettleGrace is how long a killed work is given to land its conclusions
// before the run is torn down. A hard cancel loses whatever the agent had in
// context but had not yet written back (see the wrap-up semantics in
// agent/wrapup.go): the SDK only enters its settlement phase when a *budget*
// is exhausted — a cancelled parent context is an immediate abort with no
// write-back window at all. So a kill first hands the worker a settle prompt
// and only cancels once this grace has passed.
//
// 宽限期是【有界】的：到期必取消，一次 kill 最多让这条 work 多活这么久。
const KillSettleGrace = 30 * time.Second

// killSettlePrompt is the notice a killed work receives so it writes back what
// it already found instead of dropping it on the floor. 它只对【本次执行】有意
// 义（所以不落库：落库会在下一次重跑时变成一条过期的「即将终止」）。
const killSettlePrompt = "【收尾通知】本次执行即将终止。请立即把已经确认的事实、资产与漏洞写回" +
	"（report_finding / insert_assets / record_fact），不要启动新的探测或新的命令。"

// steerPayloadKind marks the durable nodes that carry steering messages. The
// graph's other hint nodes are human/strategic hints; they must never be
// mistaken for a steering message (and vice versa).
const steerPayloadKind = "steer"

// 投递模式（0.15.16）：steer=PreToolUse 边界（下一个动作不执行、立即改道），
// follow_up=Stop 收场边界（本轮自然结束时注入）。落库副本带 mode，重放按
// 各自通道回队。
const (
	steerModeSteer    = "steer"
	steerModeFollowUp = "follow_up"
	// steerModeBargeIn 是打断档（D-13-W3）：ControlWork("cancel") 停掉当前意图后
	// 立即派新——与其余两档共享 hint 节点持久化与 append-only 历史。
	steerModeBargeIn = "barge_in"
	// bargeInQueueMax 是 barge_in 的独立容量（满则明确拒绝，不静默丢）。
	bargeInQueueMax = 5
)

// steerScanLimit bounds how many hint nodes one steering read walks. Hints are
// few (the planner itself reads 50), so the bound keeps a pathological graph
// from turning a single delivery into an unbounded scan.
const steerScanLimit = 200

var errWorkControlConflict = errors.New("work control conflict")

// retryableWorkerModelError excludes errors already handled by the task router.
// In particular, a quota error after partial streaming advances the task cursor
// for the next LLM call but must not replay this whole intent on the backup.
func retryableWorkerModelError(reason harness.TerminalReason, err error) bool {
	return reason == harness.ReasonModelError && !isTaskLLMRuntimeError(err)
}

// Engine drives the event-driven exploration loop with real LLM agents
// (docs §4.3/§4.4): on asset/exploration-graph change (debounced) it wakes the
// planner, which reads the route, queries assets, judges goals and emits intents;
// N concurrent work agents claim intents and execute them. There is no
// simulation mode — an LLM provider is required. The planner/worker can be
// (re)installed at runtime (LLM configured from the UI); the loops always run
// but idle until an LLM is set.
type Engine struct {
	m        *Manager
	debounce time.Duration

	// workerIdleFallback 是 worker 空闲兜底轮询间隔（D-06，默认 30s，<=0 时
	// workerLoop 取默认）。生产零值=默认；测试注入短间隔驱动兜底路径。
	workerIdleFallback time.Duration

	// intentBreakers 是意图派发熔断表（D-09-W1，键=意图 id，零值可用）。cfg
	// 默认 3 连败/10 分钟/半开 1 次；测试可注入短时长驱动半开路径。
	intentBreakers IntentBreakers

	// vetoServer 是 Veto exporter 的宿主引用（0.15.32）：engine 在 Server 之下
	// 装配、不能反向 import，由 server.New 在装配期回填；nil = exporter 不跑。
	vetoServer *Server

	bc *Broadcaster // live activity pub/sub (SSE)

	// ActivityMirror / ClaimMirror 是总控会话播报的注入点（server/session_task_mirror.go）：
	// emitActivity / 认领点在主链路旁 best-effort 调用，nil = 未装配（测试、无会话形态）。
	// 为什么做成字段而不是直接 import：Engine 在 Server 之下装配，回调由 New() 注入，
	// 引擎侧不感知会话形态 —— 与 toolTableFallback（db 层注入回调）同一套手法。
	ActivityMirror func(taskID string, r db.Activity)
	ClaimMirror    func(taskID, workerKey string, intentID int64, summary string)
	// LegacyDistiller 是 P5 传承图的终局蒸馏回调（server/legacy.go）：任务 done 的
	// 三处终局点旁 best-effort 异步调用，nil = 未装配。与 freezeReplayCorpus 同点
	// 同款一次性可重入语义（legacyDistilled 记账在 Server 侧）。
	LegacyDistiller func(t *Task)
	// OnLLMQuotaExhausted 是「模型链耗尽 → 任务自动暂停」的宿主落点（v0.10.1，
	// 用户拍板：额度用完 ⇒ 自动暂停等人手工恢复，不许在额度死态下收尾成
	// 「已完成」）。engine 侧只判定与播报（noteLLMQuotaExhausted），暂停动作
	// 走 server 的人工暂停同一条控制链。nil = 未装配（测试）。
	OnLLMQuotaExhausted func(taskID string)
	// OnLLMQuotaExhaustedSync 是 settleTask 额度拦截分支的同步自动暂停落点：
	// 与异步 OnLLMQuotaExhausted 共用宿主暂停控制链，但必须等暂停落库返回后才
	// 允许清 settling，避免异步窗口内 planner/worker 与收尾双跑。nil = 未装配
	//（测试/旧装配；settleTask 回退旧异步口径）。由 installRuntimeDeps 接线。
	OnLLMQuotaExhaustedSync func(taskID string) error
	// setTerminalStatusGuardedFn 是终态 CAS 落库的注入点（生产恒 nil ⇒ 走
	// m.SetTaskStatusGuarded）；单测注入写入失败以钉住 settleTask 的 fail-closed 行为。
	setTerminalStatusGuardedFn func(id, status string) (bool, error)
	// OnNoProgressStall 是「无有效产出窗口达标 → 任务自动暂停」的宿主落点
	// （0.18.51）：只暂停、绝不写 done/timeout，恢复走人工 resume。engine 侧
	// 只判定与播报，暂停动作由宿主走既有自动暂停控制链。nil = 未装配（测试）。
	OnNoProgressStall func(taskID string)
	// quotaPausedOnce 记「本任务已因额度耗尽暂停过」——同一轮耗尽风暴里多个
	// worker 同时撞墙只触发一次暂停；Resume 时清除，下次耗尽再触发。
	quotaPausedOnce sync.Map
	// drainDoneNotified 记「软截止收尾完成已播报过」（0.15.55）：软截止的完成
	// 判据是意图清零——清零播报一次；软截止状态翻转时清除，下一轮可再播报。
	drainDoneNotified sync.Map
	// DenialWatcher 是 B6 升级路径的观察者（server/denial_escalation.go）：
	// 工具调用被拒（「Blocked by hook」）时回调 (taskID, toolName, denialMessage,
	// intentID)。intentID = 被拒调用所属的意图 id（0 = 未知）——宿主据此只阻断
	// 那一条意图，不牵连同任务的其它在跑意图。nil = 不观察。宿主（NewServer）装配。
	DenialWatcher func(taskID, toolName, denialMessage string, intentID int64)
	// ToolSuccessWatcher 是 B6 计数的清零观察者（C-ESC-1）：工具调用成功后回调
	// (taskID, toolName, intentID)，宿主清掉该 (task, tool, intent) 的连续拒绝计数。
	// nil = 不观察。宿主（NewServer）装配。
	ToolSuccessWatcher func(taskID, toolName string, intentID int64)
	// GapOpener 是 F4 空缺驱动唤醒的宿主落点（server/gapwake.go）：F2 矛盾检测
	// 记 evidence/path 类空缺时回调宿主（宿主做去重入库 + authorization 以外的
	// 定向唤醒）。nil = 只播报不开空缺（测试形态）。宿主（NewServer）装配。
	GapOpener func(taskID int64, kind, detail string)
	// AuditSummary 是 v4.1 收尾审计报告的回调（server/auditor_report.go）：
	// 任务落终态（done/failed/timeout/cancelled）时 best-effort 调用，
	// 产出《本任务操作审计摘要》播报到绑定会话 + 落审计页。nil = 不产出。
	AuditSummary func(t *Task)

	// ARCH-3.3 终态渲染闭环：按任务号原子去重（value = 首次终态原因），
	// 同一任务只生成一次报告/证据包/无头渲染；finalizationRenderFn 仅在测试中
	// 注入确定性渲染器，生产恒 nil（走 renderpipeline.PlaywrightRenderer.RenderHTML）。
	finalizationExports  sync.Map // taskID -> terminal reason
	finalizationRenderFn func(ctx context.Context, page []byte) ([]byte, error)

	// C4 停滞闸：per-task 的零产出意图计数与收尾评估状态（进程内；重启即清，
	// 计数从新任务的实际行为重新累积）。
	// D2 三门收敛：任务级「最近结论物入账」时刻 + 意图延期计数（软着陆）。
	lastConclusionAt map[string]time.Time
	intentExtends    map[string]int
	drained          map[string]bool
	stagnationMu     sync.Mutex
	stagnation       map[string]*taskStagnation
	// progressNow 是可注入时钟（nil = time.Now），测试驱动无进展窗口的分钟维度。
	progressNow func() time.Time

	// intentOps 是 per-task 的意图转换互斥锁（方案 v9.2 §3.5-F2）：串行化引擎
	// 内部的终态落库（worker finalize）与延期/治理转换（D1 延期、监督者
	// intent_extend/intent_stop）。TryLock 语义：抢不到 = 有转换在飞，调用方
	// 按冲突处理（extend 放弃本轮 / finalize 幂等读回）。控制面（暂停/重跑等）
	// 不持锁，仍由 CAS（CompareAndSetIntentState）守住状态边界。
	intentOps sync.Map // taskID -> *sync.Mutex

	started  sync.Map // taskID -> bool, so Run is idempotent per task
	lastAct  sync.Map // taskID -> int64 unix, last planner/worker activity (heartbeat)
	wakeStat sync.Map // taskID -> *wakeCounter, M2 唤醒计次（观测面，进程内；重启归零）
	llmCalls sync.Map // taskID -> *int64, actual planner/worker/main-agent LLM calls
	paused   sync.Map // taskID -> bool, user-paused (planner + workers idle but loops alive)
	deleting sync.Map // taskID -> bool, delete barrier (no new task-owned writes)
	dropCnt  sync.Map // taskID -> *int64, running count of dropped (unpersistable) activity records

	// deleteMu makes installing the delete barrier atomic with registering a new
	// task operation. Once BeginDelete returns, every admitted writer is reflected
	// in inflight and every later writer is rejected.
	deleteMu sync.RWMutex

	// Every long-lived task goroutine (planner, workers and deadline coordinator)
	// runs under one task-scoped context. Successful deletion cancels that context,
	// waits for all goroutines, then releases every task-level Engine reference.
	runtimeMu sync.Mutex
	runtimes  map[string]*taskRuntime

	// per-task execution context: each planner.Plan / worker.Execute runs under it,
	// so pausing can CANCEL an in-flight run (not just skip the next one). Recreated
	// on resume since cancelling is one-shot. Every cancellation carries a named
	// cause so the activity trace can identify the initiating control path.
	execMu     sync.Mutex
	execCancel map[string]context.CancelCauseFunc
	execCtx    map[string]context.Context

	// Per-work control lets the planner kill a worker and lets the UI pause/cancel
	// one intent without pausing the whole task. The done channel closes only after
	// runWorkerStep has stopped writing and committed its final state.
	workMu sync.Mutex
	work   map[int64]*workExecution

	// steerBox queues planner course-corrections for a running work (keyed by intent
	// id). The worker's PreToolUse hook drains it before its next tool call and hands
	// the message to the model (blocking that call) so it re-plans — no kill needed.
	steerMu     sync.Mutex
	steerBox    map[int64][]string
	followUpBox map[int64][]string // 0.15.16：排队档——run 自然收场边界注入（Stop 钩子）
	bargeInBox  map[int64][]string // D-13-W3：打断档——cancel 后派新（独占队列，容量 5）

	// taskAutoScalers 是 0.15.17 执行档位的 per-task 自动缩放器（settings 门控，
	// 默认 off；开启后 planner 轮界评估升降档）。
	taskAutoScalers sync.Map // taskID(int64) -> *agent.AutoScaler

	// killSettleGrace is the grace a killed work gets to land its conclusions
	// before it is torn down. Defaults to KillSettleGrace; tests shorten it.
	killSettleGrace time.Duration

	plannerRound sync.Map // taskID -> int, planner round counter (for UI round separators)

	// strategyProvider 是「给 planner 注入策略摘要」的宿主侧回调（装配一次，全局共用）。
	//
	// 为什么存成字段而不是每次现造：provider 是无状态闭包，装一次即可；每次现造
	// 会让 planner.strategyContext 每轮被改写一次。
	strategyProvider func(taskID int64) string
	// ownerProvider 是「给 planner 注入 Owner 偏好子集」的宿主侧回调（J-01，
	// 0.15.219，与 strategyProvider 同一装配纪律：无状态闭包装一次全局共用）。
	ownerProvider func(taskID int64) string
	// strategyWired 记住「这个 planner 已经装过策略上下文回调」（planner 指针 -> struct{}）。
	//
	// 为什么记：planner.strategyContext 是普通字段，每写一次就是一次写；与超时
	// 收尾那一轮（另一个 goroutine 读同一字段）并发时构成数据竞争。装一次就够
	// ⇒ 每个 planner 只写一次。
	strategyWired sync.Map

	// replayFrozen 记住「这个任务的重放语料已冻结」（任务 id -> struct{}）。
	//
	// 为什么要有这层记账：任务进终态后 worker 循环仍在空转（每秒一轮），没有它
	// 就会每秒重算一次资产签名 + usage + findings ⇒ 白烧数据库。冻结本身是幂等的
	// （ON CONFLICT DO NOTHING），这里只是省掉重复劳动。
	replayFrozen sync.Map

	// 任务级超时(见 docs/任务级超时与收尾设计.md):
	settling     sync.Map // taskID -> bool, 任务已进入收尾时序(停止派/领新意图)
	deadline     sync.Map // taskID -> int64 unix, 绝对截止时刻(首次运行时盖章;0/缺省=不限)
	stamped      sync.Map // taskID -> bool, first_run_at 是否已盖章(本进程内只盖一次)
	inflight     sync.Map // taskID -> *int64, 在跑的 planner.Plan + worker.Execute 计数(用于 drain)
	coordStarted sync.Map // taskID -> bool, deadline 协调器是否已启动(Run/reload 去重)

	// resolvePtr 持有任务路由解析器（server 侧 Set*Resolver 注入）。0.15.21 竞态
	// 修复：restoreTaskRuntimes 会在 New() 期间就拉起 planner/worker goroutine 并发
	// 读解析器，而 Set*Resolver（测试换桩/运行时重装）可能在其后发生——裸字段读写
	// 是数据竞态（-race 实锤）。原子指针让「注入晚于读」从时序约定变成结构保证。
	// nil,nil 语义：该任务刻意不可用（例如 failover 链耗尽）——无全局对兜底。
	resolvePtr atomic.Pointer[agentResolver]
	// readiness reports whether a global LLM provider is configured — the signal behind
	// Ready()/the llm_configured indicator. Wired once at startup; nil → not ready.
	readiness func() bool

	// ---------- 群组闸门（任务大厅）----------
	//
	// 三个回调都由 server 侧注入（默认实现见 NewEngine）：判据（群成员能不能用、
	// 组内上限、额度状态）属于 server 侧的数据层，engine 自己不查群组表，
	// 只问「这次能不能认领」。
	//
	// GroupConcurrencyLimit 报某个 task 所属群组的并发上限；ok=false 表示这个 task
	// 没有群组 —— 平台的绝大多数任务都没有大厅 ⇒ 没有组内闸门 ⇒ 认领路径与从前
	// 一模一样。
	GroupConcurrencyLimit func(taskID int64) (int, bool)
	// GroupRunningIntents 报某个 task 当前有多少个 intent 在执行（state='running'）。
	// 它是组内并发上限的分母：一个群 = 一个 task = 一张探索图。
	GroupRunningIntents func(taskID int64) (int, error)
	// GroupDispatcherClaimable 判定当前 worker 是否应把这次认领让给 auto（分发者）。
	// 返回 true = 让位（本次不认领）；false = 正常参与。
	GroupDispatcherClaimable func(taskID int64, worker string) bool

	// WorkerCapabilitySource 是 worker 静态能力清单的注入点（D-04-W2，0.15.134）：
	// 返回该 worker 在该任务上声明的能力词（规范四词 recon/exploit/verify/general，
	// 词表基座是 db.NormalizeIntentKind，注册入口会归一）。nil = 全部 worker 不注册
	// ——claimNext 无注册全放行，行为与从前完全一致（默认零变化）。能力是宿主
	// 装配的静态声明，不是模型可写面；清单按任务注入（worker 名跨任务重编，
	// 注册表按任务作用域，见 db/schema_worker_capabilities.sql 键设计说明）。
	WorkerCapabilitySource func(t *Task, workerName string) []string
}

type taskRuntime struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type workExecution struct {
	cancel context.CancelCauseFunc
	done   chan error
	action string // user action: pause | cancel
	// task is the task this work belongs to. It is nil for a handle that is not
	// backed by a running worker: there is nobody to settle and nowhere to persist.
	task *Task
	// finished is closed once the worker returned. A pending kill grace waits on
	// it, so a work that settled on its own is never cancelled afterwards.
	finished chan struct{}
}

// nextPlannerRound returns the next planner round number for a task (1-based).
func (e *Engine) nextPlannerRound(taskID string) int {
	v, _ := e.plannerRound.LoadOrStore(taskID, 0)
	n := v.(int) + 1
	e.plannerRound.Store(taskID, n)
	return n
}

// Pause stops a task: marks it paused AND cancels any in-flight planner/worker run
// for it (a long worker.Execute would otherwise keep going until it finishes).
func (e *Engine) Pause(taskID string, cause error) {
	e.paused.Store(taskID, true)
	e.cancelExec(taskID, cause)
}

// BeginDelete installs an execution barrier before task data/files are removed.
// The temporary pause is not a user pause. The server serializes this transition
// with lifecycle admission and tells AbortDelete whether the persisted task is
// paused/queued if cleanup fails.
func (e *Engine) BeginDelete(taskID string) bool {
	e.deleteMu.Lock()
	if _, loaded := e.deleting.LoadOrStore(taskID, true); loaded {
		e.deleteMu.Unlock()
		return false
	}
	e.paused.Store(taskID, true)
	e.deleteMu.Unlock()
	e.cancelExec(taskID, agent.AbortTaskDeleted)
	return true
}

func (e *Engine) AbortDelete(taskID string, keepPaused bool) {
	e.deleteMu.Lock()
	if !e.IsDeleting(taskID) {
		e.deleteMu.Unlock()
		return
	}
	e.deleting.Delete(taskID)
	// A2（方案 v10 §15）：删除中止 ⇒ 一并清收尾标记。settleTask 撞上删除屏障的
	// 退出路径只清自己那份，删除被 AbortDelete 中止时若不清这里，任务永远卡在
	// 「收尾中」，普通唤醒被丢弃、收尾也再进不来。
	e.settling.Delete(taskID)
	if !keepPaused {
		e.paused.Delete(taskID)
	}
	e.deleteMu.Unlock()
	if !keepPaused && e.m != nil {
		if t, ok := e.m.Task(taskID); ok {
			t.Notify()
		}
	}
}

func (e *Engine) IsDeleting(taskID string) bool {
	_, ok := e.deleting.Load(taskID)
	return ok
}

// registerTaskRoutines reserves count goroutines in the task runtime. Callers
// hold deleteMu for reading so StopTask cannot race WaitGroup.Add with Wait.
func (e *Engine) registerTaskRoutines(parent context.Context, taskID string, count int) *taskRuntime {
	e.runtimeMu.Lock()
	defer e.runtimeMu.Unlock()
	rt := e.runtimes[taskID]
	if rt == nil {
		ctx, cancel := context.WithCancel(parent)
		rt = &taskRuntime{ctx: ctx, cancel: cancel}
		e.runtimes[taskID] = rt
	}
	rt.wg.Add(count)
	return rt
}

func runTaskRoutine(rt *taskRuntime, fn func(context.Context)) {
	go func() {
		defer serverRecover("engine")()
		defer rt.wg.Done()
		fn(rt.ctx)
	}()
}

// StopTask permanently stops every long-lived goroutine and removes all Engine
// state for a successfully deleted task. The delete barrier remains installed
// until cleanup finishes, so no new task operation can race the teardown.
func (e *Engine) StopTask(taskID string) {
	e.deleteMu.Lock()
	e.deleting.Store(taskID, true)
	e.deleteMu.Unlock()

	e.cancelExec(taskID, agent.AbortTaskDeleted)
	e.runtimeMu.Lock()
	rt := e.runtimes[taskID]
	if rt != nil {
		rt.cancel()
	}
	e.runtimeMu.Unlock()
	if rt != nil {
		rt.wg.Wait()
	}

	e.execMu.Lock()
	if cancel := e.execCancel[taskID]; cancel != nil {
		cancel(agent.AbortTaskDeleted)
	}
	delete(e.execCancel, taskID)
	delete(e.execCtx, taskID)
	e.execMu.Unlock()

	e.runtimeMu.Lock()
	if e.runtimes[taskID] == rt {
		delete(e.runtimes, taskID)
	}
	e.runtimeMu.Unlock()

	e.started.Delete(taskID)
	e.lastAct.Delete(taskID)
	e.llmCalls.Delete(taskID)
	e.paused.Delete(taskID)
	e.dropCnt.Delete(taskID)
	e.plannerRound.Delete(taskID)
	e.settling.Delete(taskID)
	e.deadline.Delete(taskID)
	e.stamped.Delete(taskID)
	e.inflight.Delete(taskID)
	e.coordStarted.Delete(taskID)
	// ENGINE-STOPCLEAN-1：补齐其余可按 taskID 定位的进程内映射，避免长驻进程
	// 随「创建→删除」任务数线性泄漏（StopTask 注释承诺清理全部 Engine 状态）。
	e.quotaPausedOnce.Delete(taskID)
	e.drainDoneNotified.Delete(taskID)
	e.wakeStat.Delete(taskID)
	e.intentOps.Delete(taskID)
	// taskAutoScalers 的写入键是 int64（autoScalerFor），必须按数值键删一次。
	if numeric, err := parseTaskID(taskID); err == nil {
		e.taskAutoScalers.Delete(numeric)
	}
	e.taskAutoScalers.Delete(taskID) // 兼容旧测试/潜在的 string 键写入
	e.replayFrozen.Delete(taskID)
	e.stagnationMu.Lock()
	delete(e.lastConclusionAt, taskID)
	delete(e.drained, taskID)
	delete(e.stagnation, taskID)
	for key := range e.intentExtends {
		if strings.HasPrefix(key, taskID+":") {
			delete(e.intentExtends, key)
		}
	}
	e.stagnationMu.Unlock()
	e.deleteMu.Lock()
	e.deleting.Delete(taskID)
	e.deleteMu.Unlock()
	// MEM-MAP-BOUND-1：终态立即释放监督/角色/偏锋/传承/缓存等进程内按任务键状态，
	// 不等 24h TTL（同 StopTask 既有清理口径）。
	forgetTaskStates(taskID)
}

// cancelExec cancels a task's current per-task exec context (any in-flight
// planner.Plan / worker.Execute), if present. Shared by Pause and the settle
// sequence's hard-drain backstop.
func (e *Engine) cancelExec(taskID string, cause error) {
	e.execMu.Lock()
	if cancel := e.execCancel[taskID]; cancel != nil {
		cancel(cause)
	}
	e.execMu.Unlock()
}

// Resume un-pauses a task and nudges a fresh planning round. The next exec under
// it gets a fresh (uncancelled) context.
func (e *Engine) Resume(t *Task) {
	// BeginDelete owns the pause barrier once deletion starts. A concurrent
	// resume must never clear it and let a planner/worker re-enter while cleanup
	// is waiting for task operations to drain.
	if t == nil {
		return
	}
	e.deleteMu.RLock()
	defer e.deleteMu.RUnlock()
	if e.IsDeleting(t.ID) {
		return
	}
	e.paused.Delete(t.ID)
	// v0.10.1：人工恢复 = 额度止损闸重新武装（下次链耗尽可再次自动暂停）。
	e.quotaPausedOnce.Delete(t.ID)
	// 0.18.51：人工恢复 = 无进展窗口重新起算（避免恢复后因旧锚点立刻再次暂停）。
	e.resetProgressStallOnResume(t.ID)
	t.Notify()
	// D-06（0.15.132）：恢复 = worker 群也要被唤醒（挂起中的 worker 等的是
	// workerWake 广播，不是 notify）。
	t.NotifyWorkers()
}

// execContextFor returns a live per-task context derived from parent, recreating
// it if a prior pause cancelled it.
func (e *Engine) execContextFor(parent context.Context, taskID string) context.Context {
	e.execMu.Lock()
	defer e.execMu.Unlock()
	if e.IsPaused(taskID) {
		// never hand out a live context while paused (guards the claim→Execute race)
		c, cancel := context.WithCancelCause(parent)
		cancel(agent.AbortPausedRaceGuard)
		return c
	}
	if c := e.execCtx[taskID]; c != nil && c.Err() == nil {
		return c
	}
	c, cancel := context.WithCancelCause(parent)
	e.execCtx[taskID] = c
	e.execCancel[taskID] = cancel
	return c
}

// IsPaused reports whether a task is user-paused.
func (e *Engine) IsPaused(taskID string) bool {
	v, ok := e.paused.Load(taskID)
	return ok && v.(bool)
}

// Started reports whether the engine loops are running for a task.
func (e *Engine) Started(taskID string) bool {
	_, ok := e.started.Load(taskID)
	return ok
}

// LastActivity returns the unix time of the last planner/worker activity for a
// task (0 if none yet).
func (e *Engine) LastActivity(taskID string) int64 {
	if v, ok := e.lastAct.Load(taskID); ok {
		return v.(int64)
	}
	return 0
}

// BeginLLMCall/EndLLMCall track actual provider calls separately from the
// scheduler's task-operation counter. A task can have live loops while all of
// them are waiting for a trigger; that state must remain idle in the UI.
func (e *Engine) BeginLLMCall(taskID string) {
	v, _ := e.llmCalls.LoadOrStore(taskID, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

func (e *Engine) EndLLMCall(taskID string) {
	if v, ok := e.llmCalls.Load(taskID); ok {
		p := v.(*int64)
		if atomic.AddInt64(p, -1) <= 0 {
			atomic.StoreInt64(p, 0)
		}
	}
}

func (e *Engine) ActiveLLMCalls(taskID string) int64 {
	if v, ok := e.llmCalls.Load(taskID); ok {
		return atomic.LoadInt64(v.(*int64))
	}
	return 0
}

func (e *Engine) touch(taskID string) { e.lastAct.Store(taskID, time.Now().Unix()) }

func NewEngine(m *Manager) *Engine {
	e := &Engine{m: m, debounce: 800 * time.Millisecond, bc: NewBroadcaster(),
		execCancel: map[string]context.CancelCauseFunc{}, execCtx: map[string]context.Context{},
		work: map[int64]*workExecution{}, steerBox: map[int64][]string{}, followUpBox: map[int64][]string{},
		bargeInBox: map[int64][]string{},
		runtimes:   map[string]*taskRuntime{}, killSettleGrace: KillSettleGrace}
	// 群组闸门的默认实现装在 manager 侧（manager.go）：判据（群成员能不能用、组内
	// 上限、额度状态）都是 server 侧的数据层口径，engine 不查群组表。装配区
	// （server.go 的 New）属别的单元的文件域，所以这里先按 manager 侧回调装上，
	// server 侧随时可以用 SetGroupXxx 覆盖。
	e.GroupConcurrencyLimit = m.GroupConcurrencyLimit
	e.GroupRunningIntents = m.GroupRunningIntents
	e.GroupDispatcherClaimable = m.groupDispatcherYields
	// 策略上下文注入的宿主侧回调：装一次，之后每个 planner 都拿同一个 provider
	// （组内同版本快照 ⇒ 同一份摘要）。
	e.strategyProvider = e.strategyContextProvider()
	// J-01（0.15.219）Owner 偏好注入：同一装配纪律（装一次全局共用）。
	e.ownerProvider = e.ownerContextProvider()
	return e
}

// registerWork records the cancel for the work currently running intentID.
func (e *Engine) registerWork(intentID int64, cancel context.CancelCauseFunc) {
	e.workMu.Lock()
	e.work[intentID] = &workExecution{cancel: cancel, done: make(chan error, 1), finished: make(chan struct{})}
	e.workMu.Unlock()
}

// registerWorkForTask is registerWork plus the task binding: the kill path needs
// the task to know there is a worker worth settling, so the binding is installed
// together with the handle — a kill landing in between would find no task and
// skip the settle window.
func (e *Engine) registerWorkForTask(intentID int64, t *Task, cancel context.CancelCauseFunc) {
	e.workMu.Lock()
	e.work[intentID] = &workExecution{cancel: cancel, done: make(chan error, 1), finished: make(chan struct{}), task: t}
	e.workMu.Unlock()
}

// markWorkSettled flags the live work as finished: the worker returned, so a
// pending kill grace must not cancel it any more (and the grace wait can end
// early instead of burning the whole window).
func (e *Engine) markWorkSettled(intentID int64) {
	e.workMu.Lock()
	defer e.workMu.Unlock()
	run := e.work[intentID]
	if run == nil {
		return
	}
	select {
	case <-run.finished:
	default:
		close(run.finished)
	}
}

// detachWork removes the live control handle once Execute has returned. complete
// must be called after the final intent state write so a waiting cancel handler can
// safely delete the worker's blackboard output without racing a late write.
func (e *Engine) detachWork(intentID int64) (action string, complete func(error)) {
	e.workMu.Lock()
	run := e.work[intentID]
	if run != nil {
		delete(e.work, intentID)
		action = run.action
		run.cancel(agent.AbortWorkFinished) // release resources (no-op if already cancelled)
	}
	e.workMu.Unlock()
	e.steerMu.Lock()
	delete(e.steerBox, intentID) // drop any undelivered steering for a finished work
	e.steerMu.Unlock()
	if run == nil {
		return action, func(error) {}
	}
	return action, func(err error) { run.done <- err }
}

// ControlWork requests a user-visible pause or cancellation and waits until the
// worker has fully stopped writing. Cancellation cleanup is performed by the API
// handler after this returns; pause state is committed by runWorkerStep itself.
func (e *Engine) ControlWork(ctx context.Context, intentID int64, action string) error {
	if action != "pause" && action != "cancel" {
		return fmt.Errorf("unsupported work action %q", action)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.workMu.Lock()
	run := e.work[intentID]
	if run == nil {
		e.workMu.Unlock()
		return fmt.Errorf("%w: 意图 %d 当前没有运行中的 work（可能已结束或未被领取）", errWorkControlConflict, intentID)
	}
	if run.action != "" {
		e.workMu.Unlock()
		return fmt.Errorf("%w: 意图 %d 正在执行 %s 操作", errWorkControlConflict, intentID, run.action)
	}
	run.action = action
	done := run.done
	cause := error(agent.AbortWorkPausedByUser)
	if action == "cancel" {
		cause = agent.AbortWorkCancelledByUser
	}
	run.cancel(cause)
	e.workMu.Unlock()

	timer := time.NewTimer(workControlWaitTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		e.releaseWorkControl(intentID, run, action)
		return fmt.Errorf("等待意图 %d %s 收尾: %w", intentID, action, ctx.Err())
	case <-timer.C:
		e.releaseWorkControl(intentID, run, action)
		return fmt.Errorf("等待意图 %d %s 收尾: %w", intentID, action, context.DeadlineExceeded)
	}
}

// releaseWorkControl drops only this caller's reservation after its wait is
// cancelled. The work context stays cancelled; runWorkerStep recognizes the
// named cancellation cause and settles the intent into the recoverable paused
// state even if the HTTP caller has gone away.
func (e *Engine) releaseWorkControl(intentID int64, run *workExecution, action string) {
	e.workMu.Lock()
	if current := e.work[intentID]; current == run && current.action == action {
		current.action = ""
	}
	e.workMu.Unlock()
}

// superviseEvent 是监督器事件消费的唯一入口（D-01-W2，0.15.131）：开关关闭/
// 未装配直接返回（默认关=零消费=行为零变化）；Apply 是短事务同步执行（每意图
// 生命周期 1-2 次，可接受）；事件与业务 ctx 解耦（业务 ctx 会随 pause/kill 取消，
// 而监督器必须知道已发生的迁移——5s 超时防 DB 挂死拖住 worker）；panic 与
// SupRejectError（转移表的正常裁决，如 PREPARING 上的认领）都不影响主路径。
func (e *Engine) superviseEvent(taskID string, ev SupEvent) {
	if e == nil || e.m == nil {
		return
	}
	if !e.m.supervisorEnabled() {
		return
	}
	sup := e.m.Supervisor()
	if sup == nil {
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[supervisor] task %s 事件 %s 消费 panic（不影响主路径）: %v", taskID, ev.Kind, rec)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := sup.Apply(ctx, taskID, ev); err != nil {
		var rej *SupRejectError
		if !errors.As(err, &rej) {
			log.Printf("[supervisor] task %s 事件 %s 消费失败: %v", taskID, ev.Kind, err)
		}
	}
	if ev.Kind == SupEventPlanRoundDone {
		e.evaluateComputeScaling(taskID)
	}
}

// superviseIntentSettled 在意图结算后消费 intent_settled 事件（仅终态调用——
// paused/open 回退路径不触发）。IntentsLeft = open+running 的未结算意图数：
// 0 → 监督器可进 VERIFYING，>0 → 保持 EXECUTING，读取失败 → 数量未知（nil，
// 监督器保持 EXECUTING 不据此离开）。开关关闭时先返回，不做两次计数查询。
func (e *Engine) superviseIntentSettled(t *Task, intentID int64, state string) {
	if e == nil || e.m == nil || !e.m.supervisorEnabled() {
		return
	}
	open, err := t.Store.CountIntentsInState("open")
	if err != nil {
		e.superviseEvent(t.ID, SupEvent{Kind: SupEventIntentSettled, IntentID: intentID, Detail: state})
		return
	}
	running, err := t.Store.CountIntentsInState("running")
	if err != nil {
		e.superviseEvent(t.ID, SupEvent{Kind: SupEventIntentSettled, IntentID: intentID, Detail: state})
		return
	}
	left := open + running
	e.superviseEvent(t.ID, SupEvent{Kind: SupEventIntentSettled, IntentID: intentID, Detail: state, IntentsLeft: &left})
}

func transitionIntentState(store *db.ExplorationStore, intentID int64, expected, state string) error {
	changed, err := store.CompareAndSetIntentState(intentID, expected, state)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("%w: 意图 %d 不再是 %s 状态", db.ErrIntentStateConflict, intentID, expected)
	}
	syncPlanNodeOnTransition(store, intentID, state)
	return nil
}

// transitionIntentStateOwned 是带认领归属的迁移（B2，0.18.9）：除状态外还要求
// claimed_by 未变——意图被回收回 open、再被另一个 worker 认领后，state 又是
// running，只比状态的 CAS 仍会命中，旧 worker 会把新主人的意图改写掉。
// DAG 镜像与结算检查点照旧走 syncPlanNodeOnTransition（与无归属版本同形）。
func transitionIntentStateOwned(store *db.ExplorationStore, intentID int64, expected, state, owner string) error {
	changed, err := store.CompareAndSetIntentStateOwned(intentID, expected, state, owner)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("%w: 意图 %d 不再是 %s 状态，或认领归属已变更（owner=%q）", db.ErrIntentStateConflict, intentID, expected, owner)
	}
	syncPlanNodeOnTransition(store, intentID, state)
	return nil
}

// settleIntentState 按 owner 选择结算 CAS：owner 非空 ⇒ 带归属校验（本轮执行者
// 必须仍是认领者）；owner 为空 ⇒ 退回无归属 CAS，行为与 0.18.8 逐字一致——
// 不经过认领的路径（detached 人工消息）claimed_by 不可信，不能强制校验。
func settleIntentState(store *db.ExplorationStore, intentID int64, expected, state, owner string) error {
	if owner == "" {
		return transitionIntentState(store, intentID, expected, state)
	}
	return transitionIntentStateOwned(store, intentID, expected, state, owner)
}

// intentFinalizeCtx 携带 worker finalize 专属的侧效入参（reason/runErr）——
// selfHealOnSettlement / recordIntentBreaker 只在 worker finalize CAS 赢家且
// 非 replay 时执行（replay 会把终态重新打开/重复烧熔断计数）。
type intentFinalizeCtx struct {
	reason harness.TerminalReason
	runErr error
}

// intentSettleOpts 是结算原语的调用选项。
type intentSettleOpts struct {
	blockReason string             // CAS 赢家后附写 blocked_reason（LLM 额度/治理停止）
	finalize    *intentFinalizeCtx // 仅 worker finalize CAS 赢家非 replay 传非 nil
	kbOutcome   bool               // 是否允许 KB 记账（保持 worker finalize 三态口径）
}

// settleIntentTerminal 是「意图置终态」的单一结算原语：
//  1. settleIntentState 落终态（带 owner CAS；成功路径内已同步 DAG 镜像）；
//  2. CAS 冲突时读回最终态——已是任一终态（含 deleted）⇒ 不报故障，以读回的
//     最终态 cur 调用侧效分发器（replay=true，只补跑幂等状态派生侧效）；
//  3. 落定后统一分发终态侧效（dispatchIntentSettlement）。
//
// 返回 final=最终态；won=CAS 是否本次赢家；conflict=CAS 冲突且读回已是终态；
// err 为底层 CAS 错误（conflict 时也带回，供调用方如实记录日志）。
func (e *Engine) settleIntentTerminal(t *Task, intentID int64, expected, target, owner string, opts *intentSettleOpts) (string, bool, bool, error) {
	if opts == nil {
		opts = &intentSettleOpts{}
	}
	if err := settleIntentState(t.Store, intentID, expected, target, owner); err != nil {
		if cur, gerr := t.Store.IntentState(intentID); gerr == nil && isTerminalIntentState(cur) {
			e.dispatchIntentSettlement(t, intentID, cur, true, nil, opts.kbOutcome)
			return cur, false, true, err
		}
		return "", false, false, err
	}
	if opts.blockReason != "" {
		_ = t.Store.SetIntentBlockedReason(intentID, opts.blockReason)
	}
	e.dispatchIntentSettlement(t, intentID, target, false, opts.finalize, opts.kbOutcome)
	return target, true, false, nil
}

// dispatchIntentSettlement 是终态侧效分发器。
//
//	replay=false —— 本次 CAS 赢家，走正常侧效；
//	replay=true  —— 补跑路径（CAS 冲突读回终态 / 批量收尾），只跑幂等的状态
//	                派生侧效，绝不跑 selfHeal/breaker。
//
// 幂等守卫：
//   - DAG 镜像：syncPlanNodeOnTransition（状态幂等；replay 时再写一次收敛）；
//   - 矛盾：replay 时按 (task_id,intent_id) 存在性短路；
//   - gap：replay 时按 gaps.closed_by_intent 短路；
//   - worker_knowledge：recordWorkerKnowledge 内按 source_intent_id 短路；
//   - KB：kb_ledger UNIQUE(strategy_id,intent_id,outcome) 天然幂等。
func (e *Engine) dispatchIntentSettlement(t *Task, intentID int64, state string, replay bool, fin *intentFinalizeCtx, kbOutcome bool) {
	if e == nil || t == nil || t.Store == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[settle] task %s 意图 #%d 终态侧效分发 panic（忽略）: %v", taskIDForLog(t), intentID, r)
		}
	}()
	if replay {
		syncPlanNodeOnTransition(t.Store, intentID, state)
	}
	if !replay || !e.intentHasContradiction(t, intentID) {
		e.detectContradiction(t, intentID, state)
	}
	if !replay || !e.intentGapClosedBy(intentID) {
		e.settleGapOnIntentDone(t, intentID, state)
	}
	e.settleEdgeCellOnIntentDone(t, intentID, state)
	threeState := state == "done" || state == "blocked" || state == "exhausted"
	needNode := threeState || fin != nil
	var intent *db.Node
	if needNode {
		if node, err := t.Store.GetNode(intentID); err == nil {
			intent = node
		}
	}
	if intent != nil {
		e.recordWorkerKnowledge(t, intent, state)
		if kbOutcome && threeState {
			e.recordKBOutcome(t, intent, state)
		}
	}
	if fin != nil && intent != nil {
		// 仅 worker finalize CAS 赢家且非 replay。
		e.recordIntentBreaker(t, intentID, state, fin.reason, fin.runErr)
		e.selfHealOnSettlement(t, intent, state, fin.reason, fin.runErr)
	}
}

// intentHasContradiction 是矛盾补跑的存在性幂等守卫（replay 用）：同一意图已有
// 矛盾行 ⇒ 不再重跑矛盾检测（避免重放重复落库/重复路由）。
func (e *Engine) intentHasContradiction(t *Task, intentID int64) bool {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return false
	}
	taskID, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || taskID <= 0 {
		return false
	}
	var exists bool
	if err := e.m.pg.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM contradictions WHERE task_id=$1 AND intent_id=$2)`,
		taskID, intentID).Scan(&exists); err != nil {
		return false
	}
	return exists
}

// intentGapClosedBy 是 gap 补跑的幂等守卫（replay 用）：已由该意图闭合过 gap
// ⇒ 跳过消账，避免 replay 再闭合一条无关的 open gap。
func (e *Engine) intentGapClosedBy(intentID int64) bool {
	if e == nil || e.m == nil || e.m.pg == nil {
		return false
	}
	var exists bool
	if err := e.m.pg.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM gaps WHERE closed_by_intent=$1)`,
		intentID).Scan(&exists); err != nil {
		return false
	}
	return exists
}

// syncPlanNodeOnTransition 把一次意图状态迁移镜像进 plan_nodes（D-02，0.15.127）。
// 权威永远是 exploration_nodes 的真实 state；镜像走权威写通道（expectVersion<0，
// 回收/结算类权威写，见 db.PlanStore.SetNodeStatus）。镜像缺失（意图建在镜像
// 机制之前）按 no-row 静默跳过；其余失败只记日志——绝不能让记账面反过来
// 阻塞执行面。结算类迁移顺带写一条规划检查点（D-02 卡：每意图结算后各一个）。
func syncPlanNodeOnTransition(store *db.ExplorationStore, intentID int64, state string) {
	pg := store.DB()
	if pg == nil {
		return
	}
	status := db.PlanStatusForIntentState(state)
	if status == "" {
		return
	}
	ps := pg.Plan(store.ID())
	if err := ps.SetNodeStatus(intentID, status, -1, false); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("[plan-dag] 意图 #%d 迁移 %s 镜像到 %s 失败: %v", intentID, state, status, err)
		return
	}
	if db.IsSettledIntentState(state) {
		if err := writePlanCheckpoint(ps, store); err != nil {
			log.Printf("[plan-dag] 意图 #%d 结算检查点写入失败: %v", intentID, err)
		}
	}
}

// writePlanCheckpoint 写一条 DAG 快照检查点（加速物，不是权威）。
// 快照 = 节点状态集 + open 意图数；round_no 对齐 explorations.round_no。
func writePlanCheckpoint(ps *db.PlanStore, store *db.ExplorationStore) error {
	snap, err := ps.SnapshotJSON()
	if err != nil {
		return err
	}
	round, err := store.RoundNo()
	if err != nil {
		return err
	}
	_, err = ps.WriteCheckpoint(round, snap)
	return err
}

// SteerWork queues a mid-run course-correction for the work running intentID (the
// planner's steer_work tool). The worker delivers it before its next tool call and
// re-plans — no kill. Errors if no work is currently running that intent.
//
// 消息同时留一份【持久化副本】：内存队列在进程崩溃或 work 收场（detachWork 会清掉
// 它）时会丢消息，落库的那份由下一次执行捡回。
func (e *Engine) SteerWork(intentID int64, msg string) error {
	if strings.TrimSpace(msg) == "" {
		return fmt.Errorf("纠偏消息不能为空")
	}
	// 消息直入 worker 上下文且不过任何闸，无上限既是资源风险也是注入面。
	if n := len([]rune(msg)); n > steerMsgMaxRunes {
		return fmt.Errorf("纠偏消息过长（%d 字符，上限 %d）", n, steerMsgMaxRunes)
	}
	e.workMu.Lock()
	run := e.work[intentID]
	e.workMu.Unlock()
	if run == nil {
		return fmt.Errorf("意图 %d 当前没有运行中的 work（可能已结束或未被领取）", intentID)
	}
	// 队列满了就别落库：留一条永远等不到交付的副本，只会在下次执行时变成一条
	// 迟到的纠偏。
	if err := e.checkSteerRoom(intentID); err != nil {
		return err
	}
	// 先落库再入队：进程在两步之间崩掉时消息还在库里等下次执行捡回；反过来
	// （先入队后落库）那一步崩掉就直接丢了。
	if err := e.persistSteer(run.task, intentID, msg); err != nil {
		// 落库失败只记日志：本次投递走内存通道，不受影响。
		log.Printf("[steer] intent #%d 纠偏消息落库失败（本次仍会投递）: %v", intentID, err)
	}
	if err := e.enqueueSteer(intentID, msg); err != nil {
		return err
	}
	return nil
}

// checkSteerRoom reports whether the in-memory queue of intentID still has room.
func (e *Engine) checkSteerRoom(intentID int64) error {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	if len(e.steerBox[intentID]) >= steerQueueMax {
		return steerQueueFullErr(intentID)
	}
	return nil
}

// steerQueueFullErr 统一的「纠偏队列已满」错误文案。
func steerQueueFullErr(intentID int64) error {
	return fmt.Errorf("意图 %d 的纠偏队列已满（上限 %d 条），worker 消费不过来", intentID, steerQueueMax)
}

// enqueueSteer appends a steering message to the in-memory queue of intentID.
func (e *Engine) enqueueSteer(intentID int64, msg string) error {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	if len(e.steerBox[intentID]) >= steerQueueMax {
		return steerQueueFullErr(intentID)
	}
	e.steerBox[intentID] = append(e.steerBox[intentID], msg)
	return nil
}

// drainSteer pops the oldest queued steering message for intentID (FIFO), if any.
func (e *Engine) drainSteer(intentID int64) (string, bool) {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	q := e.steerBox[intentID]
	if len(q) == 0 {
		return "", false
	}
	msg := q[0]
	if len(q) == 1 {
		delete(e.steerBox, intentID)
	} else {
		e.steerBox[intentID] = q[1:]
	}
	return msg, true
}

// FollowUpWork queues a message for a running work (0.15.16 排队档): it is
// delivered at the run's natural stop boundary — the Stop hook injects it only
// when the model would otherwise finish, so the current work continues untouched.
// 与 SteerWork 同一套校验与持久化（防崩副本 + 容量闸），只是投递时机不同。
func (e *Engine) FollowUpWork(intentID int64, msg string) error {
	if strings.TrimSpace(msg) == "" {
		return fmt.Errorf("排队消息不能为空")
	}
	if n := len([]rune(msg)); n > steerMsgMaxRunes {
		return fmt.Errorf("排队消息过长（%d 字符，上限 %d）", n, steerMsgMaxRunes)
	}
	e.workMu.Lock()
	run := e.work[intentID]
	e.workMu.Unlock()
	if run == nil {
		return fmt.Errorf("意图 %d 当前没有运行中的 work（可能已结束或未被领取）", intentID)
	}
	e.steerMu.Lock()
	if len(e.followUpBox[intentID]) >= steerQueueMax {
		e.steerMu.Unlock()
		return fmt.Errorf("意图 %d 的排队消息已满（上限 %d 条）", intentID, steerQueueMax)
	}
	e.steerMu.Unlock()
	// 先落库再入队（与 SteerWork 同序：崩溃窗口内消息不丢）。
	if err := e.persistSteerMode(run.task, intentID, msg, steerModeFollowUp); err != nil {
		log.Printf("[steer] intent #%d 排队消息落库失败（本次仍会投递）: %v", intentID, err)
	}
	if err := e.enqueueFollowUp(intentID, msg); err != nil {
		return err
	}
	return nil
}

// ---------- 执行档位（0.15.17）：注册表 + settings KV 持久化 + 自动缩放 ----------

// execProfileSettingPrefix 是档位持久化的 settings 键前缀（exec_profile:<taskID>，
// 值=JSON）。注册表进程内即时生效；跨重启经这里水合。
const execProfileSettingPrefix = "exec_profile:"

// SetExecutionProfile 持久化 + 注册任务档位（PATCH 面与 AutoScaler 共用）。
func (e *Engine) SetExecutionProfile(taskID int64, p agent.TaskExecutionProfile) {
	agent.SetExecutionProfile(taskID, p)
	if e.m == nil || e.m.pg == nil {
		return
	}
	if b, err := json.Marshal(p); err == nil {
		if err := e.m.pg.SetSetting(fmt.Sprintf("%s%d", execProfileSettingPrefix, taskID), string(b)); err != nil {
			log.Printf("[profile] task %d 档位持久化失败（本次仍即时生效）: %v", taskID, err)
		}
	}
}

// ExecutionProfileFor 读任务档位：注册表 miss → settings 水合（跨重启恢复）。
func (e *Engine) ExecutionProfileFor(taskID int64) (agent.TaskExecutionProfile, bool) {
	if p, ok := agent.ExecutionProfileFor(taskID); ok {
		return p, true
	}
	if e.m == nil || e.m.pg == nil {
		return agent.TaskExecutionProfile{}, false
	}
	v, ok, _ := e.m.pg.GetSetting(fmt.Sprintf("%s%d", execProfileSettingPrefix, taskID))
	if !ok || v == "" {
		return agent.TaskExecutionProfile{}, false
	}
	var p agent.TaskExecutionProfile
	if err := json.Unmarshal([]byte(v), &p); err != nil || p.Difficulty == "" || p.Mode == "" {
		return agent.TaskExecutionProfile{}, false
	}
	agent.SetExecutionProfile(taskID, p)
	return p, true
}

// runBudgetProfileHardLimit 取任务执行档位的硬预算（BUDGET-1 单源解析的档位腿）：
// 档位未注册/无预算时返回 0（不影响 token_budgets 与 settings 的既有语义）。
func runBudgetProfileHardLimit(e *Engine, taskID int64) int64 {
	if e == nil {
		return 0
	}
	if p, ok := e.ExecutionProfileFor(taskID); ok {
		return p.HardTokenBudget
	}
	return 0
}

// maybeAutoScale 在 planner 轮界评估自动升降档（settings 键 auto_scaling 门控，
// 默认 off——零开销直到显式开启）。信号：任务 token 总量（熔断预算压力）+
// 高危发现（升档）。变更即更新档位并落一条 system 活动（UI/轨迹可见，不进 prompt）。
func (e *Engine) maybeAutoScale(t *Task, taskIDInt int64, round int) {
	if e.m == nil || e.m.pg == nil || !e.m.pg.GetBool(settingAutoScaling, false) {
		return
	}
	p, ok := e.ExecutionProfileFor(taskIDInt)
	if !ok {
		p = agent.ResolveExecutionProfile(agent.DefaultDifficulty, agent.DefaultMode)
		agent.SetExecutionProfile(taskIDInt, p)
	}
	scaler := e.autoScalerFor(taskIDInt)
	var tokens int64
	if t.Store != nil {
		if usage, err := t.Store.TokenTotal(); err == nil {
			tokens = int64(usage.InputTokens + usage.OutputTokens)
		}
	}
	critical := e.hasCriticalFinding(t)
	dec := scaler.EvaluateTurn(p, agent.TurnSignals{
		TurnIndex: round, TokensUsed: tokens, CriticalSignalFound: critical,
	})
	if dec.Changed {
		e.SetExecutionProfile(taskIDInt, dec.NewProfile)
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: dec.Notice})
	}
}

// autoScalerFor 取（或建）任务级自动缩放器。
func (e *Engine) autoScalerFor(taskID int64) *agent.AutoScaler {
	if v, ok := e.taskAutoScalers.Load(taskID); ok {
		if s, ok2 := v.(*agent.AutoScaler); ok2 {
			return s
		}
	}
	s := agent.NewAutoScaler(0)
	e.taskAutoScalers.Store(taskID, s)
	return s
}

// hasCriticalFinding 报告本任务是否登记过 high/critical 发现（升档信号；
// 查询失败按 false——自动缩放是增值面，不因读失败打断规划轮）。
func (e *Engine) hasCriticalFinding(t *Task) bool {
	if t == nil || t.Store == nil || e.m == nil || e.m.pg == nil {
		return false
	}
	var n int
	err := e.m.pg.QueryRow(`
SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='finding' AND state NOT IN ('dismissed','deleted')
  AND payload->>'severity' IN ('high','critical')`, t.ExpID).Scan(&n)
	return err == nil && n > 0
}

// enqueueFollowUp appends a follow-up message to the in-memory queue of intentID.
func (e *Engine) enqueueFollowUp(intentID int64, msg string) error {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	if len(e.followUpBox[intentID]) >= steerQueueMax {
		return steerQueueFullErr(intentID)
	}
	e.followUpBox[intentID] = append(e.followUpBox[intentID], msg)
	return nil
}

// ---------- D-13-W3：barge_in 打断档（cancel 后派新，独占队列）──────────────

// enqueueBargeIn appends a barge-in message to the in-memory queue of intentID.
func (e *Engine) enqueueBargeIn(intentID int64, msg string) error {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	if len(e.bargeInBox[intentID]) >= bargeInQueueMax {
		return fmt.Errorf("意图 %d 的打断队列已满（上限 %d 条）", intentID, bargeInQueueMax)
	}
	e.bargeInBox[intentID] = append(e.bargeInBox[intentID], msg)
	return nil
}

// drainBargeIn pops the oldest queued barge-in message for intentID (FIFO), if any.
func (e *Engine) drainBargeIn(intentID int64) (string, bool) {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	q := e.bargeInBox[intentID]
	if len(q) == 0 {
		return "", false
	}
	msg := q[0]
	if len(q) == 1 {
		delete(e.bargeInBox, intentID)
	} else {
		e.bargeInBox[intentID] = q[1:]
	}
	return msg, true
}

// pendingInstructionCounts 返回三队列的当前深度（内存队列 + 持久化待投递），
// 供容量拒绝信息与历史可查面使用。
func (e *Engine) pendingInstructionCounts(t *Task, intentID int64) (steer, followUp, bargeIn int, err error) {
	msgs, err := e.LoadPendingSteerMsgs(t, intentID)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, m := range msgs {
		switch m.mode {
		case steerModeFollowUp:
			followUp++
		case steerModeBargeIn:
			bargeIn++
		default:
			steer++
		}
	}
	return steer, followUp, bargeIn, nil
}

// drainFollowUp pops the oldest queued follow-up message for intentID (FIFO), if any.
func (e *Engine) drainFollowUp(intentID int64) (string, bool) {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	q := e.followUpBox[intentID]
	if len(q) == 0 {
		return "", false
	}
	msg := q[0]
	if len(q) == 1 {
		delete(e.followUpBox, intentID)
	} else {
		e.followUpBox[intentID] = q[1:]
	}
	return msg, true
}

// persistSteer stores a steering message durably so it survives a crash and
// is picked up by the next round of the targeted work.
//
// 复用图上的 hint 节点（exploration_nodes kind='hint'）：不新建表、不新建队列。
// payload 带 kind='steer' 与 intent_id，用来把「纠偏」与「人挂的战略提示」分开；
// state='active' = 还没交付，交付后置 'consumed'。
func (e *Engine) persistSteer(t *Task, intentID int64, msg string) error {
	return e.persistSteerMode(t, intentID, msg, steerModeSteer)
}

// persistSteerMode is persistSteer with a delivery-mode tag (0.15.16：steer=
// PreToolUse 边界 / follow_up=Stop 收场边界)。旧节点没有 mode 字段 ⇒ 读侧按
// steerModeSteer 兜底（向后兼容）。
func (e *Engine) persistSteerMode(t *Task, intentID int64, msg, mode string) error {
	if t == nil || t.Store == nil {
		return fmt.Errorf("没有任务上下文，纠偏消息无法落库")
	}
	if n := len([]rune(msg)); n > steerMsgMaxRunes {
		return fmt.Errorf("纠偏消息过长（%d 字符，上限 %d）", n, steerMsgMaxRunes)
	}
	pending, err := e.LoadPendingSteerMsgs(t, intentID)
	if err != nil {
		return err
	}
	// 待投递条数按同一个上限封顶：崩溃后重跑最多补投这么多条纠偏。
	if len(pending) >= steerQueueMax {
		return fmt.Errorf("意图 %d 的待投递纠偏已满（上限 %d 条）", intentID, steerQueueMax)
	}
	payload := map[string]any{
		"summary":   steerPayloadKind,
		"text":      msg,
		"intent_id": intentID,
		"kind":      steerPayloadKind,
		"mode":      mode,
	}
	_, err = t.Store.AddNode(db.KindHint, payload, 0, "active", steerPayloadKind, nil)
	return err
}

// LoadPendingSteers reads the durable steering messages for a work, oldest
// first (the worker consumes them in the order they were written).
func (e *Engine) LoadPendingSteers(t *Task, intentID int64) ([]string, error) {
	msgs, err := e.LoadPendingSteerMsgs(t, intentID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range msgs {
		if m.mode == steerModeSteer {
			out = append(out, m.text)
		}
	}
	return out, nil
}

// pendingSteerMsg is one durable steering/follow-up message with its delivery mode.
type pendingSteerMsg struct {
	text string
	mode string
}

// LoadPendingSteerMsgs reads the durable steering/follow-up messages for a work,
// oldest first (the worker consumes them in the order they were written).
func (e *Engine) LoadPendingSteerMsgs(t *Task, intentID int64) ([]pendingSteerMsg, error) {
	if t == nil || t.Store == nil {
		return nil, fmt.Errorf("没有任务上下文，纠偏消息无法读取")
	}
	nodes, err := t.Store.ListByKind(db.KindHint, steerScanLimit)
	if err != nil {
		return nil, err
	}
	var out []pendingSteerMsg
	for _, n := range nodes {
		text, mode, ok := steerPayloadOf(n, intentID)
		if !ok {
			continue
		}
		out = append(out, pendingSteerMsg{text: text, mode: mode})
	}
	// ListByKind 是「新→旧」，投递要「先来先到」⇒ 反转成旧→新。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// steerPayloadOf extracts the steering text and delivery mode of a hint node,
// if it is an undelivered steering/follow-up message for intentID. Nodes written
// before 0.15.16 carry no mode field ⇒ steerModeSteer（向后兼容）.
func steerPayloadOf(n *db.Node, intentID int64) (text, mode string, ok bool) {
	if n == nil || n.State != "active" || len(n.Payload) == 0 {
		return "", "", false
	}
	var p map[string]any
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		return "", "", false
	}
	if k, _ := p["kind"].(string); k != steerPayloadKind {
		return "", "", false
	}
	if id, _ := p["intent_id"].(float64); int64(id) != intentID {
		return "", "", false
	}
	text, _ = p["text"].(string)
	if text == "" {
		return "", "", false
	}
	mode, _ = p["mode"].(string)
	switch mode {
	case steerModeFollowUp, steerModeBargeIn:
	default:
		mode = steerModeSteer
	}
	return text, mode, true
}

// consumeSteer marks the durable copy of a delivered steering message consumed,
// so the next round does not deliver it a second time.
func (e *Engine) consumeSteer(t *Task, intentID int64, msg string) error {
	if t == nil || t.Store == nil {
		return nil
	}
	nodes, err := t.Store.ListByKind(db.KindHint, steerScanLimit)
	if err != nil {
		return err
	}
	var target *db.Node
	for _, n := range nodes { // 新→旧 ⇒ 最后命中的是最旧的一条
		text, _, ok := steerPayloadOf(n, intentID)
		if !ok || text != msg {
			continue
		}
		target = n
	}
	if target == nil {
		return nil
	}
	return t.Store.SetNodeState(target.ID, "consumed")
}

// replayPendingSteers re-queues the steering messages that outlived their work
// (crash or detach), so the next run of that intent picks them up.
func (e *Engine) replayPendingSteers(t *Task, intentID int64) {
	pending, err := e.LoadPendingSteerMsgs(t, intentID)
	if err != nil {
		log.Printf("[steer] task %s 读取待投递纠偏失败: %v", t.ID, err)
		return
	}
	for _, m := range pending {
		var enqueueErr error
		if m.mode == steerModeFollowUp {
			enqueueErr = e.enqueueFollowUp(intentID, m.text)
		} else {
			enqueueErr = e.enqueueSteer(intentID, m.text)
		}
		if enqueueErr != nil {
			log.Printf("[steer] task %s 意图 #%d 补投纠偏失败: %v", t.ID, intentID, enqueueErr)
			return
		}
	}
}

// steerHooks wraps the guard's hook runner so the planner can steer a running work:
// before each tool call it drains a queued course-correction (if any) and blocks the
// call, handing the message back to the model — which re-plans its next step instead
// of running the tool. No queued message → the guard behaves exactly as before.
// 它同时负责「空转回合」的续跑，见 Stop。
type steerHooks struct {
	inner harness.HookRunner
	drain func() (string, bool)
	// gateTool 是运行档位动作闸（D-03-W2，0.15.143）：每次工具调用先过档位裁决，
	// deny 直接拒绝（guard 链从未见到该调用 ⇒ 审批卡片无从产生），escalate/allow
	// 透传内层。nil = 旧构造点兼容（纯透传）。档位快照由 runIntent 组装闭包时
	// 现读一次（无跨批缓存）。
	gateTool func(toolKey string, input []byte) (block bool, msg string)
	// drainFollowUp 是 0.15.16 排队档的消费口：Stop 钩子（run 自然收场边界）
	// 取走并注入。nil = 不挂（旧构造点兼容）。
	drainFollowUp func() (string, bool)
	// drainBargeIn 是 D-13-W3 打断档的消费口：PreToolUse 边界优先于 steer 消费
	//（cancel 后派新的消息不排队等待）。nil = 不挂（旧构造点兼容）。
	drainBargeIn func() (string, bool)
	// nudges 是本条意图已注入的空转续跑次数，上限 limit。指针:harness 持有的是
	// steerHooks 的值拷贝，计数必须共享同一份。
	nudges *atomic.Int64
	// limit 是空转续跑的次数上限，由 Engine.emptyTurnNudgeLimit() 从「空响应重试
	// 次数」解析而来。<=0 = 不介入(用户显式关掉了这层)。
	limit int
	// label 形如 "worker-1 · #42"，只用于日志。
	label string
}

// 空转回合(只有思考、既无正文也无工具调用)续跑次数的默认值，与 SDK 空响应重试的
// 内置默认(norma/llm/openai.go 的 emptyResponseRetries)保持一致——两层共用同一个
// 旋钮，不配置时的行为也该对齐。解析见 Engine.emptyTurnNudgeLimit。
//
// 注意这个数是「一条意图的总量」，不是「连续几次」:harness 自身的 stopHookActive
// 已经限死了连续空转只推一次——推完那一轮若还是空转，Stop 钩子不会再被调到，run 直接
// 收场;只有真正发生过一次工具回合，配额才刷新(norma/harness/query.go:534)。所以这个
// 闸挡的是「工具 → 空转 → 推 → 工具 → 空转」这种病态循环，别让它把意图预算耗光。
const defaultEmptyTurnNudges = 2

// emptyTurnNudge 是空转回合注入的续跑指令。
//
// 这种回合在 harness 眼里是一次自然结束(stop_reason=end_turn 且无 tool_use)，五层
// LLM 重试一层都不适用——它不是错误，是模型「想完了但没动手」。SDK 的空响应重试也
// 够不着:它以「有没有 yield 过事件」判空，而思考增量本身就是事件(norma/llm/openai.go
// 的 SEThinkingDelta)，所以 thinking-only 不算空。何况那层是原样重发整个 prompt，
// 对这种由上下文形状决定的空转，重发只会让模型再想一遍。这里换成追加一条指令，让它
// 带着已经产出的思考继续，输入变了才有理由给出不同的行为。
const emptyTurnNudge = "【空转提醒】你上一轮只输出了思考过程，既没有给出正文回复，也没有调用任何工具，" +
	"这一轮等于没有产出。请直接执行你刚才想好的下一步：要么调用工具，要么给出结论文字。不要重复思考。"

// isThinkingOnlyTurn reports whether the latest assistant turn produced neither
// text nor a tool call — i.e. the model spent the whole round thinking.
func isThinkingOnlyTurn(messages []llm.Message) bool {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != llm.RoleAssistant {
			continue
		}
		return strings.TrimSpace(m.Text()) == "" && len(m.ToolUses()) == 0
	}
	return false
}

func (h steerHooks) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	// D-13-W3 打断档：barge_in 优先消费——打断消息不排在纠偏之后。
	if h.drainBargeIn != nil {
		if msg, ok := h.drainBargeIn(); ok {
			return true, bargeInDeliveryText(msg), nil
		}
	}
	if msg, ok := h.drain(); ok {
		return true, steerDeliveryText(msg), nil
	}
	// D-03-W2（0.15.143）：运行档位动作闸（卡面挂点二 = runIntent 的 Tier3 动作
	// 审批判定处的上游总入口）。deny 在 guard 链之前拒绝 ⇒ 审批卡片无从产生；
	// escalate/allow 原样进内层（既有审批/SoD 语义不动——flag 关恒 L1，T3 恒
	// escalate = 照旧审批，零行为变化）。纠偏注入保持在闸之前（既有快路径）。
	if h.gateTool != nil {
		if block, msg := h.gateTool(name, input); block {
			return true, msg, nil
		}
	}
	if h.inner != nil {
		return h.inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

// steerDeliveryText 包装一条排队的即时指令。措辞是通用的：规划者的纠偏与终止前的
// 收尾通知走同一条通道，正文自带出处。
func steerDeliveryText(msg string) string {
	return "【实时指令】" + msg +
		"\n（这是对本意图的即时指令；本次工具调用未执行，请据此调整下一步。若与你当前打算冲突，以此为准。）"
}

// followUpDeliveryText 包装一条收场边界注入的排队消息（0.15.16）：本轮工作已
// 完成、正要收场时才生效——用户在 run 进行中排队进来、不想打断当前节奏的指令。
func followUpDeliveryText(msg string) string {
	return "【排队指令】" + msg +
		"\n（这是你此前收到的排队消息，在本次工作自然收场的边界投递。若指令隐含新的工作，请继续执行；否则在结论里回应它。）"
}

// bargeInDeliveryText 包装一条打断档注入的消息（D-13-W3）：当前意图已被 cancel
// 停掉、消息即刻派新——措辞明示优先级最高。
func bargeInDeliveryText(msg string) string {
	return "【打断指令】" + msg +
		"\n（这是对当前意图的打断指令：原工作已被取消，请立即按本指令开始新的工作，不要继续原计划。）"
}

func (h steerHooks) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if h.inner != nil {
		h.inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

// Stop 在 guard 原有语义之上补两层注入：① 0.15.16 排队档（follow_up）——run
// 将自然收场时若队列非空，阻止收场并把排队消息注入（本轮工作完全不受影响，
// 消息只在「本来要停」的边界生效）；② 「空转回合」续跑:模型只输出了思考、既没
// 给正文也没调工具时，harness 会把它当成自然结束并以空 summary 收场(query.go 的
// ReasonCompleted + asst.Text())，一条本来还没做完的意图就这样断在半路。此时注入
// 一条续跑指令，让模型带着已有思考接着走。
func (h steerHooks) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	var (
		prevent  bool
		blocking []string
		msg      string
	)
	if h.inner != nil {
		prevent, blocking, msg = h.inner.Stop(ctx, messages)
	}
	// inner 已经决定硬停、或已经要注入自己的续跑消息 → 尊重它，不再叠加。
	if prevent || len(blocking) > 0 {
		return prevent, blocking, msg
	}
	// 0.15.16 排队档：收场边界注入（在空转判定之前——只要有排队消息就续跑，
	// 与「上一轮是否空转」无关）。一次取空整队合并注入，避免逐条占轮次。
	if h.drainFollowUp != nil {
		var queued []string
		for {
			m, ok := h.drainFollowUp()
			if !ok {
				break
			}
			queued = append(queued, followUpDeliveryText(m))
			if len(queued) >= steerQueueMax {
				break
			}
		}
		if len(queued) > 0 {
			log.Printf("[work %s] 收场边界注入 %d 条排队消息", h.label, len(queued))
			return false, queued, ""
		}
	}
	// limit<=0 = 用户把「空响应重试次数」配成了 -1，即显式关掉这层。
	if h.nudges == nil || h.limit <= 0 || !isThinkingOnlyTurn(messages) {
		return prevent, blocking, msg
	}
	n := h.nudges.Add(1)
	if n > int64(h.limit) {
		log.Printf("[work %s] 空转回合(仅思考、无正文无工具)已达续跑上限 %d，放行收场", h.label, h.limit)
		return prevent, blocking, msg
	}
	log.Printf("[work %s] 空转回合(仅思考、无正文无工具)，注入续跑指令 (%d/%d)", h.label, n, h.limit)
	return false, []string{emptyTurnNudge}, ""
}

// KillWork terminates the in-flight work running intentID (planner's kill_work tool).
//
// 收尾优先（不丢已得结论）：硬取消会丢掉 worker 上下文里已识别、但还没落库的东西
// —— SDK 的收尾提示只在【预算耗尽】时注入，父上下文被取消是硬中断，没有写回窗口
// （见 agent/wrapup.go 的收尾语义）。所以这里先给 worker 投递一条收尾通知，让它在
// 下一个工具调用边界把结论写回，宽限期到了再真正取消。
//
// 宽限期是【有界】的：到期必取消，一次 kill 最多让这条 work 多活 e.killSettleGrace
// （生产 = KillSettleGrace），不会永远挂着。worker 若在宽限期内自己收场（结论已落库、
// 意图已结算），取消动作会被跳过 —— 那是更好的结果。
func (e *Engine) KillWork(intentID int64) error {
	e.workMu.Lock()
	run := e.work[intentID]
	e.workMu.Unlock()
	if run == nil {
		return fmt.Errorf("意图 %d 当前没有运行中的 work（可能已结束或未被领取）", intentID)
	}
	// 背后没有 worker 的句柄（没有任务上下文）无从收尾：直接取消。
	if run.task == nil {
		run.cancel(agent.AbortKilledByPlanner)
		return nil
	}
	// 先投递收尾通知（走与纠偏同一条通道：worker 在下一个工具调用边界取走它）。
	// 这条通知只对本次执行有意义，所以不落库——落库会在下一次重跑时变成一条过期的
	// 「即将终止」。
	if err := e.enqueueSteer(intentID, killSettlePrompt); err != nil {
		log.Printf("[kill] intent #%d 无法投递收尾通知: %v", intentID, err)
	}
	go e.cancelAfterSettleGrace(intentID, run)
	return nil
}

// cancelAfterSettleGrace cancels a killed work once the settle grace expires,
// unless the work finished on its own first.
func (e *Engine) cancelAfterSettleGrace(intentID int64, run *workExecution) {
	timer := time.NewTimer(e.killSettleGrace)
	defer timer.Stop()
	select {
	case <-run.finished:
		return // 宽限期内自己收场了：结论已落库，不必再取消
	case <-timer.C:
	}
	e.workMu.Lock()
	defer e.workMu.Unlock()
	select {
	case <-run.finished:
		return // 竞态：worker 恰好在到点瞬间返回
	default:
	}
	if e.work[intentID] != run {
		return // 已经 detach：没有可取消的句柄了
	}
	run.cancel(agent.AbortKilledByPlanner)
}

// reopenStoppedIntent puts a stopped intent back on the frontier so a worker
// can claim it again.
//
// 边界与「额度阻塞重开」完全一致（server/manager.go 的 ReplaceTaskLLMProfiles）：
// 任务已进终态（done/failed/timeout）时不重开——那里没有 worker 会跑，重开只会
// 把一条永远不会被执行的意图留在 open 状态（死状态）。
func (e *Engine) reopenStoppedIntent(t *Task, intentID int64) bool {
	if t == nil {
		return false
	}
	if e.isTaskTerminal(t) {
		return false
	}
	reopened, err := t.Store.ReopenIntent(intentID)
	if err != nil {
		log.Printf("[engine] task %s 意图 #%d 重开失败: %v", t.ID, intentID, err)
		return false
	}
	return reopened
}

// isTaskTerminal reports whether the task has reached a terminal status.
//
// 判据与「额度阻塞重开」那条路径同源（PG 的 tasks.status）：读不到任务行时按
// 【已终态】处理——那条路径读不到任务也是直接返回、不重开，这里保持同一边界
// （宁可少重开，不要在死任务上造一条没人执行的意图）。
func (e *Engine) isTaskTerminal(t *Task) bool {
	if t == nil || e.m == nil {
		return true
	}
	return e.m.taskIsTerminal(t.ID)
}

// ---------- 策略库（L4）的宿主侧接线 ----------

// strategyContextProvider 造出「给 planner 注入策略摘要」的宿主侧回调。
//
// 口径（计划 Task 6 Step 4）：
//   - 快照按 task_id 存 ⇒ 组内成员天然用同一份策略版本（design §3.3）；
//   - 快照**生成一次并复用**，不是每轮重算（每轮重算会让 planner 看到的策略集
//     漂移，且与「组内同版本」冲突）；
//   - 只渲染摘要（name + summary + utility），**绝不渲染 steps** —— steps 是命令
//     模板，进了上下文就等于「把可执行产物塞进上下文」（反模式 8）。
//     结构性保证：渲染入参 db.StrategySnapshotEntry **没有 steps 字段** ⇒ 注入
//     路径拿不到策略正文。
func (e *Engine) strategyContextProvider() func(taskID int64) string {
	return func(taskID int64) string {
		if e == nil || e.m == nil || e.m.pg == nil || taskID <= 0 {
			return ""
		}
		entries, err := e.m.pg.EnsureTaskStrategySnapshot(taskID)
		if err != nil {
			log.Printf("[strategy] 生成任务 %d 的策略快照失败: %v", taskID, err)
			return ""
		}
		return agent.RenderStrategySummaries(entries)
	}
}

// ownerContextProvider 是「给 planner 注入 Owner 偏好子集」的宿主侧回调
// （J-01，0.15.219）：四级记忆按 chat > task-hall > project > owner 合并后的
// 与任务相关键值（任务→委派→项目链路取项目级；空串=无相关记忆不注入）。
// 读失败只瘦掉本块（态势增强层），不影响规划。
func (e *Engine) ownerContextProvider() func(taskID int64) string {
	return func(taskID int64) string {
		// e.m/pg 判空在闭包内惰性做（与 strategyContextProvider 同款）——
		// NewEngine(nil) 的轻量构造（cancelcause 测试等）没有 Manager，
		// 装配期解引用会把整个进程带走（2026-12-06 回归实证）。
		if e == nil || e.m == nil || e.m.pg == nil || taskID <= 0 {
			return ""
		}
		mem := NewPersonalMemory(e.m.pg)
		if mem == nil {
			return ""
		}
		block, err := mem.ResolveForTask(taskID)
		if err != nil {
			log.Printf("[personal] 任务 %d 的 Owner 偏好解析失败: %v", taskID, err)
			return ""
		}
		return block
	}
}

// wireStrategyContext 给 planner 装上策略摘要注入回调（宿主侧，只装一次）。
func (e *Engine) wireStrategyContext(pl *agent.Planner) {
	if e == nil || pl == nil {
		return
	}
	if _, loaded := e.strategyWired.LoadOrStore(pl, struct{}{}); loaded {
		return // 已装过
	}
	if e.strategyProvider != nil {
		pl.SetStrategyContextProvider(e.strategyProvider)
	}
	// J-01（0.15.219）Owner 偏好注入：同一守卫下装第六个回调——只读块（白名单
	// 键、四级合并、与任务相关）。nil provider = 不注入（记忆层未装配场景）。
	if e.ownerProvider != nil {
		pl.SetOwnerContextProvider(e.ownerProvider)
	}
	// I-02（0.15.212）Playbook 先例注入：与策略摘要同一守卫下装第四个回调——
	// 只读块（≤3 条，带 playbook_id），每轮现取。空串 = 不注入。
	pl.SetPlaybookContextProvider(e.playbookContextBlock)
	// I-03（0.15.213）历史打法（KB Top-3）注入：同一守卫下装第五个回调——
	// 只读块（≤3 条，每条带 strategy_id 引用，与策略摘要块按 id 去重）。
	e.wireKBContext(pl)
	// 业务建模摘要段 + 偏锋判据段（合并施工 G-19）：同一 LoadOrStore 守卫下
	// 装第二个回调——两段共用一个注入口（situational 尾部），每轮现取。
	pl.SetSituationAppendProvider(e.situationAppendProvider)
	// 0.15.13：planner 补挂 guard hook——基线预检/短路表/拦截规则/审计链此前
	// 只盖 worker 与 chat（SoD 覆盖边界文档留档的最大缺口）。同一 LoadOrStore
	// 守卫下装第三个回调；SoD 链仍只挂 worker。
	pl.SetGuardProvider(e.taskGuardHooks)
}

// taskGuardHooks 是 SetGuardProvider 的实现：按任务号取任务 guard 的 hook
// registry。任务不在册/无 guard（离线测试场景）返回 nil = 不挂。
//
// SEC-01（A-03 第一批，0.15.95）：返回前套 SoD 链（WrapHookRunner，链未安装时
// 原样返回）——planner 的工具调用从本项起与 worker 走同一条
// 规整器提议→代码裁决→一次性凭证→执行器验凭证链；无链部署行为不变。
func (e *Engine) taskGuardHooks(taskID int64) harness.HookRunner {
	if e == nil || e.m == nil || taskID <= 0 {
		return nil
	}
	t, ok := e.m.Task(strconv.FormatInt(taskID, 10))
	if !ok || t == nil || t.Guard == nil {
		return nil
	}
	return WrapHookRunner(t.Guard.Hooks())
}

// attributeSubTaskOutcome 给这个任务跑一轮子任务级归因，并把结论路由成待裁决的提议。
//
// 归因器**只写 usage / evidence / proposal，绝不写 strategies.state** —— 晋级是
// 裁决写，只能在宿主侧发生（auto-permission-tiers §4.2）。这里只把归因器接到
// 生产路径上，不动它的任何判据。
//
// 归因失败**不打断**意图结算：归因是旁路（诊断 + 提议），失败只少一条提议，
// 不该让一次已经跑完的 worker 变成失败。
func (e *Engine) attributeSubTaskOutcome(taskID int64) {
	if e == nil || e.m == nil || e.m.pg == nil || taskID <= 0 {
		return
	}
	attrs, err := AttributeSubTasks(e.m.pg, taskID)
	if err != nil {
		log.Printf("[strategy] 任务 %d 的子任务归因失败: %v", taskID, err)
		return
	}
	ids, err := ProposeFromAttributions(e.m.pg, taskID, attrs)
	if err != nil {
		log.Printf("[strategy] 任务 %d 的归因提议路由失败: %v", taskID, err)
		return
	}
	if len(ids) > 0 {
		log.Printf("[strategy] 任务 %d 归因出 %d 条待裁决提议", taskID, len(ids))
	}
}

// emitAuditSummary 在任务落终态时产出操作审计摘要（v4.1 §3 收尾报告）。
// 回调未装配 / panic 都不影响终态主链路（best-effort）。
func (e *Engine) emitAuditSummary(t *Task) {
	if e == nil || e.AuditSummary == nil || t == nil {
		return
	}
	defer func() {
		// A7（方案 v10 §15）：吞 panic 但必须留痕——同文件两个观察者
		// （ActivityMirror / DenialWatcher）recover 时都带日志，这里对齐口径；
		// 静默吞掉会让审计摘要缺失无从归因。
		if r := recover(); r != nil {
			log.Printf("[audit] task %s 审计摘要 panic: %v", t.ID, r)
		}
	}()
	e.AuditSummary(t)
}

// emitTaskTokenTotal 在任务落终态时播报本任务的 token 总量（方案 v10 §6 W9）。
//
// 口径：total = input + output。缓存两列**不再另加** —— llmrec 落库的是 SDK
// 规范化后的 Usage，cache_read/cache_write 已折进 input（OpenAI 的 cached_tokens
// 本就在 prompt_tokens 里），四列相加会把缓存前缀算两遍（见 db.TotalTokensForTask）。
// 挂在收尾的同一批终态点（settleIntentsOnConclude / emitAuditSummary 已挂处），
// best-effort：读数失败只记日志，不影响收尾主链路。
func (e *Engine) emitTaskTokenTotal(t *Task) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return
	}
	total, err := e.m.pg.TotalTokensForTask(t.ID)
	if err != nil {
		log.Printf("[conclude] task %s token 总量统计失败: %v", t.ID, err)
		return
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("本任务 token 总量（input+output，缓存含在 input）：%d", total)})
	// Veto exporter（0.15.32，批次 E1）：任务终态导出 reartex_pentest_v1
	// responses——挂在 token 总量播报旁 = 四个终态落点（停滞/goalless/超时/常规）
	// 全覆盖且只跑一次。best-effort，失败不影响终态。
	if s := e.vetoServer; s != nil {
		s.ExportVetoResponses(t)
		// Amber 经验写入（0.15.39，批次 J1）：任务终态把结构化经验摘要写进
		// Amber 隔离区（agent 通道，晋升走 curator/人工）。开关默认关。
		s.amberWriteTaskExperience(t)
	}
	// I-01（0.15.211）Knowledge Engine：任务终态提取候选经验（quarantined 态
	// 入库，晋级走既有 Curator）。best-effort：失败只记日志，不影响终态。
	e.knowledgeExtractBestEffort(t)
	// ARCH-3.3 终态渲染闭环：0 Token 确定性报告 + 证据包 + 有界无头 PNG；
	// 挂在同一汇合点 = 四个终态落点 + 超时全覆盖且只跑一次，失败 best-effort
	// 降级留痕，不改上面 veto/amber/knowledge 既有行为。
	e.emitFinalizationExport(t)
}

// knowledgeExtractBestEffort 在任务终态跑一次候选经验提取（I-01 学习闭环上游）。
// 与 veto exporter / amber 写入同挂 emitTaskTokenTotal 汇合点——四个终态落点
// 全覆盖且只随任务终态跑一次；失败只记日志，不阻塞终态（卡面验收 1 后半）。
func (e *Engine) knowledgeExtractBestEffort(t *Task) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return
	}
	numeric, ok := e.taskNumericID(t)
	if !ok {
		return
	}
	ke := NewKnowledgeEngine(e.m.pg)
	cands, err := ke.ExtractOnTaskSettle(context.Background(), numeric)
	if err != nil {
		log.Printf("[knowledge] 任务 %s 候选经验提取失败（不阻塞终态）: %v", t.ID, err)
		return
	}
	if len(cands) > 0 {
		log.Printf("[knowledge] 任务 %s 提取候选经验 %d 条（quarantined，待 Curator 晋级）", t.ID, len(cands))
	}
}

// amberWriteTaskExperience 把任务终态经验摘要写进 Amber（best-effort，开关关/
// 未部署时静默跳过）。
func (s *Server) amberWriteTaskExperience(t *Task) {
	if !s.amberEnabled() {
		return
	}
	resp, err := s.VetoResponseForTask(taskNumericIDOf(t))
	if err != nil {
		log.Printf("[amber] 任务 %s 经验汇总失败（跳过）: %s", t.ID, redactExternalTransportError(err))
		return
	}
	scope := fmt.Sprintf("reartex:specialize:task-%s", t.ID)
	body := fmt.Sprintf("任务「%s」终态=%s：确认漏洞类别 %v，复测确认 %d 次，工具调用 %d，token %d，SoD 链有效=%v",
		taskDisplayName(t), t.lifecycleSnapshot().Status,
		resp["confirmed_vuln_classes"], resp["retest_confirmed_count"],
		resp["tool_calls"], resp["total_tokens"], resp["sod_chain_valid"])
	if _, err := s.amberWrite(scope, body, "task-"+t.ID); err != nil {
		log.Printf("[amber] 任务 %s 经验写入失败（隔离区未启用或服务不在）: %s", t.ID, redactExternalTransportError(err))
		return
	}
	log.Printf("[amber] 任务 %s 经验已写入隔离区（scope=%s）", t.ID, scope)
}

// taskNumericIDOf / taskDisplayName 局部助手。
func taskNumericIDOf(t *Task) int64 {
	id, _ := strconv.ParseInt(strings.TrimSpace(t.ID), 10, 64)
	return id
}

func taskDisplayName(t *Task) string {
	if strings.TrimSpace(t.Name) != "" {
		return t.Name
	}
	return t.Description
}

// serverRef 返回引擎背书的 server 引用（engine 无法直接持有 server——由 server
// 在装配期回填；未回填 = exporter 不跑，零影响）。
func (e *Engine) serverRef() *Server { return e.vetoServer }

// freezeReplayCorpus 冻结这个任务的重放语料（一次性、可重入）。
//
// 为什么在【任务】终态冻结而不是【意图】终态：语料是「一次运行的世界快照」，
// 只有整个任务跑完（或被收尾）时这个世界才是定格的；按意图冻会得到半截世界的
// 语料，重放闸门拿它比就没有意义（计划 Task 4 Step 6）。
//
// 冻结失败要能重试 ⇒ 记账只在成功后落。
func (e *Engine) freezeReplayCorpus(taskID string) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	numeric, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || numeric <= 0 {
		return
	}
	if _, loaded := e.replayFrozen.LoadOrStore(taskID, struct{}{}); loaded {
		return // 已冻过
	}
	if err := freezeTaskReplayCorpus(e.m.pg, numeric); err != nil {
		e.replayFrozen.Delete(taskID)
		log.Printf("[strategy] 任务 %s 冻结重放语料失败: %v", taskID, err)
		return
	}
	log.Printf("[strategy] 任务 %s 的重放语料已冻结", taskID)
}

// freezeTaskReplayCorpus 写一条重放语料案例：资产签名 + 命中的里程碑 + 漏洞结局。
//
// 冻结 = 不可变：FreezeReplayCorpus 走 ON CONFLICT DO NOTHING ⇒ 第二次冻结不
// 覆盖已有案例（计划 Task 4 Step 5）。
func freezeTaskReplayCorpus(pg *db.DB, taskID int64) error {
	sig, err := pg.Assets().TaskAssetSignature(taskID)
	if err != nil {
		return fmt.Errorf("算任务资产签名失败: %w", err)
	}
	milestones, err := TaskReplayMilestones(pg, taskID)
	if err != nil {
		return err
	}
	outcomes, err := TaskReplayOutcomes(pg, taskID)
	if err != nil {
		return err
	}
	return pg.FreezeReplayCorpus(taskID, sig, milestones, outcomes)
}

// Broadcaster exposes the engine's live activity pub/sub (used by the SSE handler).
func (e *Engine) Broadcaster() *Broadcaster { return e.bc }

// emitActivity persists one captured step AND fans it out to live subscribers,
// from a single point so storage and the SSE stream never diverge.
func (e *Engine) emitActivity(t *Task, r db.Activity) db.Activity {
	id, err := e.appendActivity(t, r)
	if err != nil {
		// NO LONGER SILENT: dropping a record breaks command↔result pairing in the
		// trace — a tool_use whose tool_result was lost shows as "执行中" forever, and
		// a lost 'result'/'round' record leaves the session with no summary ("无总结").
		// Everything needed to分析根因 goes into ONE error-level line: reason class,
		// summary preview, running drop count for this task, and — on the FK case — a
		// live probe of WHY the parent exploration is unreachable.
		n := e.bumpDrop(t.ID)
		diag := ""
		// On the FK-parent failure (23503) probe the live DB so the log records WHY the
		// exploration is unreachable (row gone / wrong expID) instead of just that it is.
		if isFKViolation(err) {
			storeID := t.Store.ID()
			if exists, refs, maxID, dErr := e.m.pg.ExplorationDiag(storeID); dErr != nil {
				diag = fmt.Sprintf(" | FK诊断查询失败(store.expID=%d task.ExpID=%d): %v", storeID, t.ExpID, dErr)
			} else {
				diag = fmt.Sprintf(" | FK诊断: store.expID=%d task.ExpID=%d exploration存在=%v 引用它的task数=%d MAX(exploration.id)=%d",
					storeID, t.ExpID, exists, refs, maxID)
			}
		}
		log.Printf("[activity] task %s 丢弃活动记录(该任务累计第 %d 条) worker=%s kind=%s tool=%s tuid=%s reason=%s summary=%q: %v%s",
			t.ID, n, r.Worker, r.Kind, r.Tool, r.ToolUseID, dropReason(err), preview(r.Summary, 80), err, diag)
		e.touch(t.ID)
		return r
	}
	r.ID = id
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	e.bc.Publish(t.ID, r)
	// B6 升级路径观察点：工具调用被拒（拦截规则/SoD 链的「Blocked by hook」）
	// 都从这里经过——同一 (task, tool, reason_code, intent) 连续 ≥3 次 ⇒ 该意图
	// 转 blocked + 会话播报，止损撞墙循环。异步、吞 panic（best-effort 观察者）。
	if r.Kind == "tool_result" && r.IsError && strings.Contains(r.Summary, "Blocked by hook") && e.DenialWatcher != nil {
		watcher := e.DenialWatcher
		// 被拒调用所属的意图 id：worker 写 tool_result 时带上了 NodeID（agent/worker.go
		// 的 emitWrap 统一填意图 id）⇒ 升级路径能只阻断撞墙的那一条意图，不牵连
		// 同任务的其它在跑意图。NodeID 为空（planner/mainagent 等无意图的泳道）
		// ⇒ 0 = 意图未知，宿主只发升级播报、不阻断任何意图。
		var intentID int64
		if r.NodeID != nil {
			intentID = *r.NodeID
		}
		go func() {
		defer serverRecover("engine")()
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("[escalation] panic（task %s）: %v", t.ID, rec)
				}
			}()
			watcher(t.ID, r.Tool, r.Summary, intentID)
		}()
	}
	if r.Kind == "tool_result" && !r.IsError && e.ToolSuccessWatcher != nil {
		// C-ESC-1：成功即清该 (task, tool, intent) 的连续拒绝计数。
		watcher := e.ToolSuccessWatcher
		var intentID int64
		if r.NodeID != nil {
			intentID = *r.NodeID
		}
		go func() {
		defer serverRecover("engine")()
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("[escalation] 成功清零 panic（task %s）: %v", t.ID, rec)
				}
			}()
			watcher(t.ID, r.Tool, intentID)
		}()
	}
	if e.ActivityMirror != nil {
		// 总控/群聊播报：镜像规则在回调内部（session_task_mirror.go），这里只转发。
		// best-effort：回调自身吞错，panic 也不能拖垮引擎主链路。
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("[activity-mirror] panic（task %s）: %v", t.ID, rec)
				}
			}()
			e.ActivityMirror(t.ID, r)
		}()
	}
	e.touch(t.ID)
	return r
}

// appendActivity persists one activity row, retrying briefly on write failure.
// Concurrent planner + worker inserts into the same exploration's activity log
// occasionally fail; a couple of quick retries recover most. Crucially, every
// failure is now LOGGED (it used to be swallowed by an `if err == nil`), so the
// underlying DB error is finally visible for diagnosis.
func (e *Engine) appendActivity(t *Task, r db.Activity) (int64, error) {
	var id int64
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if id, err = t.Store.AppendActivity(r); err == nil {
			if attempt > 1 {
				log.Printf("[activity] task %s 写入第 %d 次重试成功 (worker=%s kind=%s tool=%s)",
					t.ID, attempt, r.Worker, r.Kind, r.Tool)
			}
			return id, nil
		}
		log.Printf("[activity] task %s 写入失败 (第 %d/3 次, worker=%s kind=%s tool=%s expID=%d): %v",
			t.ID, attempt, r.Worker, r.Kind, r.Tool, t.Store.ID(), err)
		time.Sleep(time.Duration(attempt) * 25 * time.Millisecond)
	}
	return 0, err
}

// SetReadiness wires the global "an LLM provider is configured" predicate (read by
// Ready() / the llm_configured indicator). Called once at startup.
func (e *Engine) SetReadiness(fn func() bool) { e.readiness = fn }

// SetOnLLMQuotaExhaustedSync 装配收尾路径的同步额度自动暂停回调（由
// installRuntimeDeps 调用）。nil 表示卸载/未装配。
func (e *Engine) SetOnLLMQuotaExhaustedSync(fn func(taskID string) error) {
	e.OnLLMQuotaExhaustedSync = fn
}

// agentResolver 是解析器与其权威标志的原子快照（0.15.21 竞态修复：注入可能
// 晚于任务 goroutine 的首次读取，见 resolvePtr 注释）。
type agentResolver struct {
	fn            func(t *Task) (*agent.Planner, *agent.Worker)
	authoritative bool
}

// SetAgentResolver installs a per-task planner/worker resolver (wired by the server).
// 原子注入：任何时刻 Store 都与并发读安全（旧「启动前接线无需锁」的时序约定作废
// ——restoreTaskRuntimes 在 New() 里就会拉起读取方）。
func (e *Engine) SetAgentResolver(fn func(t *Task) (*agent.Planner, *agent.Worker)) {
	e.resolvePtr.Store(&agentResolver{fn: fn})
}

// SetAuthoritativeAgentResolver installs a resolver whose nil result must not
// fall through to the global provider. Task-level failover chains use this so a
// fully exhausted chain cannot silently bypass its configured boundary.
func (e *Engine) SetAuthoritativeAgentResolver(fn func(t *Task) (*agent.Planner, *agent.Worker)) {
	e.resolvePtr.Store(&agentResolver{fn: fn, authoritative: true})
}

// snapshotFor returns the planner/worker a task should run on, from the task-router
// resolver. nil,nil means the task is deliberately unavailable (e.g. an exhausted
// failover chain); there is no global-pair fallback.
func (e *Engine) snapshotFor(t *Task) (*agent.Planner, *agent.Worker) {
	rs := e.resolvePtr.Load()
	if rs == nil || rs.fn == nil {
		return nil, nil
	}
	p, w := rs.fn(t)
	if (p != nil && w != nil) || rs.authoritative {
		return p, w
	}
	return nil, nil
}

// Ready reports whether a global LLM provider is configured (via the readiness
// predicate wired at startup).
func (e *Engine) Ready() bool {
	return e.readiness != nil && e.readiness()
}

// ReadyFor reports whether a specific task can resolve a planner/worker pair.
// An explicit task profile chain can be runnable even when no global default
// provider is configured, so task status must not rely on Ready alone.
func (e *Engine) ReadyFor(t *Task) bool {
	p, w := e.snapshotFor(t)
	return p != nil && w != nil
}

// stagnationThreshold 是 C4 停滞闸的阈值：连续这么多个「收尾写回 0 事实 0 资产
// 0 漏洞」的意图 ⇒ 进入收尾评估（wrapup）。代码常量（安全/收敛语义不进配置面）。
const stagnationThreshold = 6

// wrapupConcludeRounds 是收尾评估轮的上限：连续这么多轮规划仍 0 新意图且未
// prove_goal ⇒ 确定性落 done(concluded)——边际收益递减，继续规划只是烧钱。
const wrapupConcludeRounds = 2

// taskStagnation 是一个任务的停滞状态。
type taskStagnation struct {
	zeroWrites   int  // 连续零产出收尾的意图数
	wrapup       bool // 收尾评估模式（planner 本轮允许 conclude/0 意图）
	wrapupRounds int  // 进入收尾评估后跑了几轮规划（仍 0 产出则递增）
	// 确定性无进展窗口（0.18.51）：以有效产出（confirmed/verified fact 或
	// confirmed finding）为锚点，不做 LLM 判定。
	lastEffectiveAtDB time.Time // 已见有效节点的 MAX(updated_at)（DB 内单调探针）
	progressAnchor    time.Time // 上次有效产出/窗口起算时刻（分钟维度）
	noProgressRounds  int       // 自上次有效产出以来的规划轮数
	noProgressPaused  bool      // 本窗口已触发自动暂停（人工 resume 清除）
}

func (e *Engine) stagnationOf(taskID string) *taskStagnation {
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	if e.stagnation == nil {
		e.stagnation = map[string]*taskStagnation{}
	}
	if st, ok := e.stagnation[taskID]; ok {
		return st
	}
	st := &taskStagnation{}
	e.stagnation[taskID] = st
	return st
}

// intentExtendBudget 是软着陆的延期上限（v6 用户拍板：3 次，每次满预算重开）。
const intentExtendBudget = 3

// intentExtendSupervisorBudget 是监督者（auto）延期的上限（v7：5 次——比
// D1 软着陆的 3 次宽一档，第 6 次起转人工）。
const intentExtendSupervisorBudget = 5

// isTerminalIntentState 报告一个意图状态是否终态（与 db 层 CompareAndSetIntentState
// 的 terminal 判定同口径；引擎侧只读，不重复造第二份 SQL）。
// deleted 也是终态（与 db.IsSettledIntentState 对齐；软删除后的意图不再回写）。
func isTerminalIntentState(state string) bool {
	return state == "done" || state == "blocked" || state == "exhausted" || state == "stopped" || state == "deleted"
}

// tryLockIntentOps 取该任务的意图转换互斥锁（方案 v9.2 §3.5-F2）。返回 nil =
// 已有转换在飞（调用方按冲突处理：extend 放弃本轮、finalize 幂等读回）；
// 非 nil = 已持锁，调用方负责 Unlock。
func (e *Engine) tryLockIntentOps(taskID string) *sync.Mutex {
	muAny, _ := e.intentOps.LoadOrStore(taskID, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	if mu.TryLock() {
		return mu
	}
	return nil
}

// tryExtendActiveIntent 判定「预算到线但正要出成果」的意图是否延期续跑：
// 本轮有有效写回（事实/资产/finding 至少一项）且延期未超限 ⇒ 意图转回 open、
// 播报延期、返回 true（调用方跳过 exhausted 落库）。
//
// ⚠️ 调用方（worker finalize）必须已持有该任务的 intentOps 锁——本函数不再
// 自取（重入 TryLock 必失败会把 D1 软着陆整个废掉）。
func (e *Engine) tryExtendActiveIntent(t *Task, intentID int64, wrote agent.WriteCounts, workerName string, reason harness.TerminalReason, owner string) bool {
	if wrote.Facts+wrote.Assets+wrote.Findings <= 0 {
		return false // 本轮零产出：照旧 exhausted
	}
	e.stagnationMu.Lock()
	if e.intentExtends == nil {
		e.intentExtends = map[string]int{}
	}
	key := t.ID + ":" + fmt.Sprintf("%d", intentID)
	if e.intentExtends[key] >= intentExtendBudget {
		e.stagnationMu.Unlock()
		return false
	}
	e.intentExtends[key]++
	n := e.intentExtends[key]
	e.stagnationMu.Unlock()
	if err := settleIntentState(t.Store, intentID, "running", "open", owner); err != nil {
		log.Printf("[extend] task %s intent %d 转回 open 失败（照旧 exhausted）: %v", t.ID, intentID, err)
		return false
	}
	why := "步数上限"
	if reason == harness.ReasonTimeout {
		why = "运行超时"
	}
	summary := fmt.Sprintf("【意图延期】意图 #%d 在 %s 到线前仍有持续产出（本轮写回 %s），已重开续跑（第 %d/%d 次延期）——有收获就让它跑完", intentID, why, wrote.String(), n, intentExtendBudget)
	log.Printf("[extend] task %s %s", t.ID, summary)
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	return true
}

// recentConclusionWindow 是三门收敛的「产出期」窗口：任务在该窗口内有过
// 结论物写回 ⇒ 零产出到线不立即收尾。
const recentConclusionWindow = 20 * time.Minute

// recentConclusion 报告任务最近是否有结论物入账（锁外查询——调用方
// noteIntentWriteBack 持有 stagnationMu，这里只读内存时间戳）。
// ⚠️ 修复（0.15.40）：此前函数体内自己 Lock/Unlock 同一把 stagnationMu——
// 不可重入互斥锁被重入 = 永久死锁（sync.Mutex 无所有者概念，重入即阻塞）。
// 触发史：任一任务连续 6 个零产出意图收尾即引爆，Engine 单例锁 ⇒ 全平台
// planner/worker 循环永久阻塞（远程部署 11-20 实锤）。调用约定：**必须在
// 持 stagnationMu 状态下调用**，函数名加 Locked 后缀明示。
func (e *Engine) recentConclusionLocked(t *Task) bool {
	last, ok := e.lastConclusionAt[t.ID]
	return ok && time.Since(last) < recentConclusionWindow
}

// noteIntentWriteBack 是 C4 的记账点：意图终态收尾时按写回量更新停滞状态。
// 0.18.51 不变量修复：有效产出（B 口径：confirmed/verified fact 或 confirmed
// finding）到来才清零并退出 wrapup；wrapup 期间零产出计数继续累计，任何非
// 有效写回都不再清掉 wrapup。无进展窗口在意图结算边界一并判定。
func (e *Engine) noteIntentWriteBack(t *Task, wrote agent.WriteCounts) {
	if t == nil {
		return
	}
	st := e.stagnationOf(t.ID)
	snap, qerr := queryEffectiveOutput(t)
	now := e.stallNow()
	e.stagnationMu.Lock()
	if e.lastConclusionAt == nil {
		e.lastConclusionAt = map[string]time.Time{}
	}
	if qerr != nil {
		e.stagnationMu.Unlock()
		log.Printf("[stagnation] task %s 读取有效产出失败，跳过本次记账: %v", t.ID, qerr)
		return
	}
	if applyEffectiveSnapshotLocked(st, snap, now) {
		wasWrapup := resetStagnationForProgressLocked(st, snap, now)
		if wasWrapup {
			stagnationCounters.wrapupResets.Add(1)
		}
		if wrote.Findings+wrote.Assets > 0 {
			// D2 三门收敛：结论物（finding/资产）入账时刻——收尾判定的
			// 「产出期」依据（事实量大不等于接近结论，结论物才算）。
			e.lastConclusionAt[t.ID] = now
		}
		e.stagnationMu.Unlock()
		log.Printf("[stagnation] task %s 检测到有效产出（confirmed/verified fact 或 confirmed finding），清零停滞计数与无进展窗口", t.ID)
		return
	}
	// 本轮结算没有新的有效产出。
	stagnationCounters.zeroWrites.Add(1)
	if st.progressAnchor.IsZero() {
		st.progressAnchor = now
	}
	if st.wrapup {
		// 不变量修复：wrapup 期间零产出计数继续累计；任意非有效写回都不清掉
		// wrapup（只由有效产出退出）。
		st.zeroWrites++
		e.stagnationMu.Unlock()
		e.maybePauseNoProgress(t, progressBoundarySettlement)
		return
	}
	if wrote.Total() > 0 {
		// 既有 C4 判据（不改口径）：非 wrapup 态任一 raw 写回都算「非零写回」，
		// 清零连续零写回计数；但它不是有效产出，不重置无进展窗口。
		st.zeroWrites = 0
		if wrote.Findings+wrote.Assets > 0 {
			e.lastConclusionAt[t.ID] = now
		}
		e.stagnationMu.Unlock()
		e.maybePauseNoProgress(t, progressBoundarySettlement)
		return
	}
	st.zeroWrites++
	// D2 三门收敛（d2d 借鉴）：零产出计数到线 ≠ 立即收尾——任务近期有过
	// 结论物入账（finding/资产/事实）说明整体仍在产出期，「有 churn 不关」。
	// 推迟本轮判定，不重置计数（连续性还在）。
	if st.zeroWrites >= stagnationThreshold && e.recentConclusionLocked(t) {
		log.Printf("[stagnation] task %s 零产出到线但近期有结论物入账——收尾判定推迟（三门收敛）", t.ID)
		e.stagnationMu.Unlock()
		e.maybePauseNoProgress(t, progressBoundarySettlement)
		return
	}
	if st.zeroWrites < stagnationThreshold {
		e.stagnationMu.Unlock()
		e.maybePauseNoProgress(t, progressBoundarySettlement)
		return
	}
	st.wrapup = true
	st.wrapupRounds = 0
	stagnationCounters.wrapupTriggered.Add(1)
	zeroWrites := st.zeroWrites
	e.stagnationMu.Unlock()
	summary := fmt.Sprintf("【收尾评估】已连续 %d 个意图零产出（写回 0 事实 0 资产 0 漏洞）。进入收尾评估轮：请判定目标是否已实质达成——要么 prove_goal（有证据），要么停止派新方向并给出如实的 partial 结论；本轮允许 0 意图产出。", zeroWrites)
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	// 注入 wrapup 触发：下一轮 planner 读到收尾评估指令（C5 的例外口）。
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "wrapup",
		Summary: "连续零产出，进入收尾评估"})
	t.trigMu.Unlock()
	log.Printf("[stagnation] task %s 连续 %d 个零产出意图，进入收尾评估", t.ID, zeroWrites)
	e.maybePauseNoProgress(t, progressBoundarySettlement)
}

// noteWrapupRoundResult 是收尾评估轮的结算：本轮是否仍在推进改用「本轮是否
// 有有效产出」判定（B 口径），新意图本身不再清零 wrapupRounds；无有效产出则
// 轮数递增，达到上限走既有确定性收尾 done(concluded)。无进展窗口先于收尾判定：
// 命中即只暂停、绝不写 done/timeout。
func (e *Engine) noteWrapupRoundResult(t *Task, intentsBefore int) {
	_ = intentsBefore // 0.18.51：新意图数不再作为「仍在推进」的依据
	if t == nil {
		return
	}
	st := e.stagnationOf(t.ID)
	snap, qerr := queryEffectiveOutput(t)
	now := e.stallNow()
	if qerr != nil {
		log.Printf("[stagnation] task %s 规划轮读取有效产出失败，跳过本轮 wrapup 结算: %v", t.ID, qerr)
		e.maybePauseNoProgress(t, progressBoundaryPlanning)
		return
	}
	shouldSettle := false
	rounds := 0
	e.stagnationMu.Lock()
	if applyEffectiveSnapshotLocked(st, snap, now) {
		wasWrapup := resetStagnationForProgressLocked(st, snap, now)
		if wasWrapup {
			stagnationCounters.wrapupResets.Add(1)
		}
		e.stagnationMu.Unlock()
		log.Printf("[stagnation] task %s 有效产出恢复，退出收尾评估并重置无进展窗口", t.ID)
		// 有效产出已重置窗口：本轮规划边界不再计为无进展轮，也不触发暂停。
		return
	}
	if !st.wrapup {
		e.stagnationMu.Unlock()
		e.maybePauseNoProgress(t, progressBoundaryPlanning)
		return
	}
	// 在审验证仍存活 ⇒ 本轮不结算 wrapup、不递增 wrapupRounds、不落 done、
	// 不调暂停（验证会话胜出后 ApplyRetestVerdict 仍能改写结论）。
	if snap.InFlightValidation > 0 {
		e.stagnationMu.Unlock()
		log.Printf("[stagnation] task %s 仍有 %d 条验证在审，推迟收尾评估结算", t.ID, snap.InFlightValidation)
		return
	}
	st.wrapupRounds++
	rounds = st.wrapupRounds
	shouldSettle = st.wrapupRounds >= wrapupConcludeRounds
	if shouldSettle {
		st.wrapup = false
	}
	e.stagnationMu.Unlock()
	// 确定性无进展暂停优先于 C4 收尾：命中即返回，不写 done / timeout。
	if e.maybePauseNoProgress(t, progressBoundaryPlanning) {
		return
	}
	if !shouldSettle {
		return
	}
	log.Printf("[stagnation] task %s 收尾评估 %d 轮无有效产出 → 进入既有收尾判定", t.ID, rounds)
	// v0.10.1 门4：额度死态下的「连续零产出」全是堵死的假象——不收尾，转自动暂停。
	if e.refuseDoneIfQuotaBlocked(t, "停滞闸收尾") {
		return
	}

	// 确定性收尾（C4）：concluded marker fact + 活动播报 + 守卫落 done + 冻结 + 蒸馏。
	payload := map[string]any{
		"subtype": "conclusion",
		"summary": fmt.Sprintf("concluded: 连续 %d 个意图零产出、收尾评估 %d 轮无新方向——边际收益递减，任务有序收尾", stagnationThreshold, wrapupConcludeRounds),
		"detail":  "确定性停滞闸判定（非模型自评）。partial 结论以图上已确认的事实/发现为准；后续可经 reviveTask 续跑。",
	}
	if id, aerr := t.Store.AddNode(db.KindFact, payload, 5, "confirmed", "stagnation_gate", nil); aerr == nil {
		if origin, oerr := t.Store.OriginFactID(); oerr == nil && origin > 0 {
			_ = t.Store.Link(origin, db.RelYields, id)
		}
	}
	if won, err := e.m.SetTaskStatusGuarded(t.ID, "done"); err != nil || !won {
		log.Printf("[stagnation] task %s 落终态失败/已被判: %v", t.ID, err)
		return
	}
	// 写入前的完成闸可能把 done 改成 timeout。蒸馏只在真正记成 done 时做。
	// 评级已经在 SetTaskStatusGuarded 里按最终状态算过一次。
	timedOut := e.m.TaskStatus(t.ID) == "timeout"
	summary := fmt.Sprintf("【停滞闸】连续 %d 个零产出意图 + 收尾评估 %d 轮无新方向，任务收尾（done·concluded）", stagnationThreshold, wrapupConcludeRounds)
	if detail, ok := e.unmetTimeoutDetail(t, "【停滞闸】连续零产出，目标未全部达成，终态记 timeout"); timedOut && ok {
		summary = detail
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	e.settleIntentsOnConclude(t, "停滞闸收尾：连续零产出意图判定终态，残留非终态意图统一 stopped")
	e.freezeReplayCorpus(t.ID)
	if !timedOut && e.LegacyDistiller != nil {
		e.LegacyDistiller(t)
	}
	e.emitAuditSummary(t)
	e.emitTaskTokenTotal(t) // W9（方案 v10 §6）：终态播报 token 总量
}

// Run starts the planner loop + N worker loops for a task. The loops always run
// but no-op until an LLM is configured (so a task created while idle picks up
// automatically once LLM is set from the UI).
func (e *Engine) Run(ctx context.Context, t *Task) {
	workers := e.m.Workers()
	e.deleteMu.RLock()
	if e.IsDeleting(t.ID) {
		e.deleteMu.RUnlock()
		return
	}
	if _, loaded := e.started.LoadOrStore(t.ID, true); loaded {
		e.deleteMu.RUnlock()
		t.Notify() // already running — just nudge a planning round
		return
	}
	rt := e.registerTaskRoutines(ctx, t.ID, 1+workers)
	e.deleteMu.RUnlock()
	e.touch(t.ID)
	// D-04-W2（0.15.134）：能力注册表按任务清场——重启后 worker 编号/静态清单
	// 可能与上一轮不同，上一轮残留行会让防饿死反查把能力错记为「有人能做」
	// （真实可领的意图反而被饿死）。清场后由各 workerLoop 入口重新注册。
	// 仅在配置了能力源时发生：nil = 零 DB 写入，行为与从前一致。
	if e.WorkerCapabilitySource != nil {
		e.resetWorkerCapabilities(t)
	}
	runTaskRoutine(rt, func(loopCtx context.Context) { e.plannerLoop(loopCtx, t) })
	for i := 0; i < workers; i++ {
		name := fmt.Sprintf("work#%d", i+1)
		runTaskRoutine(rt, func(loopCtx context.Context) { e.workerLoop(loopCtx, t, name) })
	}
	e.startDeadlineCoordinator(ctx, t) // 任务级超时定时器(仅 timeout>0;去重)
	// 仅在「完全没有活动意图(open+running)」时才 kick 首轮规划。带种子意图的任务:种子已
	// 是 open,或已被上面刚起的 worker 抢先 claim 成 running——两种都算「有活干」,一律跳过
	// 首轮 planner,worker 直接领种子意图开跑,跑完由 NotifyDone/心跳唤醒 planner。
	// ⚠️ 不能用 Frontier(只数 open):worker 领取(open→running)与本检查存在竞态,会误 kick。
	// 重启自动恢复时也可能只剩 running 意图,同样应跳过。
	if has, _ := t.Store.HasActiveIntent(); !has {
		t.Notify() // kick the first planning round (acted on once LLM is ready)
	}
}

// plannerHeartbeatInterval 解析任务的 planner 心跳间隔。db.CreateTask 已归一
// (低于 600 一律抬到 600);这里再兜一次底,防内存态异常值。
func plannerHeartbeatInterval(t *Task) time.Duration {
	sec := t.PlanHeartbeatSeconds
	if sec < db.MinPlanHeartbeatSeconds { // 下限=默认=600(10min)
		sec = db.MinPlanHeartbeatSeconds
	}
	return time.Duration(sec) * time.Second
}

// resetPlannerTimer 安全重臂一个可能已触发的 Timer(标准 Stop→drain→Reset 模式)。
func resetPlannerTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

func (e *Engine) plannerLoop(ctx context.Context, t *Task) {
	interval := plannerHeartbeatInterval(t)
	// 心跳定时器在 loop 入口臂 = 从任务 start 计时:即使是跳过首轮 planner 的 seed 任务
	// (Run 里 frontier 非空不 kick 首轮)、这里一直阻塞,心跳也会在「任务 start + interval」
	// 触发第一轮规划。之后每次唤醒(边沿/心跳)都重臂 = 距上次任意规划触发的时长。
	heartbeat := time.NewTimer(interval)
	defer heartbeat.Stop()

	// runRound 跑一轮规划(含 debounce 合并 + 各 guard)。src 仅用于日志区分触发来源。
	runRound := func(src string) {
		// M2（方案 v10 §6 二期）：唤醒计次观测——按触发来源计数，先只记不拦。
		// 硬闸阈值等本观测的真实分布数据（防 E5 口径病：单一计数器单一来源键）。
		e.recordPlannerWake(t.ID, src)
		// debounce: coalesce a burst of changes into one planning round
		timer := time.NewTimer(e.debounce)
		defer timer.Stop()
	drain:
		for {
			select {
			case <-t.notify:
			case <-timer.C:
				break drain
			}
		}
		planner, _ := e.snapshotFor(t)
		if planner == nil {
			return // idle until LLM configured
		}
		// 策略上下文注入：宿主侧装配（计划 Task 6 Step 4）。
		//
		// 为什么在这里装：planner 实例由宿主侧构造（server/task_llm.go），但**注入
		// 装配**是宿主侧的责任 —— agent 包不该知道策略库在哪。引擎是 planner
		// 轮次的入口 ⇒ 在这里装，planner 每轮都拿到同一个 provider。
		e.wireStrategyContext(planner)
		if e.IsPaused(t.ID) {
			return // user-paused: don't plan
		}
		if e.IsDeleting(t.ID) {
			return
		}
		// terminal task (goals all met → done, or failed): the run is over. A
		// resume/nudge — e.g. auto-resume of the active task on restart — must NOT
		// re-plan (it would burn an LLM round and re-confirm a settled result).
		if isTerminalStatus(t.lifecycleSnapshot().Status) {
			return
		}
		// 任务级超时收尾中:丢弃普通唤醒——worker 收尾写回、Resume 的 Notify 都不再
		// 触发常规规划轮;终局那一轮由协调器(settleTask)直接驱动,不走这里。
		if e.isSettling(t.ID) {
			return
		}
		// goalless（人工直投）分支：任务已无 open 目标时 planner 不跑——跑了会重判
		// met→cancelExec 杀掉用户经主 agent 直投的意图。是否结束改由 frontier 决定：
		// 还有 open/running 意图 → 保持 running、静默等待；意图已全部跑干 → 落 done。
		// 整段纯 Go、不触发任何 LLM 调用，也不打规划轮 marker。
		if open, err := t.Store.HasOpenGoal(); err == nil && !open {
			t.drainTriggers() // 丢弃累积的 done/finding 触发，避免 goalless 长会话里无界增长
			if active, err := t.Store.HasActiveIntent(); err == nil && !active {
				// v0.10.1 门4：额度阻塞意图存在时不收尾（frontier「抽干」可能是全部
				// 被额度堵死的假象）——转自动暂停等人恢复。
				if e.refuseDoneIfQuotaBlocked(t, "goalless 收尾") {
					return
				}
				// v0.11.1 门5：零产出守卫——抽干但没有任何 fact/finding 写回不落 done
				//（防 LLM 幻觉收口：不执行工具直接宣布完成）。转暂停等人确认。
				if e.refuseDoneIfNoOutput(t, "goalless 收尾") {
					return
				}
				// frontier 抽干且无在跑意图 → 收尾。用 Guarded 版做 CAS，避免踩到并发的
				// pause/delete/超时收尾的状态转换。
				if won, err := e.m.SetTaskStatusGuarded(t.ID, "done"); err != nil {
					log.Printf("[goalless] task %s 收尾落 done 失败: %v", t.ID, err)
				} else if won {
					timedOut := e.m.TaskStatus(t.ID) == "timeout"
					summary := "目标已全部达成，直投意图已执行完毕，任务结束"
					if timedOut {
						summary = "【完成闸】拒绝记 done，终态记 timeout"
						if detail, ok := e.unmetTimeoutDetail(t, "【完成闸】目标未全部达成，拒绝记 done，终态记 timeout"); ok {
							summary = detail
						}
					}
					e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
					// 任务进入终态 ⇒ 冻结重放语料（计划 Task 4 Step 6）。
					e.freezeReplayCorpus(t.ID)
					// P5 传承图：终局蒸馏（异步，draft 待人工评审）。未达成改记 timeout 时不蒸馏。
					if !timedOut && e.LegacyDistiller != nil {
						e.LegacyDistiller(t)
					}
					e.emitAuditSummary(t)
					e.emitTaskTokenTotal(t) // W9（方案 v10 §6）：终态播报 token 总量
					// B①（方案 v10 §15）：终态洁癖补挂之一——goalless 落 done 同样清残留意图
					// （任务 #2 残留 19 意图的根因：5 条终态路径只接了 2 条）。
					e.settleIntentsOnConclude(t, "goalless 落 done：残留非终态意图统一 stopped")
				}
			}
			return // goalless 分支永不进入 planner.Plan
		}
		if !e.beginTaskOperation(t.ID) {
			return
		}
		defer e.decInflight(t.ID)
		e.stampFirstRun(t) // 首次真正规划 → 盖 first_run_at + 算 deadline(仅带 timeout 的任务)
		e.touch(t.ID)
		emit := func(r db.Activity) { e.emitActivity(t, r) }
		ectx := e.clockCtx(e.execContextFor(ctx, t.ID), t, false) // cancellable by Pause; 带任务 deadline
		if ectx.Err() != nil || e.IsDeleting(t.ID) {
			return
		}
		if e.Drained(t.ID) {
			// 软截止（0.15.54 语义）：停派新意图——触发器丢弃，已派发工作照常
			// 认领收尾（认领不再被拦）。
			_ = t.drainTriggers()
			// 0.15.55 收尾播报：软截止的完成判据是【意图清零】（不是「只剩
			// running」）——清零时播报一次，监督者/人据此走收尾（task_conclude
			// 或解除软截止恢复派发）。
			e.notifyDrainComplete(t)
			return
		}
		log.Printf("[planner] task %s 规划中…(%s 触发)", t.ID, src)
		// round marker: each Plan() is one planner round; emit a boundary so the
		// UI can separate rounds in the transcript (kind='round').
		e.emitActivity(t, db.Activity{Worker: "planner", Kind: "round",
			Summary: fmt.Sprintf("第 %d 轮规划", e.nextPlannerRound(t.ID))})
		// what fired this round (worker done / finding; may be several — debounce
		// coalesces a burst; empty for time/heartbeat wakes).
		// C4 收尾评估规则必须每轮可达：wrapup 态下由 plannerRoundTriggers 每轮
		// 重新注入 wrapup 触发（此前只 append 一次，被硬底线反打后指令丢失）。
		triggers := e.plannerRoundTriggers(t)
		taskIDInt, _ := strconv.ParseInt(t.ID, 10, 64)
		// 执行档位自动缩放（0.15.17）：planner 轮界评估，settings 门控默认 off。
		e.maybeAutoScale(t, taskIDInt, e.nextPlannerRound(t.ID))
		// C4 收尾评估轮的结算基线：本轮之前图上意图总数。
		intentsBefore, _ := t.Store.CountIntents()
		e.BeginLLMCall(t.ID)
		met, reason, err := planner.Plan(ectx, taskIDInt, e.m.assets, t.Store, t.Goal, triggers, emit)
		e.EndLLMCall(t.ID)
		// D-01-W2（0.15.131）：每轮规划结束 → plan_round_done 事件（开关守卫，
		// 默认关）。监督器据转移表裁决：PREPARING→PLANNING→EXECUTING 的任务
		// 生命周期由此推进，EXECUTING 中的规划轮是 noop。
		e.superviseEvent(t.ID, SupEvent{Kind: SupEventPlanRoundDone})
		// D-06（0.15.132）：planner 派了新意图 → 广播唤醒空闲 worker
		//（挂起中的 worker 不轮询，全靠这条广播发现新活）。
		if intentsAfter, _ := t.Store.CountIntents(); intentsAfter > intentsBefore {
			t.NotifyWorkers()
		}
		// C4：收尾评估模式下结算本轮（0 新意图累计，达上限确定性收尾）。
		e.noteWrapupRoundResult(t, intentsBefore)
		switch {
		case err != nil && ectx.Err() == nil:
			log.Printf("[planner] task %s 规划出错: %v", t.ID, err)
			// v0.10.1：规划轮因模型链耗尽失败 ⇒ 任务级止损（自动暂停）。
			if isTaskLLMChainExhausted(err) {
				e.noteLLMQuotaExhausted(t)
			}
		case met:
			// v0.10.1 门4（task#9 现场）：额度死态下 planner 判出的「达成」不可信——
			// worker 全堵死、无新鲜事实，照样可能判 14/14 met。有额度阻塞意图 ⇒
			// 不落 done，转自动暂停等人手工恢复。
			if e.refuseDoneIfQuotaBlocked(t, "planner 判定达成") {
				return
			}
			log.Printf("[planner] task %s 判定目标达成: %s", t.ID, reason)
			// 所有目标达成 → 持久化任务状态为 done（前端 DTO 会优先展示该终态）。
			if err := e.m.SetTaskStatus(t.ID, "done"); err != nil {
				log.Printf("[planner] task %s 标记完成落库失败: %v", t.ID, err)
			} else {
				timedOut := e.m.TaskStatus(t.ID) == "timeout"
				if detail, ok := e.unmetTimeoutDetail(t, "【完成闸】planner 宣布完成，但目标未全部达成，终态记 timeout"); timedOut && ok {
					e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: detail})
				}
				// 任务进入终态 ⇒ 冻结重放语料（计划 Task 4 Step 6）。
				e.freezeReplayCorpus(t.ID)
				// P5 传承图：终局蒸馏（异步，draft 待人工评审）。未达成改记 timeout 时不蒸馏。
				if !timedOut && e.LegacyDistiller != nil {
					e.LegacyDistiller(t)
				}
				e.emitAuditSummary(t)
				e.emitTaskTokenTotal(t) // W9（方案 v10 §6）：终态播报 token 总量
				// B①（方案 v10 §15）：终态洁癖补挂之一——planner 判定达成落 done 同样清残留
				// 意图（任务 #2 残留 19 意图的根因：5 条终态路径只接了 2 条）。
				e.settleIntentsOnConclude(t, "planner 判定目标达成：残留非终态意图统一 stopped")
			}
			// 任务已判完成 → 立刻取消在跑的 worker：它们手头的意图跑出来也没意义了。
			// 下一轮 worker 循环撞终态门就不再领新意图;被取消的这批走下方"任务已完成"分支
			// 归为 stopped(而非 blocked)。
			e.cancelExec(t.ID, agent.AbortGoalMet)
		default:
			log.Printf("[planner] task %s 规划完成", t.ID)
		}
		e.touch(t.ID)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.notify:
			runRound("edge") // worker 结束 / finding / kill / resume / seed 首轮
		case <-heartbeat.C:
			// 周期兜底:死锁兜底 + 唤醒去监督飞行中的 worker(steer/kill) + 周期复查。
			runRound("heartbeat")
		}
		// 每次唤醒(边沿或心跳)后重臂心跳:任意规划触发都重算这段静置计时。
		resetPlannerTimer(heartbeat, interval)
	}
}

func (e *Engine) workerLoop(ctx context.Context, t *Task, name string) {
	// D-04-W2（0.15.134）：能力注册——workerLoop 入口先注册静态能力再进认领
	// 循环（本 goroutine 串行，注册必然先于本 worker 的任何一次认领尝试）；
	// 退出时删自己的行，防僵尸能力。未配置能力源 / 无 PG / 任务 id 非数字时
	// 均为 no-op（worker 未注册 → 认领侧全放行，旧行为）。
	e.registerWorkerCapabilities(t, name)
	defer e.releaseWorkerCapabilities(t, name)
	// D-06（0.15.132）：空闲兜底间隔——默认 30s，测试可注入（<=0 → 默认）。
	// 兜底只防「广播丢失」一类故障，不是主路径：广播（NotifyWorkers）覆盖
	// 新意图入列/意图结算/租约回收/任务恢复等全部 frontier 变化。
	fallback := e.workerIdleFallback
	if fallback <= 0 {
		fallback = 30 * time.Second
	}
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		wake := t.WorkerWakeCh() // 广播快照：close 即全员唤醒（含挂起期间发生的 close）

		_, worker := e.snapshotFor(t)
		if worker == nil {
			// LLM 未装配：保持短轮询（装配热改后的等待面，无 DB 查询；与空闲
			// 挂起是两种状态——装配完成的空闲任务才享受广播零查询）。
			if sleepCtx(ctx, 1500*time.Millisecond) {
				return
			}
			continue
		}
		if e.IsPaused(t.ID) {
			// user-paused: 等广播（Resume 会 NotifyWorkers 广播唤醒）或兜底。
			if e.sleepUntilWake(ctx, wake, fallback) {
				return
			}
			continue // user-paused: don't claim/execute intents
		}
		if e.IsDeleting(t.ID) {
			return
		}
		if e.isSettling(t.ID) {
			// 任务超时收尾中:不再领新意图(在跑的自行收尾,协调器等其 drain)。
			if e.sleepUntilWake(ctx, wake, fallback) {
				return
			}
			continue
		}
		if isTerminalStatus(e.m.TaskStatus(t.ID)) {
			// 任务进入终态 ⇒ 冻结重放语料（计划 Task 4 Step 6）。
			//
			// 这是对【所有】终态路径的兜底：引擎里直接写终态的地方只覆盖 done，
			// 超时收尾（engine_timeout.go 的 settleTask）走的是另一条路。任务终态后
			// worker 循环仍在空转，这里正好是引擎观察到终态的那一刻。
			e.freezeReplayCorpus(t.ID)
			// 终态后不再领意图；等待与兜底保留（freeze 幂等，终态广播到达时
			// 重进本分支零代价），busy 轮询消除。
			if e.sleepUntilWake(ctx, wake, fallback) {
				return
			}
			continue // 任务已终态(done/failed/timeout):停止领取遗留意图,别在完成后空跑 frontier
		}
		if !e.beginTaskOperation(t.ID) {
			return
		}
		claimed := e.runWorkerStep(ctx, t, name, worker)
		e.decInflight(t.ID)
		if claimed {
			// 刚领到活：广播一次让姊妹 worker 也看一眼（frontier 可能还有）——
			// 单 worker 串行排空之外保住多 worker 并行度；无活可领的姊妹醒来
			// 读一次 Frontier 后重新挂起。
			t.NotifyWorkers()
			continue // 自己也立刻再试（串行排空）
		}
		// 无活：挂起等广播或兜底。
		if e.sleepUntilWake(ctx, wake, fallback) {
			return
		}
	}
}

// sleepUntilWake 挂起等待广播/兜底/取消（D-06）。返回 true = ctx 已取消
// （调用方退出循环）；广播与兜底返回 false（回循环顶重读权威状态）。
func (e *Engine) sleepUntilWake(ctx context.Context, wake <-chan struct{}, fallback time.Duration) bool {
	timer := time.NewTimer(fallback)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-wake:
		return false
	case <-timer.C:
		return false
	}
}

// runWorkerStep claims one intent from the frontier and fully settles it via
// runIntent. Returns false when nothing was claimable. The pool worker loop is its
// only caller.
func (e *Engine) runWorkerStep(ctx context.Context, t *Task, name string, worker *agent.Worker) bool {
	// 0.15.54 软截止语义修正：drain 只停【规划面】（新意图不再产生，见规划门），
	// 已派发未认领的工作照旧被认领自然收尾。此前这里也拦认领 ⇒ 「停派新意图」
	// 实际做成了「全停」——监督者一句软截止就把几十条已派发工作永久冻死
	//（实测：task 5/6 被 drain 后 40 条已下发意图无人可领，任务整面静止）。
	// 需要完全冻结（含已派发工作）走暂停（pause），两个语义各管各的。
	intent := e.claimNext(t, name)
	if intent == nil {
		return false
	}
	log.Printf("[worker %s] task %s 领取意图 #%d", name, t.ID, intent.ID)
	if e.ClaimMirror != nil {
		// 总控/群聊播报：认领是关键节点，原样转发（panic 隔离，不碰主链路）。
		// 意图摘要在 payload JSON 里（Node 本体不带 summary 列）⇒ 这里解一层最小
		// 结构；解不出退到原始 payload（截断），保证播报始终有意义。
		var p struct {
			Summary string `json:"summary"`
		}
		summary := ""
		if json.Unmarshal(intent.Payload, &p) == nil && strings.TrimSpace(p.Summary) != "" {
			summary = p.Summary
		} else {
			summary = string(intent.Payload)
		}
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("[claim-mirror] panic（task %s intent #%d）: %v", t.ID, intent.ID, rec)
				}
			}()
			e.ClaimMirror(t.ID, name, intent.ID, summary)
		}()
	}
	// 池内路径经认领，claimed_by == name ⇒ 结算面强制校验归属（B2）。
	return e.runIntent(ctx, t, name, worker, intent, "", "", name)
}

// leaseHeartbeat 是意图租约心跳循环（B1，0.18.8）。
//
// 只有「租约不在手上」（db.ErrLeaseNotHeld：已过期 / 已易主 / 意图不再是
// running）才立即停手：onLost 取消 workCtx，本轮执行就此收束。瞬时 DB 错误
// （连接抖动、锁等待、statement timeout……）只记日志并继续——契约见
// db/intent_lease.go：一次续租失败不影响运行，TTL 内没有心跳才过期；真正易主
// 由后续心跳的 ErrLeaseNotHeld 与结算面带归属的 CAS（B2）兜底。
//
// 把任意续租错误都当「失去租约」，会把一次网络抖动放大成在飞意图被误杀：
// 意图仍在自己手上、租约还有余量，却因为一次 Exec 失败被 cancel，且结算面
// 随后照常把它落成终态——那不是防双写，是制造丢活。
func leaseHeartbeat(ctx context.Context, stop <-chan struct{}, interval time.Duration, renew func() error, onLost, onTransient func(error)) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
			err := renew()
			if err == nil {
				continue
			}
			if errors.Is(err, db.ErrLeaseNotHeld) {
				onLost(err)
				return
			}
			onTransient(err)
		}
	}
}

// runIntent executes and fully settles one already-claimed (state=running) intent.
// Both the pool worker loop (via runWorkerStep) and the human-message handler (via
// runDetachedIntent, a dedicated goroutine outside the worker pool) call it, so the
// execute/retry/state-write logic lives in exactly one place. A non-empty message
// is injected as this turn's input through ExecuteWithMessage; requestID keys the
// transcript marker that dedups re-injection across model_error retries. The caller
// must already hold one task-operation admission for the whole sequence so a delete
// cannot observe quiescence between the LLM return and the final DB writes.
//
// owner 是本轮执行的认领归属（B2，0.18.9）：池内 worker 传自己的 name（claimed_by
// 由此等于它），结算一律走带归属的 CAS；detached 人工消息路径不经过认领，传空串
// 退回无归属 CAS。
func (e *Engine) runIntent(ctx context.Context, t *Task, name string, worker *agent.Worker, intent *db.Node, requestID, message, owner string) bool {
	hasChatMessage := message != ""
	// D-09-W3（0.15.141）：检查点续跑注入（claim 后、agent run 前）——可重试
	// 失败后重新认领时，把检查点里的「已完成步骤」就地追加进 intent payload
	//（内存态；worker 渲染整个 payload 原文），第 1 步不重做。无检查点/无已完成
	// 步骤均 no-op，prompt 形状不变。
	e.injectSelfHealResume(t, intent)
	e.stampFirstRun(t) // 首次真正执行 → 盖 first_run_at + 算 deadline(仅带 timeout 的任务)
	e.touch(t.ID)
	emit := func(r db.Activity) { e.emitActivity(t, r) }
	ectx := e.clockCtx(e.execContextFor(ctx, t.ID), t, false) // cancellable by Pause; 带任务 deadline
	if ectx.Err() != nil || e.IsDeleting(t.ID) {
		if err := settleIntentState(t.Store, intent.ID, "running", "open", owner); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d 领取后回退失败: %v", name, t.ID, intent.ID, err)
		}
		return true
	}
	// per-work child context so the planner's kill_work can stop just this work.
	workCtx, workCancel := context.WithCancelCause(ectx)
	e.registerWorkForTask(intent.ID, t, workCancel)
	// D-05（0.15.128）：租约心跳——执行期间每 IntentLeaseHeartbeat 续一次租。
	// 只有「租约不在手上」（db.ErrLeaseNotHeld：已过期 / 已易主 / 不再 running）
	// 才立即停手：cancel workCtx 收束本轮执行，后续写回会被状态机 CAS 拒绝
	// （state 已不是 running，或归属已变更，见 B2）——双写保护由状态机兜底，
	// 心跳只负责「尽早发现」。瞬时 DB 错误只记日志、下个心跳重试（B1，0.18.8）。
	// 存量无租约行（NULL）心跳照常放行（兼容口径见 db/intent_lease.go）。
	hbStop := make(chan struct{})
	// 心跳盯住的是【打标前】的 ctx 快照：workCtx 变量随后会被 WithTaskContext
	// 重赋值（下方），goroutine 闭包读变量会与该赋值构成数据竞态（-race 实证，
	// 0.15.128 引入、0.15.132 修复）——取消传播不受影响（包装 ctx 的 cancel
	// 会传递到基 ctx 的 Done）。
	hbCtx := workCtx
	go leaseHeartbeat(hbCtx, hbStop, db.IntentLeaseHeartbeat,
		func() error { return t.Store.RenewLease(intent.ID, name, db.IntentLeaseTTL) },
		func(err error) {
			log.Printf("[lease] task %s 意图 #%d 租约已不在手上（%v）——停手防双写", t.ID, intent.ID, err)
			workCancel(errors.New("lease lost: " + err.Error()))
		},
		func(err error) {
			log.Printf("[lease] task %s 意图 #%d 续租暂时失败（%v）——下个心跳重试（TTL 内无心跳才过期）", t.ID, intent.ID, err)
		})
	defer close(hbStop)
	// 补投上次没交付完的纠偏：它们在库里（崩溃/收场都没丢），这次执行接着给。
	e.replayPendingSteers(t, intent.ID)
	// wrap the guard hooks so steer_work can inject a mid-run course-correction
	// for THIS intent (drained before the worker's next tool call).
	iid := intent.ID
	taskEmit := func(a db.Activity) {
		nid := iid
		a.NodeID, a.Worker = &nid, name
		emit(a)
	}
	label := fmt.Sprintf("%s · #%d", name, iid)
	// 第 4 参是 SoD 口径键（E1-5）：审批 pending 行与「同类放行」凭据按它落库，
	// 与执行器查表端（agent.SodContextReader）逐字节同源；label 仍只管展示。
	workCtx = intercept.WithTaskContext(workCtx, t.ID, label, agent.SodScopeAgentKey(iid), taskEmit)
	// 任务 1.6：per-run LoopGuard 经 ctx 下传工具装饰器，使第 2 次提醒进入工具
	// 返回值尾部（模型上下文），且仅新去重事实/资产节点写入才 ResetOnProgress。
	lg := agent.NewLoopGuard()
	workCtx = agent.WithLoopGuard(workCtx, lg)
	// nudges 有意建在 model_error 重跑循环之外:空转续跑的上限是「这条意图」的总量，
	// 重跑一轮不该把额度清零重来。
	// D-03-W2（0.15.143）：动作闸的档位快照——每次意图执行现读一次（无跨批缓存；
	// 档位变更对下一次执行即时生效）。flag 关恒 L1（闸对一切裁决透传）。
	gateProf := e.effectiveRunProfile(t)
	// H-05（0.15.201）：每意图运行时软 token 预算——只读 G-06 token_budgets（任务
	// 级优先、全局兜底）；拦截判定只看 token 不看成本（「缺价成本 0 永不拦截」
	// 的漏洞被结构性排除）。窗口起点 = 意图租约起算 claimed_at（读失败回退意图
	// created_at）；无预算行 ⇒ runner 空转（零开销）。
	wTaskID, _ := strconv.ParseInt(t.ID, 10, 64)
	claimSince, claimErr := t.Store.IntentClaimedAt(intent.ID)
	if claimErr != nil {
		claimSince = intent.CreatedAt
	}
	budgetRunner := agent.NewBudgetRunner(nil, e.m.pg,
		agent.LoadIntentBudgetWithFallback(e.m.pg, wTaskID, runBudgetProfileHardLimit(e, wTaskID)), db.ParseExpID(t.ID), claimSince)
	// ARCH-3.2：把 per-run LoopGuard 的连续无进展门槛喂给三档门槛闸（guarded_auto 用）。
	budgetRunner.NoProgress = lg.NoProgressReached
	hooks := steerHooks{
		// H-04（0.15.200）+ H-05（0.15.201）：链序 budget → loopguard → idlestop →
		// guard（卡面顺序「先算 budget，100% 即冻结，后续 loopguard/idle 不重复
		// 触发」）——同签名重复归 loopguard（其拦截不进空转窗口），换参数零进展
		// 的磨蹭归 idlestop；进展信号在 PostToolUse（结果返回后）统计，绝不在轮
		// 中途判定。
		inner: WrapHookRunner(agent.NewBudgetRunner(
			agent.NewLoopGuardRunner(
				agent.NewIdleStopRunner(t.Guard.Hooks(), agent.NewIdleStop()),
				lg),
			e.m.pg, budgetRunner.B, db.ParseExpID(t.ID), claimSince)),
		gateTool: func(toolKey string, input []byte) (bool, string) {
			// D-11-W2（0.15.148）：三级守卫分流闸——flag（tier_guard_enabled）关
			// 恒透传（零行为变化）；A 级确定性直放（本闸是加法不是旁路，下游
			// guard/SoD 全链照常），B/C 裁决面未装配前 fail-closed 拒绝。
			// 判定核 tierGuardGateTool 定义在 server/tier_guard.go。
			if b, msg := e.tierGuardGateTool(t, toolKey, input); b {
				return b, msg
			}
			// inPolicy 恒 true：策略包（D-11）落地前执行层无覆盖判定源；deny
			// 分支语义已在 runProfileGateTool 完整实现并测试钉死。
			return e.runProfileGateTool(t, gateProf, toolKey, input, true)
		},
		drain: func() (string, bool) {
			msg, ok := e.drainSteer(iid)
			if ok {
				// 交付过的那条落库副本标为已消费：否则下次执行会再投一遍。
				if err := e.consumeSteer(t, iid, msg); err != nil {
					log.Printf("[steer] task %s 意图 #%d 标记纠偏已消费失败: %v", t.ID, iid, err)
				}
			}
			return msg, ok
		},
		// 0.15.16 排队档：Stop 边界消费（交付后同样标已消费，防重投）。
		drainFollowUp: func() (string, bool) {
			msg, ok := e.drainFollowUp(iid)
			if ok {
				if err := e.consumeSteer(t, iid, msg); err != nil {
					log.Printf("[steer] task %s 意图 #%d 标记排队消息已消费失败: %v", t.ID, iid, err)
				}
			}
			return msg, ok
		},
		// D-13-W3 打断档：处理顺序 barge_in 优先——PreToolUse 边界先于 steer 消费，
		// cancel 后派新的消息不排队等待。
		drainBargeIn: func() (string, bool) {
			msg, ok := e.drainBargeIn(iid)
			if ok {
				if err := e.consumeSteer(t, iid, msg); err != nil {
					log.Printf("[steer] task %s 意图 #%d 标记打断消息已消费失败: %v", t.ID, iid, err)
				}
			}
			return msg, ok
		},
		nudges: &atomic.Int64{},
		limit:  e.emptyTurnNudgeLimit(),
		label:  label,
	}
	e.BeginLLMCall(t.ID)
	var reason harness.TerminalReason
	var wrote agent.WriteCounts
	var err error
	if hasChatMessage {
		reason, wrote, err = worker.ExecuteWithMessage(workCtx, name, wTaskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding, requestID, message)
	} else {
		reason, wrote, err = worker.Execute(workCtx, name, wTaskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding)
	}
	e.EndLLMCall(t.ID)
	// model_error 收场 → 额外重跑几次（退避后再试）。仅在意图仍属本 work、任务
	// 未暂停/未终止/未取消【且未进入收尾】时重试；否则让位给对应分支处理(收尾期不
	// 再重试,避免退避挤占其他 worker 的优雅收尾窗口)。
	maxRetries, retryBackoff := e.modelErrorRetryPolicy()
	for attempt := 1; attempt <= maxRetries &&
		retryableWorkerModelError(reason, err) &&
		workCtx.Err() == nil && ectx.Err() == nil && !e.IsPaused(t.ID) && !e.isSettling(t.ID) &&
		!isTerminalStatus(t.lifecycleSnapshot().Status); attempt++ {
		log.Printf("[worker %s] task %s 意图 #%d model_error 收场，%v 后重试 (%d/%d)",
			name, t.ID, intent.ID, retryBackoff, attempt, maxRetries)
		if sleepCtx(workCtx, retryBackoff) {
			break // 退避期间被取消（终止/暂停）→ 交给下方分支处理
		}
		e.BeginLLMCall(t.ID)
		if hasChatMessage {
			reason, wrote, err = worker.ExecuteWithMessage(workCtx, name, wTaskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding, requestID, message)
		} else {
			reason, wrote, err = worker.Execute(workCtx, name, wTaskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding)
		}
		e.EndLLMCall(t.ID)
	}
	// Capture kill state before detachWork cancels workCtx. kill = this work's
	// ctx was cancelled (planner kill_work) while the TASK ctx kept running; a
	// pause cancels the task ctx (ectx) instead. Checking workCtx.Err() AFTER
	// unregister would always be true (unregister cancels it) → every completed
	// work would be wrongly marked stopped.
	e.markWorkSettled(intent.ID) // worker 已返回：宽限期的取消动作就此打住
	workCause := context.Cause(workCtx)
	killed := workCtx.Err() != nil && ectx.Err() == nil
	action, completeWork := e.detachWork(intent.ID)
	// A caller may stop waiting and release its in-memory reservation before the
	// agent honors cancellation. The named context cause remains authoritative and
	// still settles the stopped run into a recoverable state.
	if action == "" {
		switch {
		case errors.Is(workCause, agent.AbortWorkPausedByUser):
			action = "pause"
		case errors.Is(workCause, agent.AbortWorkCancelledByUser):
			action = "cancel"
		}
	}
	var controlErr error
	defer func() { completeWork(controlErr) }()
	if action == "pause" {
		controlErr = settleIntentState(t.Store, intent.ID, "running", "paused", owner)
		if controlErr != nil {
			log.Printf("[worker %s] task %s 意图 #%d 暂停状态落库失败: %v", name, t.ID, intent.ID, controlErr)
			return true
		}
		log.Printf("[worker %s] task %s 意图 #%d 已暂停", name, t.ID, intent.ID)
		e.touch(t.ID)
		return true
	}
	if action == "cancel" {
		// Park the stopped run in paused before handing cleanup to the API. If the
		// request disconnects after cancellation, the intent remains recoverable and
		// a later cancel can finish cleanup instead of leaving a phantom running row.
		controlErr = settleIntentState(t.Store, intent.ID, "running", "paused", owner)
		if controlErr != nil {
			log.Printf("[worker %s] task %s 意图 #%d 取消栅栏落库失败: %v", name, t.ID, intent.ID, controlErr)
			return true
		}
		log.Printf("[worker %s] task %s 意图 #%d 已停止，等待取消清理", name, t.ID, intent.ID)
		e.touch(t.ID)
		return true
	}
	// if a pause cancelled this run mid-flight, return the intent to the frontier
	// so it is re-claimed on resume — the worker will resume the prior LLM
	// conversation from its transcript instead of restarting from scratch.
	if ectx.Err() != nil && taskExecutionPaused(context.Cause(ectx)) {
		if err := settleIntentState(t.Store, intent.ID, "running", "open", owner); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d 任务暂停回退失败: %v", name, t.ID, intent.ID, err)
		}
		return true
	}
	// 任务超时收尾的硬兜底 cancel(非 pause、非 kill)取消了本 run → 归为 exhausted(已收尾),
	// 不要误标 blocked。此时 worker 通常已在 settlement 阶段把结果写回。
	if ectx.Err() != nil && e.isSettling(t.ID) {
		if cur, _, conflict, serr := e.settleIntentTerminal(t, intent.ID, "running", "exhausted", owner, nil); serr != nil {
			if conflict {
				log.Printf("[worker %s] task %s 意图 #%d 超时收尾落库冲突：已被并发落为 %s（幂等补跑侧效）: %v", name, t.ID, intent.ID, cur, serr)
			} else {
				log.Printf("[worker %s] task %s 意图 #%d 超时收尾状态落库失败: %v", name, t.ID, intent.ID, serr)
			}
		}
		log.Printf("[worker %s] task %s 意图 #%d 因任务超时收尾结束(exhausted)，写回 %s", name, t.ID, intent.ID, wrote)
		e.touch(t.ID)
		return true
	}
	// 任务已判完成(done via 常规路径)→ 上面 cancelExec 取消了本 run。意图结果已无意义,
	// 标 stopped(不是 blocked),别污染已完成任务的意图状态。
	if ectx.Err() != nil && isTerminalStatus(e.m.TaskStatus(t.ID)) {
		if cur, _, conflict, serr := e.settleIntentTerminal(t, intent.ID, "running", "stopped", owner, nil); serr != nil {
			if conflict {
				log.Printf("[worker %s] task %s 意图 #%d 终态停止落库冲突：已被并发落为 %s（幂等补跑侧效）: %v", name, t.ID, intent.ID, cur, serr)
			} else {
				log.Printf("[worker %s] task %s 意图 #%d 终态停止落库失败: %v", name, t.ID, intent.ID, serr)
			}
		}
		log.Printf("[worker %s] task %s 意图 #%d 因任务已完成而取消(stopped)", name, t.ID, intent.ID)
		e.touch(t.ID)
		return true
	}
	// killed by the planner: mark stopped (don't write back results, don't auto-reclaim).
	if killed {
		if cur, _, conflict, serr := e.settleIntentTerminal(t, intent.ID, "running", "stopped", owner, nil); serr != nil {
			if conflict {
				log.Printf("[worker %s] task %s 意图 #%d planner 停止落库冲突：已被并发落为 %s（幂等补跑侧效）: %v", name, t.ID, intent.ID, cur, serr)
			} else {
				log.Printf("[worker %s] task %s 意图 #%d planner 停止落库失败: %v", name, t.ID, intent.ID, serr)
			}
		}
		log.Printf("[worker %s] task %s 意图 #%d 被终止(stopped)", name, t.ID, intent.ID)
		e.touch(t.ID)
		// 被终止的意图默认可续跑：任务还没进终态时把它放回 frontier，让下一个
		// worker 接手（它会从上次的 transcript 接着跑，不必从头再来）。
		// 任务已终态时不重开：那里没有 worker 会跑，重开只会造一条死状态——
		// 与「额度阻塞重开」用的是同一条边界（server/manager.go）。
		if e.reopenStoppedIntent(t, intent.ID) {
			log.Printf("[worker %s] task %s 意图 #%d 已重开，等待下一个 worker 接手", name, t.ID, intent.ID)
		}
		t.Notify()
		return true
	}
	if err != nil {
		log.Printf("[worker %s] intent %d: %v", name, intent.ID, err)
	}
	// terminal分流：撞步数上限 ≠ 完成。max_turns→exhausted（规划者据此知道这个方向
	// 试过但没真正做完、需换角度，而非当成已覆盖永久跳过）；出错→blocked；正常→done。
	// D1 活跃度软着陆（方案 v6，d2d 借鉴）：预算到线但本轮有有效写回（正要出
	// 成果）⇒ 不掐——意图转回 open 由下一个 worker 带满预算续跑，最多延 3 次；
	// 二次到线仍零写回才真的 exhausted。
	state := "done"
	// F2（方案 v9.2 §3.5）：终态/延期转换互斥。持锁 = 本 worker 的 finalize 与
	// D1 延期串行；抢不到 = 监督者转换正在飞 ⇒ 本轮放弃延期（照旧 exhausted），
	// CAS 照跑（其冲突由下面的幂等读回兜住）。
	intentOps := e.tryLockIntentOps(t.ID)
	if intentOps != nil {
		defer intentOps.Unlock()
	}
	switch {
	case err != nil:
		state = "blocked"
	case intentOps != nil && (reason == harness.ReasonMaxTurns || reason == harness.ReasonTimeout) && e.tryExtendActiveIntent(t, intent.ID, wrote, name, reason, owner):
		// 已延期重开：跳过 exhausted 落库（意图已在 tryExtend 里转回 open），
		// 本步返回 true（认领循环继续），记账照跑。
		e.noteIntentWriteBack(t, wrote)
		return true
	case reason == harness.ReasonMaxTurns:
		state = "exhausted"
		log.Printf("[worker %s] intent %d 撞步数上限(exhausted)，本次写回 %s", name, intent.ID, wrote)
	case reason == harness.ReasonTimeout:
		state = "exhausted"
		log.Printf("[worker %s] intent %d 运行超时(exhausted)，收尾后写回 %s", name, intent.ID, wrote)
	}
	// H-05（0.15.201）：预算冻结收场 ⇒ exhausted（不是 done——预算耗尽 ≠ 目标
	// 达成，与 C-05 goal_met 闸门衔接；不占 timeout 语义——那是墙钟的维度）。
	// D1 延期不适用：冻结语义已含最终综合窗口（Stop 注入的收尾指令），再延期
	// 等于绕过预算。摘要带已用 token/turn 与预算值（卡面要求）。
	if state == "done" && budgetRunner.Frozen() {
		b := budgetRunner.B
		state = "exhausted"
		log.Printf("[worker %s] intent %d token 预算冻结收场（%d/%d tokens，%d turns）→ exhausted",
			name, intent.ID, b.UsedTokens, b.TokenLimit, b.UsedTurns)
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "meter", Summary: "budget:exhausted",
			Detail: fmt.Sprintf("意图 #%d token 预算冻结收尾：已用 %d/%d tokens（%d turns）。最终综合已在收尾前产出，终态 exhausted（不是 done）。如需继续请调整 token_budgets 后重开。",
				intent.ID, b.UsedTokens, b.TokenLimit, b.UsedTurns)})
	}
	if state == "blocked" && isTaskLLMChainExhausted(err) {
		// LLM 链耗尽同样走单一结算原语：CAS running→blocked（带 owner）+ 附写
		// blocked_reason + 派发状态派生侧效（此前 SetIntentBlockedReason 无
		// CAS/无侧效，格点会滞留 dispatched）。fin=nil：保留额度阻塞的止损语义，
		// 不执行 selfHeal（避免把 blocked 重开成 open 绕过额度守卫）。
		opts := &intentSettleOpts{blockReason: db.IntentBlockedLLMQuota, kbOutcome: true}
		if cur, _, conflict, serr := e.settleIntentTerminal(t, intent.ID, "running", "blocked", owner, opts); serr != nil {
			if conflict {
				log.Printf("[worker %s] task %s 意图 #%d LLM 链耗尽落库冲突：已被并发落为 %s（幂等补跑侧效）: %v", name, t.ID, intent.ID, cur, serr)
			} else {
				log.Printf("[worker %s] task %s 意图 #%d LLM 链耗尽 blocked 落库失败: %v", name, t.ID, intent.ID, serr)
			}
		}
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
			Summary: "【LLM 通道故障】意图 #" + fmt.Sprintf("%d", intent.ID) + " 因模型链耗尽转 blocked——请检查 LLM 配置（key/额度），或通过治理工具/设置页切换备用配置"})
		// v0.10.1：模型链耗尽 ⇒ 任务级止损（自动暂停等人恢复）。同轮风暴只触发一次。
		e.noteLLMQuotaExhausted(t)
	} else {
		// F2/F5（方案 v10 §12+§16）：worker 终态（done/blocked/exhausted 三态）
		// 统一经单一结算原语落库并分发终态侧效（detectContradiction /
		// settleGapOnIntentDone / settleEdgeCellOnIntentDone /
		// recordWorkerKnowledge / recordKBOutcome / recordIntentBreaker /
		// selfHealOnSettlement）；CAS 冲突且读回已是终态时，以读回的最终态
		// cur 幂等补跑状态派生侧效（selfHeal/breaker 不重放）。
		opts := &intentSettleOpts{
			finalize:  &intentFinalizeCtx{reason: reason, runErr: err},
			kbOutcome: true,
		}
		cur, _, conflict, stateErr := e.settleIntentTerminal(t, intent.ID, "running", state, owner, opts)
		if stateErr != nil {
			// F2 finalize 幂等化：CAS 冲突时读回最终态——已是任一终态 ⇒ 另一写者
			// 已把它收尾，本次写回放弃、产出经下方兜底标记并入 handoff（按
			// IntentHasHandoffFact 去重），不再当故障处理（此前 #85 现场：done 落库
			// 撞并发 ⇒ 日志喊「落库失败」+ 兜底标记 fact，看起来像丢产出）。
			if conflict {
				log.Printf("[worker %s] task %s 意图 #%d 终态 %s 落库冲突：已被并发落为 %s（幂等放弃本次写回，产出经兜底并入 handoff）", name, t.ID, intent.ID, state, cur)
			} else {
				log.Printf("[worker %s] task %s 意图 #%d 终态 %s 落库失败: %v", name, t.ID, intent.ID, state, stateErr)
			}
		}
	}
	// C4 停滞闸记账：按写回量更新停滞状态（0 写回递增 / 有效写回清零）。
	e.noteIntentWriteBack(t, wrote)
	// P3 裸退出兜底（方案 v3.1 §7.2）：worker 层交接轮是 best-effort（崩溃/kill 时
	// 预退出路径不保证执行）——终态 blocked/exhausted 且该意图没有任何 handoff 事实
	// ⇒ 引擎补一条确定性"裸退出"标记，图轨迹本就是部分 handoff，这条只是把缺口
	// 显式钉在图上（继承者知道前任没来得及交接）。
	if state == "blocked" || state == "exhausted" {
		// C6 写回纪律（引擎兜底）：0 写回但转录里有真实工具结果 ⇒ 自动补一条
		// 结构化 marker（摘要=最后一条工具结果截断），让 planner 下轮态势可见。
		if wrote.Total() == 0 {
			if last := t.Store.LastIntentToolResult(intent.ID); last != "" {
				payload := map[string]any{
					"subtype":  "handoff",
					"summary":  fmt.Sprintf("零写回收尾（%s）：最后产出——%s", state, truncateRunes(strings.TrimSpace(last), 200)),
					"detail":   "worker 结束时未写回任何事实/资产/漏洞；此标记由引擎从转录补写，内容来自最后一条工具结果。",
					"evidence": "engine deterministic marker（0 write-back）",
				}
				if id, aerr := t.Store.AddNode(db.KindFact, payload, 5, "confirmed", "handoff_missing", nil); aerr == nil {
					_ = t.Store.Link(intent.ID, db.RelYields, id)
					log.Printf("[handoff] task %s 意图 #%d 零写回，已补 marker fact #%d", t.ID, intent.ID, id)
				}
			}
		}
		if has, herr := t.Store.IntentHasHandoffFact(intent.ID); herr == nil && !has {
			payload := map[string]any{
				"subtype":  "handoff",
				"summary":  fmt.Sprintf("裸退出：%s（%s）——本次 run 未能产出交接", state, terminateCauseLabel(err, reason)),
				"detail":   "worker 的交接轮未执行（崩溃/超时/预算耗尽）。图上该意图的 tool_use/derived_from 链是仅存的上下文轨迹；继任者请从图轨迹重建态势，并把重建结论写成一条正式 handoff。",
				"evidence": "engine deterministic marker（无 worker 产出）",
			}
			if id, aerr := t.Store.AddNode(db.KindFact, payload, 5, "confirmed", "handoff_missing", nil); aerr == nil {
				_ = t.Store.Link(intent.ID, db.RelYields, id)
				log.Printf("[handoff] task %s 意图 #%d 裸退出，已落兜底标记 fact #%d", t.ID, intent.ID, id)
			}
		}
	}
	log.Printf("[worker %s] task %s 意图 #%d 结束: %s (写回 %s)", name, t.ID, intent.ID, state, wrote)
	e.touch(t.ID)
	t.NotifyDone(intent.ID) // results changed the graph -> wake the planner (with the just-finished intent id)
	// D-06（0.15.132）：结算释放并发位 → 广播唤醒姊妹 worker（组内容量闸挡住的
	// 认领现在可通行）。
	t.NotifyWorkers()
	// D-01-W2（0.15.131）：意图结算（终态才发；paused/open 回退路径不触发）→
	// intent_settled 事件。IntentsLeft = open+running 未结算数：0 → 监督器可进
	// VERIFYING，>0/未知 → 保持 EXECUTING（eventTarget 语义）。
	e.superviseIntentSettled(t, intent.ID, state)
	// 子任务级归因：意图落到终态时归因一次（计划 Task 4 Step 6）。
	//
	// 为什么挂在【意图】终态而不是每个工具步骤：归因是按子任务聚合的，逐工具
	// 归因会把一次成功碎成十几个「命中」，于是「一次成功 = 通用能力」（反模式 10）。
	//
	// 为什么失败子任务（blocked / exhausted）也归因：失败子任务只写 usage
	// （outcome='miss'），**不写 strategy_evidence、不改 strategies 任何列** ——
	// 这道闸门焊在归因器内部（db.ApplyStrategyVotes 只认 outcome='hit' 的使用明细）。
	e.attributeSubTaskOutcome(wTaskID)
	return true
}

// detachedIntentOwner 是人工消息续跑（barge_in / 向已暂停 Worker 发消息）的认领归属。
// 与 runDetachedIntent 传给 runIntent 的 name 一致：心跳按它续租，结算按它做带归属 CAS（B2）。
const detachedIntentOwner = "chat"

// claimDetachedIntentLease 原子地把一条 paused 意图接管为 running 并刷新认领租约
// （owner/claimed_by/claimed_at/lease_expires_at）。CAS 与发租约必须在同一条 UPDATE：
// 拆成「paused→running」+「续租」两步会因 claimed_by 仍是旧主/空而让首个 60s 心跳
// 即拿到 ErrLeaseNotHeld 杀掉运行，且旧 lease_expires_at 会被 30s 过期扫描把 running
// CAS 回 open，与 detached 并发双写。单语句 WHERE state='paused' 保证唯一胜者，
// 0 行受影响即 fail-closed 返回 ErrIntentStateConflict，不留半迁移状态。
func claimDetachedIntentLease(store *db.ExplorationStore, intentID int64, owner string) (bool, error) {
	pg := store.DB()
	if pg == nil {
		return false, fmt.Errorf("数据库未就绪，无法接管意图租约")
	}
	res, err := pg.Exec(`UPDATE exploration_nodes
SET state='running', owner=$1, claimed_by=$1, claimed_at=now(),
    lease_expires_at = now() + make_interval(secs => $4),
    attempts=attempts+1, blocked_reason=NULL, content_version=content_version+1,
    completed_at=NULL
WHERE id=$2 AND exploration_id=$3 AND kind='intent' AND state='paused'`,
		owner, intentID, store.ID(), int(db.IntentLeaseTTL.Seconds()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// runDetachedIntent runs one paused intent OUTSIDE the worker pool in its own
// goroutine — the human-message path. It transitions the intent paused->running
// itself (never through 'open'), so the pool, which only claims 'open', can never
// race it; the "at most one run per intent" invariant still holds because winning
// the CAS is the sole entry and work[intentID] was cleared when the pause settled.
// Because it does not compete for a frontier slot, a user message continues the
// worker immediately even when all pool slots are busy (mirroring how the
// main-agent chat handler starts its run directly). The spawned goroutine owns one
// task-operation admission for the whole run and roots its context at ctx (pass the
// server root, never the HTTP request, so a disconnect cannot strand the run while
// task pause/delete/shutdown still stops it). Returns an error if the run could not
// be started; the intent is left untouched in that case.
func (e *Engine) runDetachedIntent(ctx context.Context, t *Task, intentID int64, requestID, message, agentMessage string) error {
	if !e.beginTaskOperation(t.ID) {
		return fmt.Errorf("task is being deleted")
	}
	release := true
	defer func() {
		if release {
			e.decInflight(t.ID)
		}
	}()
	_, worker := e.snapshotFor(t)
	if worker == nil {
		return fmt.Errorf("worker 尚未就绪")
	}
	node, err := t.Store.GetNode(intentID)
	if err != nil {
		return err
	}
	if node == nil || node.Kind != db.KindIntent {
		return fmt.Errorf("intent not found")
	}
	changed, err := claimDetachedIntentLease(t.Store, intentID, detachedIntentOwner)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("%w: 意图不再是 paused 状态", db.ErrIntentStateConflict)
	}
	// 与 transitionIntentState 同口径：权威迁移后镜像 plan_nodes（best-effort）。
	syncPlanNodeOnTransition(t.Store, intentID, "running")
	node.State, node.Owner = "running", detachedIntentOwner
	// Record the human turn as a visible activity BEFORE the run starts, so it is
	// ordered ahead of any worker step and never appears without the run happening.
	// Keep the UI copy concise; ExecuteWithMessage writes the server-resolved
	// reference snapshot into the intent transcript as the LLM input.
	uid := intentID
	e.emitActivity(t, db.Activity{NodeID: &uid, Worker: "user", Kind: "user", Summary: message, Detail: message})
	release = false // ownership of the admission passes to the goroutine
	go func() {
		defer serverRecover("engine")()
		defer e.decInflight(t.ID)
		// 已在 paused→running 的同条 UPDATE 里原子接管租约（claimed_by="chat"、
		// lease_expires_at 已刷新）：心跳按 "chat" 续租，结算走带归属 CAS（B2），
		// 防止旧主/过期扫描并发双写。
		e.runIntent(ctx, t, detachedIntentOwner, worker, node, requestID, agentMessage, detachedIntentOwner)
	}()
	return nil
}

func taskExecutionPaused(cause error) bool {
	var abort *agent.AbortCause
	if !errors.As(cause, &abort) {
		return false
	}
	switch abort.Code {
	case "paused_by_user", "paused_by_orchestrator", "paused_on_reload", "paused_race_guard",
		"queued_for_admission", "llm_unavailable_queued", "task_deleted":
		return true
	default:
		return false
	}
}

func sleepCtx(ctx context.Context, d time.Duration) (done bool) {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(d):
		return false
	}
}

// claimNext 认领一条意图。
//
// 两道闸门（顺序即仲裁顺序）：
//  1. auto 的兜底闸门：auto 只在"组内没有可用成员"时才被放进认领路径；有可用
//     成员时它是分发者，让位给成员。
//  2. 组内并发上限 N：一个群同时最多 N 个 intent 在执行，超了就不再领新的
//     （**不打断在途** —— 已认领的继续跑完，调低上限也不杀在途）。
//
// 全局任务槽位 M 不在这里判定：它在**任务准入**那一层（reconcileConcurrency，
// task_concurrency_limit）——没有槽位的任务根本不会跑到认领这一步。两级并发因此
// 是"先 M 后 N"：M 决定哪些群能开跑，N 决定一个群里能同时跑几个。
func (e *Engine) claimNext(t *Task, name string) *db.Node {
	// TIMEOUT-ENFORCE-1（纵深）：内存镜像已是终态就不再认领新意图。
	if st := t.lifecycleSnapshot().Status; isTerminalStatus(st) {
		return nil
	}
	if !e.dispatcherMayClaim(t, name) {
		return nil
	}
	if !e.groupCapAllowsClaim(t) {
		return nil
	}
	// T5（方案 v10 §6 三期）：种类并发上限——settings 键 dispatch_kind_caps
	// （JSON map kind→cap，默认空 = 不启用，行为与从前一致）。每次认领批读一次
	// （认领频率低，不值得缓存）；计数与认领非同一事务 ⇒ 极端并发下可能瞬时超
	// 一两个，这是快路径口径（与群组上限的快路径同一取舍，权威CAS认领不变）。
	kindCaps := e.dispatchKindCaps()
	// D-04-W2（0.15.134）：能力注册快照——本 worker 的注册能力集（未注册 =
	// nil = 全放行）。每认领批读一次（认领频率低）；读失败按未注册放行，
	// 与 kindCap 的 fail-open 同口径。
	capSet := e.workerCapabilitySet(t, name)
	fr, _ := t.Store.Frontier(20)
	for _, in := range fr {
		if !e.kindCapAllowsClaim(t, in, kindCaps) {
			continue
		}
		if !e.capabilityAllowsClaim(t, capSet, in) {
			continue
		}
		// D-09-W1（0.15.139）：意图派发熔断闸——同一意图连续【可重试类】失败达
		// 阈值（3 次）后熔断 10 分钟，claimNext 跳过（frontier 仍有、无人认领；
		// 半开试探期放行一次）。不可重试类失败不计数（确定性失败重试无意义）。
		if !e.intentBreakers.allows(in.ID) {
			continue
		}
		// D-03-W2（0.15.143）：运行档位派发闸（卡面挂点一）——认领前按档位裁决。
		// deny 跳过候选（不认领不记 outcomes）；escalate/allow 照常认领。flag 关
		// 恒 L1 ⇒ 恒不 deny，行为与从前一致。inPolicy 恒 true：策略包（D-11）
		// 落地前派发层无覆盖判定源，deny 分支暂无真实触发面。
		if !e.runProfileAllowsClaim(t, in, true) {
			continue
		}
		if e.claimIntent(t, in.ID, name) {
			// D-01-W2（0.15.131）：认领成功（CAS 唯一胜者）→ intent_claimed 事件。
			// PLANNING/PAUSED/VERIFYING→EXECUTING；EXECUTING 中再认领是 noop。
			e.superviseEvent(t.ID, SupEvent{Kind: SupEventIntentClaimed, IntentID: in.ID})
			return in
		}
	}
	return nil
}

// DispatchKindCapsSettingKey 是种类并发上限的 settings 键（T5）。
// 值形如 {"recon":2,"verify":1}；空/未配置 = 不启用（零变化）。
const DispatchKindCapsSettingKey = "dispatch_kind_caps"

// dispatchKindCaps 读种类并发上限（kind → cap）。解析失败按未启用处理并记日志
// （坏配置不能打死派发，fail-open）。general 不设限——它不是显式种类，是兜底。
func (e *Engine) dispatchKindCaps() map[string]int {
	if e == nil || e.m == nil || e.m.pg == nil {
		return nil
	}
	raw, ok, err := e.m.pg.GetSetting(DispatchKindCapsSettingKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]int
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		log.Printf("[engine] dispatch_kind_caps 解析失败（按未启用处理）: %v", err)
		return nil
	}
	out := make(map[string]int, len(m))
	for kind, capN := range m {
		if kind == db.IntentKindGeneral || capN <= 0 {
			continue
		}
		out[kind] = capN
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// kindCapAllowsClaim 报告一条候选意图按其种类还能不能认领：同 kind 在跑数
// < cap 才放行。caps 为 nil（未启用）或意图无显式种类（general）时恒放行；
// 计数读失败也放行（fail-open——限流是为了治理倾斜，不是为了制造新故障面）。
func (e *Engine) kindCapAllowsClaim(t *Task, in *db.Node, caps map[string]int) bool {
	if len(caps) == 0 || in == nil {
		return true
	}
	kind := db.IntentKindFromPayload(in.Payload)
	capN, ok := caps[kind]
	if !ok {
		return true
	}
	running, err := t.Store.RunningIntentsCountByKind(kind)
	if err != nil {
		log.Printf("[engine] task %s 意图 #%d 的种类 %q 在跑数读取失败（放行）: %v",
			t.ID, in.ID, kind, err)
		return true
	}
	return running < capN
}

// ---------- 运行档位 Gate 接线（D-03-W2，0.15.143）----------
//
// 卡面两处挂点：claimNext 认领前（派发闸 runProfileAllowsClaim）、runIntent 的
// Tier3 动作审批判定处（动作闸 = steerHooks.PreToolUse——guard 链（审批/SoD）
// 的总入口，在 runIntent 组装时接上）。纪律：
//   - flag 关（run_profile_l2l3_enabled，默认）恒按 L1 裁决：L1 表 = {T1/T2
//     allow, T3 escalate}，两闸对 escalate/allow 都放行 ⇒ 行为与从前一致（本卡
//     零行为变化，只立裁决骨架）；档位行即使落了 L2/L3 也不提前生效。
//   - 读档每任务现读、无跨批缓存：派发闸每认领批一次；动作闸每次意图执行组装
//     闭包时一次（档位变更对下一条意图/下一次执行即时生效）。读取失败按 L1
//     （= 现行为，不是放行——fail-closed 口径）。
//   - Gate 只消费既有结论，不重做任何安全判定：Tier 输入来自 payload 的
//     tier3_required 标注（派发闸）或 agent.TierOf 的判定（动作闸，判定语义
//     零改动）；inPolicy（策略包覆盖）的判定源随 D-11 落地，W2 两闸接线恒传
//     true ⇒ deny 分支已完整实现（拒绝 + 审计 + 不产生审批卡片）但暂无真实
//     触发面，测试以直调方式钉死其语义。

// RunProfileL2L3SettingKey 是 L2/L3 自动能力的 feature flag（settings 键）。
// 只认 "true"；缺省/其余值/读取失败都按关（fail-closed 到现行为——开关读不出
// 来时绝不能偷偷开启 L2/L3 自动能力）。
const RunProfileL2L3SettingKey = "run_profile_l2l3_enabled"

// runProfileL2L3Enabled 读 feature flag。
func (e *Engine) runProfileL2L3Enabled() bool {
	if e == nil || e.m == nil || e.m.pg == nil {
		return false
	}
	v, ok, err := e.m.pg.GetSetting(RunProfileL2L3SettingKey)
	if err != nil || !ok {
		return false
	}
	return strings.TrimSpace(v) == "true"
}

// RunProfilePolicyVerifiedSettingKey 是策略包验证结果开关（settings 键，
// AUTO-28）：true=当前策略包已验证（签名/SHA256 校验通过、SoD/ActionGate
// 已装配）。保守默认：键缺失/非法值 = 未验证 = mode=auto 拒绝自主执行落
// L1（fail-closed——绝不静默给 L3）。真实判定源（guard.PolicyPack.Verify
// + SoD/ActionGate 装配探测）随 AUTO-29 D-11 落地后切换，本卡先落开关与
// 解析接线。
const RunProfilePolicyVerifiedSettingKey = "run_profile_policy_verified"

// runProfilePolicyVerified 读策略包验证开关（保守默认 false）。
func (e *Engine) runProfilePolicyVerified() bool {
	if e == nil || e.m == nil || e.m.pg == nil {
		return false
	}
	v, ok, err := e.m.pg.GetSetting(RunProfilePolicyVerifiedSettingKey)
	if err != nil || !ok {
		return false
	}
	return strings.TrimSpace(v) == "true"
}

// effectiveRunProfile 读档 helper（卡面①）。flag 关 → 静态 L1 行（不查档位表：
// L2/L3 行为未启用时档位行不参与裁决，热路径省一次查询）；flag 开 → 每任务现读
// GetOrDefault（无记录 = L1 默认档，最严而非放行）。AUTO-28：mode=auto 的行
// 按 ResolveRunProfileLevel 现场解析（策略包验证过→L3 bounded；未验证→拒绝
// 自主执行落 L1），解析是内存态派生不回写库（派生不是默认态）；mode=manual
// 行原样（用户锁定不被改写，旧任务保留已有 profile）。
func (e *Engine) effectiveRunProfile(t *Task) *db.RunProfile {
	l1 := &db.RunProfile{Level: db.RunProfileL1}
	if e == nil || e.m == nil || e.m.pg == nil || t == nil || !e.runProfileL2L3Enabled() {
		return l1
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return l1
	}
	p, err := e.m.pg.GetOrDefaultRunProfile(tid)
	if err != nil || p == nil {
		log.Printf("[run-profile] task %s 读档失败（按 L1 裁决）: %v", t.ID, err)
		return l1
	}
	if p.Mode == db.RunProfileModeAuto {
		resolved, rerr := db.ResolveRunProfileLevel(p.Mode, p.Level, e.runProfilePolicyVerified())
		if rerr != nil {
			log.Printf("[run-profile] task %s mode 解析失败（按原档裁决）: %v", t.ID, rerr)
			return p
		}
		p.Level = resolved
	}
	return p
}

// intentGateTier 是派发闸的 Tier 输入：意图层唯一既有的分层标注是链跳 L4 的
// tier3_required（0.15.138，chain_hop.go——「执行面（D-03 Gate）据此强制人工」
// 的约定即本卡兑现）。无标注的普通意图按 Tier1 参与派发裁决：派发层不重做
// Tier 判定（权威在 agent/tier_judge.go，执行层逐动作生效），Gate 只消费结论。
func intentGateTier(in *db.Node) int {
	if in == nil || len(in.Payload) == 0 {
		return 1
	}
	var p struct {
		Tier3Required bool `json:"tier3_required"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil || !p.Tier3Required {
		return 1
	}
	return 3
}

// runProfileAllowsClaim 派发闸（挂点一，claimNext 认领批内、claimIntent 之前）。
// deny = 跳过该候选（frontier 保留、不认领、不记 outcomes——与熔断闸同款跳过
// 语义）并记审计（best-effort，写失败留日志不阻断派发）；escalate/allow 照常
// 认领——escalate 的既有人工审批在执行层逐动作发生，派发层不代管。inPolicy 由
// 调用方传入，claimNext 接线恒 true（策略包覆盖判定源随 D-11 落地）。
func (e *Engine) runProfileAllowsClaim(t *Task, in *db.Node, inPolicy bool) bool {
	prof := e.effectiveRunProfile(t)
	if d := prof.Gate(intentGateTier(in), inPolicy); d == db.GateDeny {
		detail := fmt.Sprintf("意图 #%d 被运行档位 %s deny（策略包外，派发跳过，不产生审批卡片）", in.ID, prof.Level)
		log.Printf("[run-profile] task %s %s", t.ID, detail)
		e.auditRunProfileDeny(t, prof.Level, "dispatch", detail)
		return false
	}
	return true
}

// runProfileGateTool 动作闸（挂点二）：一次工具调用的档位裁决。deny → block +
// 审计（guard 链从未见到该调用 ⇒ 审批卡片无从产生——卡面「deny 不产生审批
// 卡片」）；escalate/allow → 放行进 guard 链（既有审批/SoD 语义零改动——flag
// 关时 T3 恒 escalate = 照旧走既有审批）。inPolicy 由调用方传入，runIntent 接线
// 恒 true（同上，判定源随 D-11）。
func (e *Engine) runProfileGateTool(t *Task, prof *db.RunProfile, toolKey string, input []byte, inPolicy bool) (bool, string) {
	if prof == nil {
		return false, ""
	}
	v := agent.TierOf(toolKey, input)
	if d := prof.Gate(int(v.Tier), inPolicy); d == db.GateDeny {
		detail := fmt.Sprintf("工具 %s（%s）被运行档位 %s deny（策略包外，不产生审批卡片）", toolKey, v.Tier.String(), prof.Level)
		log.Printf("[run-profile] task %s %s", t.ID, detail)
		e.auditRunProfileDeny(t, prof.Level, "action", detail)
		return true, runProfileDenyMessage(toolKey, prof.Level)
	}
	return false, ""
}

// runProfileDenyMessage 是动作闸 deny 的工具回执文案（harness 以 isErr 工具结果
// 回给模型）。明示这是终局拒绝不是审批等待——防止模型把 deny 当成「再试一次就
// 能过审批」而反复重试同一越界动作。
func runProfileDenyMessage(toolKey, level string) string {
	return fmt.Sprintf("运行档位 %s 已直接拒绝该动作（%s 越出策略包范围）。这不是审批等待、不会产生审批卡片，请停止该方向的后续尝试。", level, toolKey)
}

// auditRunProfileDeny 记一次 deny（best-effort：审计写失败不阻断派发/执行，
// 但必须留日志——卡面安全要求「audit 链写失败不阻断派发但必须留日志」）。
func (e *Engine) auditRunProfileDeny(t *Task, level, source, detail string) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	tid, _ := e.taskNumericID(t)
	payload, _ := json.Marshal(map[string]any{"task_id": t.ID, "task_numeric_id": tid, "level": level, "source": source})
	if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "system", ToolName: "run_profile", Action: "run_profile.deny",
		Reason: detail, Payload: payload,
	}); err != nil {
		log.Printf("[run-profile] task %s deny 审计写入失败: %v", t.ID, err)
	}
}

// ---------- worker 能力注册与匹配（D-04-W2，0.15.134）----------
//
// 三条口径（卡面明示）：
//  1. worker 无能力注册 = 全放行（旧行为，兼容）；
//  2. 注册后：意图 payload.kind ∈ worker 能力集才 CAS（在 kindCap 闸之后）；
//  3. 全 worker 不匹配 → 谁都能领（防饿死）：认领者不具备且全任务没有任何
//     注册 worker 具备该能力时放行。
// 观测面纪律：匹配失败只是跳过候选，不记 outcomes（不污染观测）。

// workerCapabilitySet 读本 worker 在本任务的注册能力集。未配置能力源 / 无 PG /
// 任务 id 非数字 / 读失败 → nil（未注册，全放行——读失败不收紧派发）。
func (e *Engine) workerCapabilitySet(t *Task, name string) map[string]bool {
	if e == nil || e.m == nil || e.m.pg == nil || e.WorkerCapabilitySource == nil {
		return nil
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return nil
	}
	caps, err := e.m.pg.WorkerCapabilities(tid, name)
	if err != nil {
		log.Printf("[engine] task %s worker %s 能力注册读取失败（按未注册放行）: %v", t.ID, name, err)
		return nil
	}
	if len(caps) == 0 {
		return nil // 未注册（含注册空清单）→ 全放行，旧行为
	}
	set := make(map[string]bool, len(caps))
	for _, c := range caps {
		set[c] = true
	}
	return set
}

// capabilityAllowsClaim 报告本 worker 能不能认领候选意图（能力匹配闸）。
// capSet==nil（未注册）恒放行；注册后意图 kind ∈ 能力集才放行；不在能力集时
// 反查全任务是否还有任何注册 worker 具备该能力——没有任何 worker 具备 ⇒ 放行
// （防饿死，卡面明示）。反查读失败 fail-open 放行并记日志：能力门是治理
// 倾斜的手段，不制造新故障面（与 kindCapAllowsClaim 同一口径）。
func (e *Engine) capabilityAllowsClaim(t *Task, capSet map[string]bool, in *db.Node) bool {
	if len(capSet) == 0 || in == nil {
		return true
	}
	kind := db.IntentKindFromPayload(in.Payload) // 与 kindCap 同一归一入口
	if capSet[kind] {
		return true
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return true
	}
	any, err := e.m.pg.TaskHasWorkerCapability(tid, kind)
	if err != nil {
		log.Printf("[engine] task %s 意图 #%d 的能力反查失败（放行防饿死口径维持）: %v",
			t.ID, in.ID, err)
		return true
	}
	return !any // 全任务没人具备 ⇒ 放行；有人具备（不是我）⇒ 跳过
}

// registerWorkerCapabilities 把 worker 的静态能力清单幂等写入注册表。
// workerLoop 入口调用（注册先于本 goroutine 的任何认领）。任何前置不满足
// （未配置能力源/无 PG/任务 id 非数字）都是 no-op；写入失败只记日志——
// 注册失败的 worker 视为未注册（全放行），不能因能力注册失败而停摆认领。
func (e *Engine) registerWorkerCapabilities(t *Task, name string) {
	if e == nil || e.m == nil || e.m.pg == nil || e.WorkerCapabilitySource == nil {
		return
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return
	}
	caps := e.WorkerCapabilitySource(t, name)
	if err := e.m.pg.RegisterWorkerCapabilities(tid, name, caps); err != nil {
		log.Printf("[engine] task %s worker %s 能力注册失败（按未注册全放行）: %v", t.ID, name, err)
	}
}

// releaseWorkerCapabilities 删除本 worker 的注册行（workerLoop 退出时防僵尸）。
// 与注册同样的 best-effort 口径：清理失败只记日志，下一次 engine.Run 的按任务
// 清场（resetWorkerCapabilities）兜底。
func (e *Engine) releaseWorkerCapabilities(t *Task, name string) {
	if e == nil || e.m == nil || e.m.pg == nil || e.WorkerCapabilitySource == nil {
		return
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return
	}
	if err := e.m.pg.DeleteWorkerCapabilities(tid, name); err != nil {
		log.Printf("[engine] task %s worker %s 能力注册清理失败: %v", t.ID, name, err)
	}
}

// resetWorkerCapabilities 清掉本任务的全部注册行（engine.Run 启动期调用）。
// 重启后 worker 编号与静态清单都可能变化：残留行会让防饿死反查把能力错记为
// 「有人能做」，饿死真实可领的意图——清场是权威口径，各 worker 入口注册随后
// 重建。失败只记日志（注册侧 upsert 幂等，极端残留由下一轮清场兜底）。
func (e *Engine) resetWorkerCapabilities(t *Task) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return
	}
	if err := e.m.pg.DeleteTaskWorkerCapabilities(tid); err != nil {
		log.Printf("[engine] task %s 能力注册清场失败: %v", t.ID, err)
	}
}

// recordWorkerKnowledge 把成功结算（done）意图的交接结论提取成一条结构化知识
// （D-04-W3，0.15.135）。确定性提取纪律（卡面）：
//   - 结论摘要唯一来源 = worker 交接轮写的 handoff 事实（不造第二套提取）；
//     无 handoff / 摘要为空的 done 意图不产知识行；
//   - 模板化截取：content=handoff 摘要（≤300 字符）、condition=意图摘要/文本
//     （≤120 字符）——入库前定长（安全要求：注入面不再放大）；
//   - capability = intent_kind 词汇基座归一（与 D-04-W2 注册表同源）；
//   - 只认 done（blocked/exhausted 的兜底 marker 不是结论）；best-effort：
//     任何失败只记日志，不阻塞结算、不改写终态。
func (e *Engine) recordWorkerKnowledge(t *Task, intent *db.Node, state string) {
	if e == nil || t == nil || t.Store == nil || intent == nil || state != "done" {
		return
	}
	if e.m != nil && e.m.pg != nil {
		// 幂等守卫：同一源意图只产一条 candidate（replay/补跑不重复入库）。
		var dup bool
		if qerr := e.m.pg.QueryRow(
			`SELECT EXISTS(SELECT 1 FROM worker_knowledge WHERE exploration_id=$1 AND source_intent_id=$2)`,
			t.Store.ID(), intent.ID).Scan(&dup); qerr == nil && dup {
			return
		}
	}
	summary, ok, err := t.Store.IntentHandoffSummary(intent.ID)
	if err != nil {
		log.Printf("[worker-knowledge] task %s 意图 #%d 交接摘要读取失败（跳过）: %v", t.ID, intent.ID, err)
		return
	}
	content := truncateRunes(strings.TrimSpace(summary), 300)
	if !ok || content == "" {
		return
	}
	condition := ""
	var p struct {
		Summary string `json:"summary"`
		Text    string `json:"text"`
	}
	if json.Unmarshal(intent.Payload, &p) == nil {
		condition = strings.TrimSpace(p.Summary)
		if condition == "" {
			condition = strings.TrimSpace(p.Text)
		}
	}
	condition = truncateRunes(condition, 120)
	if _, err := t.Store.AddWorkerKnowledge(intent.ID, db.IntentKindFromPayload(intent.Payload), condition, content); err != nil {
		log.Printf("[worker-knowledge] task %s 意图 #%d 知识写入失败（忽略）: %v", t.ID, intent.ID, err)
	}
}

// recordIntentBreaker 是意图派发熔断的结算记账（D-09-W1，0.15.139）：
//   - done = 成功：清零并收表（半开试探成功 → closed，卡面④）；
//   - 失败按 D-04-W1 分类器归类：【可重试类】（RATE_LIMITED/软 MODEL_ERROR/
//     TIMEOUT）才计数——不可重试类（TOOL_ERROR/SCOPE_DENIED/UNKNOWN/硬模型
//     失败）是确定性失败，重试无意义，不计数（卡面②）；
//   - 达阈值熔断打开：审计必落（安全要求「绝不静默」）+ 日志。Supervisor
//     health 事件词表缺口如实登记（eventTarget 十类事件无 health，supervisor.go
//     不在本卡允许文件——扩展归后续批次，见交付报告）。
//
// 与租约回收的时序正交：回收只把 running 改回 open（无结算 Record），本函数
// 只在 runIntent 终态分流处被调——无共享路径，无冲突（停止条件核对结论）。
func (e *Engine) recordIntentBreaker(t *Task, intentID int64, state string, reason harness.TerminalReason, runErr error) {
	if e == nil || t == nil {
		return
	}
	if state == "done" {
		e.intentBreakers.clear(intentID)
		return
	}
	fail := agent.ClassifyWorkerFailure(reason, runErr, false)
	if !fail.Retryable {
		return
	}
	if tripped := e.intentBreakers.recordFail(intentID); !tripped {
		return
	}
	detail := fmt.Sprintf("意图 #%d 连续可重试类失败达阈值（%s），派发熔断 %v 后半开试探",
		intentID, fail.Kind, IntentBreakerConfig().OpenDuration)
	log.Printf("[breaker] task %s %s", t.ID, detail)
	if e.m != nil && e.m.pg != nil {
		payload, _ := json.Marshal(map[string]any{"task_id": t.ID, "intent_id": intentID, "kind": string(fail.Kind)})
		if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
			Actor: "system", ToolName: "breaker", Action: "intent_breaker_open",
			Reason: detail, Payload: payload,
		}); err != nil {
			log.Printf("[breaker] task %s 意图 #%d 熔断审计写入失败: %v", t.ID, intentID, err)
		}
	}
}

// dispatcherMayClaim 判定当前 worker 这次能不能参与认领。
//
// auto 的二重身份：auto 是**分发者**（派工），也是组里没人时的**兜底执行者**。
//   - 组里有可用成员 ⇒ auto 让位（成员干活，它是分发者）；
//   - 组里没有可用成员 ⇒ 放行 auto（它是唯一能让任务不停下来的执行者）。
//
// 判据在 server 侧（manager.go）：engine 不查群成员表。
func (e *Engine) dispatcherMayClaim(t *Task, name string) bool {
	if e.GroupDispatcherClaimable == nil {
		return true
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return true // task id 不是数字 ⇒ 不存在大厅（大厅按 task id 关联）⇒ 不设闸门
	}
	return !e.GroupDispatcherClaimable(tid, name)
}

// groupCapAllowsClaim 快速判定组内并发上限：还有空位才继续去认领。
//
// 这是**快路径**，不是权威判定：权威判定在 claimIntentWithinGroupCap 的事务里
// （计数与认领同一条路径 ⇒ 并发认领不会都越过上限）。快路径的作用是"到顶了就别
// 进候选循环"，省掉每个候选意图一次事务。数不出来时不在这里收紧：事务里数不出来
// 会 fail closed（不认领）。
func (e *Engine) groupCapAllowsClaim(t *Task) bool {
	limit, hasGroup := e.groupConcurrencyLimit(t)
	if !hasGroup || limit <= 0 {
		return true
	}
	// 有群组才把画像并发（2/3/5）和组内上限取较小值。没有群组的任务不在这里新造槽位。
	limit = tightenGroupLimit(limit, e.taskResourceCap(t))
	if e.GroupRunningIntents == nil {
		return true
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return true
	}
	running, err := e.GroupRunningIntents(tid)
	if err != nil {
		return true
	}
	return running < limit
}

// tightenGroupLimit 把群组上限收紧到资源画像的并发。画像读不到时 resourceCap=0，保持原上限。
func tightenGroupLimit(groupLimit, resourceCap int) int {
	if groupLimit <= 0 || resourceCap <= 0 || resourceCap >= groupLimit {
		return groupLimit
	}
	return resourceCap
}

// taskResourceCap 每次认领现读 tasks.difficulty / execution_mode，不使用内存快照。
// 读失败返回 0，调用方保持原来的组内上限。
func (e *Engine) taskResourceCap(t *Task) int {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return 0
	}
	id, ok := e.taskNumericID(t)
	if !ok {
		return 0
	}
	row, err := e.m.pg.GetTask(id)
	if err != nil || row == nil {
		return 0
	}
	capN := agent.ResolveProfile(row.Difficulty, row.ExecutionMode).WorkerConcurrency
	if capN <= 0 {
		return 0
	}
	return capN
}

// groupConcurrencyLimit 读这个 task 所属群组的并发上限；ok=false 表示没有群组。
func (e *Engine) groupConcurrencyLimit(t *Task) (int, bool) {
	if e.GroupConcurrencyLimit == nil {
		return 0, false
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		return 0, false
	}
	return e.GroupConcurrencyLimit(tid)
}

// taskNumericID 把 task 的字符串 id 解析成数值 id（大厅/额度都按数值 id 关联）。
func (e *Engine) taskNumericID(t *Task) (int64, bool) {
	if t == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

// claimIntent 认领一个意图（受群组并发上限约束）。
//
// 没有群组的 task（平台的绝大多数任务）走原路径：单条 CAS open→running，行为与
// 从前完全一致。有群组的 task 走"带闸门的认领"：上限判定与认领在**同一个事务**
// 里完成 ⇒ 两个并发认领不会都越过上限（原子性见 manager.claimIntentWithinGroupCap）。
func (e *Engine) claimIntent(t *Task, intentID int64, name string) bool {
	claimed := e.claimIntentCAS(t, intentID, name)
	if claimed {
		// D-02（0.15.127）：认领成功 = 意图进入执行 → DAG 镜像置 in_progress
		// （权威写；认领者是权威，不存在版本冲突面）。
		e.syncPlanNodeStatus(t, intentID, db.PlanNodeInProgress, false)
	}
	return claimed
}

func (e *Engine) claimIntentCAS(t *Task, intentID int64, name string) bool {
	if _, hasGroup := e.groupConcurrencyLimit(t); !hasGroup {
		claimed, err := t.Store.ClaimIntent(intentID, name)
		if err != nil {
			log.Printf("[worker %s] task %s 认领意图 #%d 失败: %v", name, t.ID, intentID, err)
		}
		return claimed
	}
	tid, ok := e.taskNumericID(t)
	if !ok {
		claimed, err := t.Store.ClaimIntent(intentID, name)
		if err != nil {
			log.Printf("[worker %s] task %s 认领意图 #%d 失败: %v", name, t.ID, intentID, err)
		}
		return claimed
	}
	claimed, err := e.m.claimIntentWithinGroupCap(tid, t.Store.ID(), intentID, name)
	if err != nil {
		log.Printf("[worker %s] task %s 认领意图 #%d 失败: %v", name, t.ID, intentID, err)
		return false
	}
	return claimed
}

// syncPlanNodeStatus 是 Engine 侧的 DAG 镜像写入口（认领/结算等生命周期事件）。
// 权威写（expectVersion<0）；镜像行缺失（旧意图）静默跳过；失败只记日志，
// 不阻塞执行面。
func (e *Engine) syncPlanNodeStatus(t *Task, intentID int64, status string, countsAsRetry bool) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil || t.Store == nil {
		return
	}
	if err := e.m.pg.Plan(t.Store.ID()).SetNodeStatus(intentID, status, -1, countsAsRetry); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("[plan-dag] task %s 意图 #%d 镜像 %s 失败: %v", t.ID, intentID, status, err)
	}
}

// terminateCauseLabel 把终态原因渲染成一句人话（裸退出标记用）。
func terminateCauseLabel(err error, reason harness.TerminalReason) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return string(reason)
}

// ---------- 治理原语（方案 v7：auto 监督环的工具后端）----------
//
// 全部是确定性方法：监督者（auto）通过治理工具调用，护栏在方法内，
// 工具层不做二次判断。d2d 原则：LLM 判断，确定性代码兜底。

// Drain 置/清任务的软截止（v7 ⑤）：drain=true ⇒ 停派新意图（planner 与
// claim 双闸），在飞的 worker 自然收尾；drain=false 恢复正常派发。可逆。
func (e *Engine) Drain(taskID string, on bool) {
	e.stagnationMu.Lock()
	if e.drained == nil {
		e.drained = map[string]bool{}
	}
	if on {
		e.drained[taskID] = true
	} else {
		delete(e.drained, taskID)
	}
	// 软截止状态每次翻转都重置「收尾完成」播报位：新一轮软截止重新计判据。
	e.drainDoneNotified.Delete(taskID)
	e.stagnationMu.Unlock()
	if t, ok := e.m.Task(taskID); ok && t != nil {
		verb := "进入软截止（停派新意图，在飞收尾）"
		if !on {
			verb = "解除软截止（恢复正常派发）"
		}
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: "【治理】任务 " + verb})
	}
}

// Drained 报告任务是否处于软截止（0.15.54 语义：只停规划面的新意图派发；
// 已派发未认领的工作照旧被认领收尾——全冻结走暂停）。
func (e *Engine) Drained(taskID string) bool {
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	return e.drained[taskID]
}

// notifyDrainComplete 软截止收尾播报（0.15.55）：完成判据是【意图清零】
// （open/running/paused 全无）——清零时播报一次；软截止翻转时由 Drain 清位。
func (e *Engine) notifyDrainComplete(t *Task) {
	if e == nil || t == nil || t.Store == nil {
		return
	}
	n, err := t.Store.CountActiveIntents()
	if err != nil || n > 0 {
		return
	}
	if _, loaded := e.drainDoneNotified.LoadOrStore(t.ID, struct{}{}); !loaded {
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
			Summary: "【治理】软截止收尾完成：已派发工作全部落定（意图清零）——可走 task_conclude 收尾，或解除软截止恢复派发"})
	}
}

// ExtendIntent 给监督者的意图延期入口（v7：上限 5 次，D1 软着陆同通道）：
// running 意图只加延期余量（下次预算到线时软着陆判定放行）；blocked 意图
// 直接重开。返回 (是否生效, 说明)。
func (e *Engine) ExtendIntent(taskID string, intentID int64) (bool, string) {
	t, ok := e.m.Task(taskID)
	if !ok || t == nil || t.Store == nil {
		return false, "task 不存在"
	}
	// F2 互斥（先取锁后记账，放弃时延期配额不被空耗）：worker finalize 正在
	// 转换同一意图时放弃本次延期，下轮监督重试即可——比把 running 意图强行
	// 转 open 撞出竞态便宜。锁序 intentOps → stagnationMu，与 worker finalize
	// 持锁后进 tryExtend（取 stagnationMu）一致，无死锁环。
	ops := e.tryLockIntentOps(taskID)
	if ops == nil {
		return false, fmt.Sprintf("意图 #%d 的终态转换正在进行，本次延期放弃（下轮监督重试）", intentID)
	}
	defer ops.Unlock()
	e.stagnationMu.Lock()
	if e.intentExtends == nil {
		e.intentExtends = map[string]int{}
	}
	key := taskID + ":" + fmt.Sprintf("%d", intentID)
	if e.intentExtends[key] >= intentExtendSupervisorBudget {
		e.stagnationMu.Unlock()
		return false, fmt.Sprintf("意图 #%d 已延期 %d 次（监督者上限），再延需人工", intentID, intentExtendSupervisorBudget)
	}
	e.intentExtends[key]++
	n := e.intentExtends[key]
	e.stagnationMu.Unlock()
	// blocked 意图直接重开（transitionIntentState 失败即目标不在 blocked 态——
	// 静默忽略：running 意图的延期只加余量）。
	_ = transitionIntentState(t.Store, intentID, "blocked", "open")
	summary := fmt.Sprintf("【治理延期】意图 #%d 获得追加预算（第 %d/%d 次）——监督者判定仍有产出价值", intentID, n, intentExtendSupervisorBudget)
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	return true, summary
}

// StopIntent 停掉一个跑偏的意图（v7：转 exhausted 带理由）。
func (e *Engine) StopIntent(taskID string, intentID int64, reason string) (bool, string) {
	t, ok := e.m.Task(taskID)
	if !ok || t == nil || t.Store == nil {
		return false, "task 不存在"
	}
	// F2 互斥：与 worker finalize 同一把锁——worker 正落终态时本次停止放弃，
	// 意图既然已在收尾，监督者下轮再看即可。
	ops := e.tryLockIntentOps(taskID)
	if ops == nil {
		return false, fmt.Sprintf("意图 #%d 的终态转换正在进行，本次停止放弃（下轮监督重试）", intentID)
	}
	defer ops.Unlock()
	// 单一结算原语：CAS running→blocked + 附写治理停止原因 + 幂等侧效分发。
	// 最终真实终态是 blocked（保持既有裁决语义，不再先 exhausted 再被无条件覆盖）。
	cur, _, conflict, err := e.settleIntentTerminal(t, intentID, "running", "blocked", "", &intentSettleOpts{blockReason: "治理停止：" + reason})
	if err != nil {
		if conflict {
			return false, fmt.Sprintf("停止失败（意图不在 running 态，已并发落为 %s）: %v", cur, err)
		}
		return false, "停止失败（意图不在 running 态？）: " + err.Error()
	}
	summary := fmt.Sprintf("【治理停止】意图 #%d 已停（%s）——监督者判定跑偏/无前景", intentID, trunc(reason, 80))
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	return true, summary
}

// settleIntentsOnConclude 收尾清理（方案 v9 批次1⑦）：终态必须是终态——把残留
// 的 open/blocked 意图统一置 stopped，done 任务不再带尾巴（监督快照/rerun 队列
// 不再被旧尾巴污染）。best-effort：失败只记日志，不影响收尾本身。
func (e *Engine) settleIntentsOnConclude(t *Task, reason string) {
	if t == nil || t.Store == nil {
		return
	}
	if ids, err := t.Store.StopNonTerminalIntentsReturning(reason); err != nil {
		log.Printf("[conclude] task %s 非终态意图清理失败: %v", t.ID, err)
	} else if len(ids) > 0 {
		log.Printf("[conclude] task %s 收尾清理非终态意图 %d 条", t.ID, len(ids))
		// 提交后逐条 fan-out 终态侧效（DAG 镜像 + 幂等状态派生）；best-effort：
		// 侧效内部失败只记日志，不回滚已提交的批量收尾。
		for _, id := range ids {
			e.dispatchIntentSettlement(t, id, "stopped", true, nil, false)
		}
	}
	// W11①（方案 v10 §6）：终态同时过期 task/task_tool 级 SoD 改判（随任务生命周期，
	// 终态后改判不可用）。本函数是所有终态路径的汇合点（ConcludeTask / 停滞闸 /
	// 四路终态分支都调它），在这里挂一次即可全覆盖。best-effort：失败只记日志。
	if id, ok := e.taskNumericID(t); ok && e.m != nil && e.m.pg != nil {
		if err := e.m.pg.ExpireTaskSodOverrides(id); err != nil {
			log.Printf("[conclude] task %s SoD 改判过期失败: %v", t.ID, err)
		}
	}
}

// quotaBlockedIntents 返回本任务额度阻塞（模型链耗尽）意图数；读失败按 0（防御：
// 这个数只用于收尾守卫，读失败时不误伤正常收尾——真正的暂停由 worker 路径触发）。
func (e *Engine) quotaBlockedIntents(t *Task) int {
	if t == nil || t.Store == nil {
		return 0
	}
	n, err := t.Store.CountIntentsBlockedByReason(db.IntentBlockedLLMQuota)
	if err != nil {
		return 0
	}
	return n
}

// refuseDoneIfQuotaBlocked 是所有「落 done」路径的统一守卫（v0.10.1，task#9 现场）：
// 存在额度阻塞意图 ⇒ 此刻的「达成/可收尾」是额度死态下的假象（worker 全堵死、
// planner 无新鲜事实可判），落 done 只会把任务伪装成已完成。拦截并转自动暂停，
// 返回 true = 已拦截（调用方不得再落终态）。
func (e *Engine) refuseDoneIfQuotaBlocked(t *Task, why string) bool {
	if n := e.quotaBlockedIntents(t); n > 0 {
		log.Printf("[conclude-guard] task %s %s 被拦：存在 %d 个额度阻塞意图——转自动暂停待人工恢复", t.ID, why, n)
		e.noteLLMQuotaExhausted(t)
		return true
	}
	return false
}

// refuseDoneIfNoOutput 零产出守卫（v0.11.1 P0）：直投任务抽干但探索图上没有任何
// fact/finding 产出时，不落 done。
//
// 为什么要有：v0.11.0 E2E 实证——LLM 可以在不执行任何工具的情况下「幻觉收口」：
// 零工具调用、零写回、零裁决，直接 report 一条编造的漏洞并 20 秒落 done。收尾只
// 看意图抽干，不看有没有真实产出，幻觉路径畅通。守卫口径：图上存在 fact 或
// finding 节点即算有产出（worker 写回与漏洞登记都落这两类节点）；判定不了
// （基础设施错误）不拦——收尾路径不因查询失败卡死。
// 动作：转 paused 等人工确认（与额度守卫同一条控制链语义），而不是继续 running
// 空转——零产出抽干大概率意味着执行链路有异常，等人看一眼。
func (e *Engine) refuseDoneIfNoOutput(t *Task, why string) bool {
	if t == nil || t.Store == nil || e.isTaskTerminal(t) {
		return false
	}
	total, err := t.Store.CountKindsUnscoped(db.KindFact, db.KindFinding)
	if err != nil {
		return false // 判定不了不拦（收尾路径不因基础设施错误卡死）
	}
	if total > 0 {
		return false
	}
	log.Printf("[conclude-guard] task %s %s 被拦：探索图零产出（无 fact/finding）——转自动暂停待人工确认", t.ID, why)
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
		Summary: "【自动暂停】直投意图已执行完毕但没有任何写回产出（无 fact/finding）——为防「假完成」已暂停：人工确认后可恢复任务或手工收尾。"})
	if won, err := e.m.SetTaskStatusGuarded(t.ID, "paused"); err != nil {
		log.Printf("[conclude-guard] task %s 转暂停失败: %v", t.ID, err)
	} else if won {
		// v0.18.76（PAUSE-GUARD-REAL-1）：status='paused' 只是状态列文案，不置 paused
		// 布尔列与引擎暂停位的任务实际上仍在跑（UI 显 running、异常中心仍当运行中扫、
		// goalless 分支会重入守卫重复播报）。补真暂停：先置引擎暂停位并取消在飞运行，
		// 再把 paused 列落库；落库失败时 fail-closed 保留引擎暂停位，不回滚 status。
		e.Pause(t.ID, agent.AbortPausedByOrchestrator)
		if err := e.m.ApplyTaskPause(t.ID); err != nil {
			log.Printf("[conclude-guard] task %s 真暂停落库失败（引擎暂停位已保留，fail-closed）: %v", t.ID, err)
			e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
				Summary: "【自动暂停】任务已暂停但 DB 暂停位未落库：引擎已暂停、不会继续执行；请人工确认后处理（可恢复任务或手工收尾）。"})
		}
		return true
	}
	return false
}

// noteLLMQuotaExhausted 模型链耗尽的任务级止损：播报 + 走宿主的自动暂停回调
// （人工暂停同一条控制链）。同一轮耗尽风暴只触发一次；Resume 后重新武装。
func (e *Engine) noteLLMQuotaExhausted(t *Task) {
	if t == nil {
		return
	}
	if _, loaded := e.quotaPausedOnce.LoadOrStore(t.ID, struct{}{}); loaded {
		return
	}
	if e.IsPaused(t.ID) || e.isTaskTerminal(t) {
		// 已暂停/已终态：没有可暂停的东西。终态防御在这里兜底（quotaPausedOnce
		// 也顺带挡住后续重复播报）。
		return
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
		Summary: "【自动暂停】模型额度耗尽：任务已暂停等待人工处理——补充额度/切换 LLM 配置后手工恢复，" +
			"额度阻塞的意图会在更换配置后自动重开"})
	if e.OnLLMQuotaExhausted != nil {
		go e.OnLLMQuotaExhausted(t.ID)
	}
}

// ConcludeTask 收尾任务（v7 双签）：三门满足（无 running/open 意图 + 有产出）
// ⇒ 直接 conclude；不满足 ⇒ 返回需人工（调用方转 ask）。
func (e *Engine) ConcludeTask(taskID, summary string) (bool, string) {
	t, ok := e.m.Task(taskID)
	if !ok || t == nil || t.Store == nil {
		return false, "task 不存在"
	}
	// v0.10.1 门4：额度阻塞意图存在 ⇒ 不是「实质达成」而是「跑不动了」——
	// 原三门只查 running/open，blocked 的额度死态意图不计入 ⇒ 全堵死+有产出
	// 就能 conclude 出「已完成」（task#9 现场）。拦下并转自动暂停。
	if n := e.quotaBlockedIntents(t); n > 0 {
		e.noteLLMQuotaExhausted(t)
		return false, fmt.Sprintf("第4门不满足：存在 %d 个额度阻塞意图（模型链耗尽）——任务转自动暂停，补充额度后人工恢复", n)
	}
	// 门5（0.15.51）：open goal 未闭合 ⇒ 人工/规划立的收口条件未满足——不直接收，
	// 转需人工确认。人类立的目标不由 agent 的「实质达成」判定静默绕过（实测两起：
	// task 2 被 goal 达成误判收尾、task 4 在 goal 55 仍 open 时被监督者以三门满足
	// 直接 conclude 且规划者还在派新意图——过早收尾连发）。
	if openGoal, err := t.Store.HasOpenGoal(); err == nil && openGoal {
		return false, "第5门不满足：存在未闭合的 open goal（收口条件）——需人工确认收尾"
	}
	running, _ := t.Store.RunningIntentIDs()
	openIntents, _ := t.Store.OpenIntentsCount()
	var facts, findings int
	_ = e.m.pg.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='fact'`, t.ExpID).Scan(&facts)
	_ = e.m.pg.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='finding'`, t.ExpID).Scan(&findings)
	assets := 0
	_ = e.m.pg.QueryRow(`SELECT count(*) FROM assets WHERE id IN (SELECT CAST(n.payload->>'asset_id' AS BIGINT) FROM exploration_nodes n WHERE n.exploration_id=$1 AND n.kind='fact' AND n.payload->>'asset_id' IS NOT NULL)`, t.ExpID).Scan(&assets)
	if len(running) > 0 || openIntents > 0 || facts+assets+findings == 0 {
		return false, fmt.Sprintf("三门未满足：running=%d open=%d 产出(f/a/f)=%d/%d/%d——需人工确认收尾", len(running), openIntents, facts, assets, findings)
	}
	if won, err := e.m.SetTaskStatusGuarded(t.ID, "done"); err != nil || !won {
		return false, "收尾落终态失败/已被判"
	}
	e.settleIntentsOnConclude(t, "任务收尾：治理判定终态，残留非终态意图统一 stopped")
	e.freezeReplayCorpus(t.ID)
	timedOut := e.m.TaskStatus(t.ID) == "timeout"
	if !timedOut && e.LegacyDistiller != nil {
		e.LegacyDistiller(t)
	}
	e.emitAuditSummary(t)
	e.emitTaskTokenTotal(t) // W9（方案 v10 §6）：终态播报 token 总量
	if timedOut {
		detail, ok := e.unmetTimeoutDetail(t, "【完成闸】治理收尾时目标未全部达成，终态记 timeout")
		if !ok {
			detail = "【完成闸】治理收尾时目标未全部达成，终态记 timeout"
		}
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: detail})
		return true, "还有未达成目标，终态记 timeout，未记 done"
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: "【治理收尾】监督者判定目标实质达成（三门满足）：" + trunc(summary, 120)})
	return true, "任务已收尾"
}

// unmetTimeoutDetail 在完成闸把 done 改成 timeout 之后，把未达成目标写进活动。
// 没有未达成目标时 ok 为 false，调用方不要写「未达成」。
func (e *Engine) unmetTimeoutDetail(t *Task, lead string) (string, bool) {
	if t == nil || e.m == nil || e.m.pg == nil {
		return "", false
	}
	n, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil {
		return "", false
	}
	unmet, err := e.m.pg.UnmetGoalsByTask(n)
	if err != nil || len(unmet) == 0 {
		return "", false
	}
	var b strings.Builder
	b.WriteString(lead)
	b.WriteString("。未达成：")
	for i, g := range unmet {
		if i >= 8 {
			fmt.Fprintf(&b, "；另有 %d 条", len(unmet)-i)
			break
		}
		if i > 0 {
			b.WriteString("；")
		}
		text := strings.TrimSpace(g.Text)
		if text == "" {
			text = fmt.Sprintf("#%d", g.NodeID)
		}
		criteria := strings.TrimSpace(g.Criteria)
		if criteria == "" {
			criteria = "（无判定标准）"
		}
		fmt.Fprintf(&b, "%s（标准：%s；%s）", text, criteria, g.Reason)
	}
	return b.String(), true
}
