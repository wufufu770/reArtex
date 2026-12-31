package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Planner is the event-driven LLM planner (docs §4.3): each time the asset or
// exploration graph changes (debounced), it reads the exploration route, queries
// assets, judges whether the task goal is met, and emits 0..N exploration intents
// into the frontier. It is the sole intent generator.
type Planner struct {
	findingRecorder   FindingRecorder
	prov              llm.Provider
	model             string
	tx                *transcript.Store                      // raw LLM conversation persistence (nil = off)
	window            int                                    // context window in tokens (for compaction)
	windowFn          func() int                             // optional dynamic task-chain minimum
	maxTurns          int                                    // max agent turns per run (0 ⇒ 硬缺省 10，>12 夹到 12)
	killWork          func(intentID int64) error             // engine callback to terminate a running work (nil = off)
	steerWork         func(intentID int64, msg string) error // engine callback to steer a running work mid-run (nil = off)
	proxyAddr         string                                 // recording proxy for WebFetch (empty = direct)
	proxyCACert       string                                 // recording proxy's CA cert path (HTTPS verify)
	webSearch         WebSearchOpts                          // web_search tool backend selection (off by default)
	workDir           string                                 // shared work dir (surfaced in prompt as artifact-output target)
	injectConstraints func() bool                            // resolver: inject task operation constraints into system prompt? (nil = yes)
	nonStreamingFn    func() bool                            // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn      func() bool                            // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn       func() int                             // resolver: per-reply output cap (nil/0 = send no cap)
	compactor         *Compactor                             // cold-node compaction (§7); nil = disabled

	// markGoalUnreachable 是宿主回调（Server ExceptionCenter）：标记某目标不可达并
	// 暂停任务等人工裁定（nil = 工具不可用）。agent 包不能 import server ⇒ 走回调。
	markGoalUnreachable func(goalID int64, reason string) error

	// todos keeps ONE plan-scratchpad per task (keyed by exploration id) so the
	// planner's multi-step plan survives across wake-ups — each Plan() is a fresh
	// session, but the shared store lets it record a serial exploit chain once and
	// dispatch it step-by-step across rounds instead of front-loading it in parallel.
	todoMu sync.Mutex
	todos  map[int64]*actool.TodoStore

	// strategyContext 是「给 planner 注入哪些策略摘要」的回调（宿主侧装配）。
	// situationAppend 是「业务建模摘要段 + 偏锋判据段」的追加回调（合并施工 G-19）：
	// 两个功能统一走这一个口子拼进态势，每轮现取（易变内容不进 system）。
	// nil = 不注入。
	strategyContext func(taskID int64) string
	situationAppend func(taskID int64) string
	// playbookContext 是「给 planner 注入历史攻击链先例（Playbook）」的回调
	//（I-02，0.15.212，宿主侧装配；只读块，≤3 条）。nil = 不注入。
	playbookContext func(taskID int64) string
	// kbContext 是「给 planner 注入历史打法（KB Top-3）」的回调（I-03，0.15.213，
	// 宿主侧装配；只读块，≤3 条，每条带 strategy_id 引用，与策略摘要块去重）。
	// nil = 不注入。
	kbContext func(taskID int64) string
	// ownerContext 是「给 planner 注入 Owner 偏好子集」的回调（J-01，0.15.219，
	// 宿主侧装配；只读块，四级记忆按 chat > task-hall > project > owner 合并后
	// 的与任务相关键值）。worker 不读 Owner 偏好——只有 planner 态势这一扇门。
	// nil = 不注入。
	ownerContext func(taskID int64) string

	// guardProvider 是「按任务号取 guard hook」的回调（0.15.13 宿主侧装配）。
	// planner 的工具调用此前连 guard hook 都不过——基线预检/短路表/拦截规则/
	// 审计链只盖 worker 与 chat，是 SoD 覆盖边界文档留档的最大缺口。nil = 不挂
	// （离线/测试场景）。SoD 链仍只挂 worker（链的 scope 判定依赖任务范围，
	// planner 的 DB 写工具过链只会平添规整器延迟，见文档边界）。
	guardProvider func(taskID int64) harness.HookRunner
}

func NewPlanner(prov llm.Provider, model, workDir string, tx *transcript.Store, window, maxTurns int) *Planner {
	return &Planner{prov: prov, model: model, workDir: workDir, tx: tx, window: window, maxTurns: maxTurns, todos: map[int64]*actool.TodoStore{}}
}

func (p *Planner) SetCompactionWindowResolver(fn func() int) { p.windowFn = fn }

// scaledMaxTurns 在每次规划前现读任务难度和 execution_mode，并按画像缩放。
// 任务 1.6：0/超限配置不再不限，统一夹进 [8,12] 的硬上限；读不到任务行时
// 退回有界配置值，不把规划收成 1。不改 worker 的 maxTurns：画像轮次只约束 planner。
func (p *Planner) scaledMaxTurns(ts *db.ExplorationStore) int {
	if p == nil {
		return IntentMaxTurnsDefault
	}
	configured := BoundIntentMaxTurns(p.maxTurns)
	if ts == nil {
		return configured
	}
	difficulty, mode, err := ts.TaskResourceFields()
	if err != nil {
		return configured
	}
	return ScaledIntentMaxTurns(configured, ResolveProfile(difficulty, mode).PlannerRounds)
}

// SetGuardProvider 注入「按任务号取 guard hook」回调（0.15.13：基线预检/短路表/
// 拦截规则/审计链此前只盖 worker 与 chat——planner 的工具调用全部绕过，见
// docs/SoD链覆盖边界.md 的已知缺口表）。nil = 不挂。
func (p *Planner) SetGuardProvider(fn func(taskID int64) harness.HookRunner) {
	p.guardProvider = fn
}

// SetCompactor wires the cold-node compactor (cold-digest §7). Called each
// planner wake-up to advance the round counter, maintain cold stamps, and
// (off the hot path) fold cold nodes into digests. nil = feature disabled.
func (p *Planner) SetCompactor(c *Compactor) { p.compactor = c }

// SetNonStreaming wires a resolver deciding whether runs use the non-streaming
// model path (true = non-streaming). nil/unset = streaming (default).
func (p *Planner) SetNonStreaming(fn func() bool) { p.nonStreamingFn = fn }

func (p *Planner) nonStreaming() bool { return p.nonStreamingFn != nil && p.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether runs use the experimental noa
// context-compression mechanism. nil/unset = off (built-in compaction). Read per
// run so the settings toggle takes effect without rebuilding the agent.
func (p *Planner) SetNoaEnabled(fn func() bool) { p.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (p *Planner) SetMaxTokens(fn func() int) { p.maxTokensFn = fn }

func (p *Planner) maxTokens() int {
	if p.maxTokensFn == nil {
		return 0
	}
	return p.maxTokensFn()
}

func (p *Planner) compactionWindow() int {
	if p.windowFn != nil {
		return p.windowFn()
	}
	return p.window
}

// SetProxy points the planner's WebFetch at the recording proxy plus the CA cert
// it trusts to verify HTTPS through it (empty addr = direct).
func (p *Planner) SetProxy(addr, caCert string) { p.proxyAddr, p.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the planner (off by default).
func (p *Planner) SetWebSearch(o WebSearchOpts) { p.webSearch = o }

// webAccessFor 是 planner 联网能力的执行层强制门（A-15）：代理地址与任务身份
// 缺一不可——任一缺失，WebFetch 直接不装配（而不是「开着但没人管」）；联网搜索
// 的独立出口代理缺失即禁用（「空则直连」是本项要堵的第二条直连旁路：搜索流量
// 不经录制代理，范围判定与留痕都看不见）。三者齐全时行为与原先一致：WebFetch
// 经录制代理 + 任务身份。
func (p *Planner) webAccessFor(taskID int64) (fetch, search bool) {
	if p.proxyAddr == "" || taskID <= 0 {
		return false, false
	}
	fetch = true
	search = WebSearchReady(p.webSearch) // R1：与其余三路同口径（shared 判定）
	return fetch, search
}

// checkProxyReachable 对录制代理地址做一次 TCP 探测（短超时）：A-15 的启动期
// fail-closed——代理挂了就拒本轮规划，不让任务进入「看似在跑、实际无网」的
// 状态。只探 TCP 可达，不做 HTTP 往返（代理忙时的慢响应不该拖垮规划轮）。
func checkProxyReachable(proxyAddr string) error {
	addr := strings.TrimPrefix(strings.TrimPrefix(proxyAddr, "http://"), "https://")
	if addr == "" {
		return fmt.Errorf("代理地址为空")
	}
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// SetConstraintInject wires a resolver deciding whether this task's operation
// constraints get injected into the planner system prompt. Read per round so the
// settings toggle takes effect without rebuilding the agent. nil = inject (default).
func (p *Planner) SetConstraintInject(fn func() bool) { p.injectConstraints = fn }

// SetStrategyContextProvider 装入「给 planner 注入哪些策略摘要」的回调。
//
// 为什么用回调注入而不是直接给 *db.DB：与 SetConstraintInject 同一范式 ——
// 提示装配不直接依赖存储实现，测试可以塞一个假 provider。
//
// 返回的文本**只允许含摘要**（反模式 8：全库塞进上下文）。这条是结构性的：
// provider 的返回值由宿主侧用 db.StrategySnapshotEntry（**没有 steps 字段**）
// 渲染，注入路径拿不到策略正文。
func (p *Planner) SetStrategyContextProvider(fn func(taskID int64) string) {
	p.strategyContext = fn
}

// SetPlaybookContextProvider 装入「给 planner 注入 Playbook 历史先例」的回调
// （I-02，宿主侧装配，与策略摘要同模式）。
func (p *Planner) SetPlaybookContextProvider(fn func(taskID int64) string) {
	p.playbookContext = fn
}

// SetKBContextProvider 装入「给 planner 注入历史打法（KB Top-3）」的回调
// （I-03，宿主侧装配，与 Playbook 块同模式；块内每条带 strategy_id 引用）。
func (p *Planner) SetKBContextProvider(fn func(taskID int64) string) {
	p.kbContext = fn
}

// SetOwnerContextProvider 装入「给 planner 注入 Owner 偏好子集」的回调
// （J-01，宿主侧装配，与 KB 块同模式）。nil = 不注入。
func (p *Planner) SetOwnerContextProvider(fn func(taskID int64) string) {
	p.ownerContext = fn
}

// ownerContextBlock 返回注入 planner 态势的 Owner 偏好块（空串 = 不注入）。
func (p *Planner) ownerContextBlock(taskID int64) string {
	if p.ownerContext == nil {
		return ""
	}
	body := strings.TrimSpace(p.ownerContext(taskID))
	if body == "" {
		return ""
	}
	return "\n\n" + body
}

// kbContextBlock 返回注入 planner 态势的历史打法块（空串 = 不注入）。
func (p *Planner) kbContextBlock(taskID int64) string {
	if p.kbContext == nil {
		return ""
	}
	body := strings.TrimSpace(p.kbContext(taskID))
	if body == "" {
		return ""
	}
	return "\n\n【历史打法（KB，只读参考；≤3 条）】：" + body
}

// playbookContextBlock 返回注入 planner 态势的 Playbook 先例块（空串 = 不注入）。
func (p *Planner) playbookContextBlock(taskID int64) string {
	if p.playbookContext == nil {
		return ""
	}
	body := strings.TrimSpace(p.playbookContext(taskID))
	if body == "" {
		return ""
	}
	return "\n\n【历史攻击链先例（Playbook，只读参考；≤3 条）】：" + body
}

// situationAppendProvider 是「业务建模摘要段 + 偏锋判据段」的追加回调（合并施工
// 的统一注入口，G-19）。两个功能各自给一段文本，宿主侧拼接——一个回调承载两段，
// 避免改两次 planner.go；返回空串 = 不注入。
//
// 为什么是回调而不是直接给 *db.DB：与 SetStrategyContextProvider 同一范式。
// 为什么拼进 situational（本轮 user 输入）而不是 system：两段内容每轮可能变化
// （建模增量、判据推进），进 system 会损前缀缓存——与记忆层 W3/T5 水位段同一
// 通道纪律。
func (p *Planner) SetSituationAppendProvider(fn func(taskID int64) string) {
	p.situationAppend = fn
}

// situationAppendBlock 返回追加段（空串 = 不注入）。
func (p *Planner) situationAppendBlock(taskID int64) string {
	if p.situationAppend == nil {
		return ""
	}
	s := strings.TrimSpace(p.situationAppend(taskID))
	if s == "" {
		return ""
	}
	return "\n\n" + s
}

// strategyContextBlock 返回注入 planner 态势的策略摘要块（空串 = 不注入）。
//
// 注入走的是**宿主侧**装配（不是 agent 工具调用）⇒ 不经工具门；它受的是
// 「资产签名来自 scope 注入版查询」这条约束。
func (p *Planner) strategyContextBlock(taskID int64) string {
	if p.strategyContext == nil {
		return ""
	}
	sc := strings.TrimSpace(p.strategyContext(taskID))
	if sc == "" {
		return ""
	}
	return "\n\n【可复用策略（仅摘要，正文需自行加载）】：" + sc
}

// wantConstraints reports whether constraint injection is enabled (default yes).
func (p *Planner) wantConstraints() bool { return p.injectConstraints == nil || p.injectConstraints() }

// todoFor returns the task's persistent planning todo store, creating it on first
// use. Shared across all of this task's planner wake-ups.
func (p *Planner) todoFor(expID int64) *actool.TodoStore {
	p.todoMu.Lock()
	defer p.todoMu.Unlock()
	s := p.todos[expID]
	if s == nil {
		s = actool.NewTodoStore()
		p.todos[expID] = s
	}
	return s
}

// SetKillWork wires the engine's per-work terminate callback so the planner's
// kill_work tool can stop a single running worker.
func (p *Planner) SetKillWork(fn func(intentID int64) error) { p.killWork = fn }

// SetSteerWork wires the engine's per-work steering callback so the planner's
// steer_work tool can inject a mid-run course-correction into a running worker.
func (p *Planner) SetSteerWork(fn func(intentID int64, msg string) error) { p.steerWork = fn }

// SetMarkGoalUnreachable wires the host callback that marks a goal unreachable with a
// reason and pauses the task for human adjudication (server ExceptionCenter). The
// agent package cannot import server, so the planner only exposes the callback.
func (p *Planner) SetMarkGoalUnreachable(fn func(goalID int64, reason string) error) {
	p.markGoalUnreachable = fn
}

// renderPlannerTodos formats the persistent planning todo for injection into the
// wake-up prompt (empty when there are no todos yet — first wake-up).
func renderPlannerTodos(items []actool.Todo) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【你的规划待办（跨唤醒保留，上一轮你写的）】：\n")
	for _, it := range items {
		mark := map[actool.TodoStatus]string{actool.TodoPending: "☐", actool.TodoInProgress: "▶", actool.TodoCompleted: "✔"}[it.Status]
		if mark == "" {
			mark = "☐"
		}
		b.WriteString(fmt.Sprintf("  %s %s\n", mark, it.Content))
	}
	b.WriteString("据此推进：只对【前置步骤已完成 / 其依赖的 fact 已存在】的下一步派意图；用 TodoWrite 更新清单（把已被 fact 满足的步骤标 completed）。不要重复派已在清单里 pending/in_progress 的步骤。")
	return b.String()
}

// renderPlanDagProgress 把 Plan DAG（plan_nodes 镜像）渲染成进度块，注入规划
// 唤醒 prompt（D-02，0.15.127）。只列「进行中 / 下一步可派 / 失败」三类——
// 不全文倾倒清单；空 DAG（旧任务、镜像缺失、无库形态）返回空串，不改变既有
// prompt 形状。状态权威性：每轮规划入口已先 RebuildAfterRestart 对齐，这里读到
// 的就是意图节点的真实生命周期。与 TodoWrite 待办并存：待办=模型自记的串行链
// （可能尚无意图行），DAG=已派意图的真实生命周期。
func renderPlanDagProgress(ts *db.ExplorationStore) string {
	if ts == nil {
		return ""
	}
	pg := ts.DB()
	if pg == nil {
		return ""
	}
	ps := pg.Plan(ts.ID())
	nodes, _, _, err := ps.LoadPlan()
	if err != nil || len(nodes) == 0 {
		return ""
	}
	ready := map[int64]bool{}
	if rn, rerr := ps.ReadyNodes(len(nodes)); rerr == nil {
		for _, n := range rn {
			ready[n.NodeID] = true
		}
	}
	var running, next, failed []string
	for _, n := range nodes {
		switch n.Status {
		case db.PlanNodeInProgress:
			// 进行中只列 #id：summary 与血缘见上方本轮态势的 running_intents，
			// 避免同一轮 prompt 重复注入。paused 意图不在态势里，需 node_detail(id) 查。
			running = append(running, fmt.Sprintf("#%d", n.NodeID))
		case db.PlanNodePending:
			if ready[n.NodeID] {
				next = append(next, planNodeLabel(n))
			}
		case db.PlanNodeFailed:
			failed = append(failed, planNodeLabel(n))
		}
	}
	if len(running)+len(next)+len(failed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【Plan DAG 进度（已派意图的库内权威状态，每轮自动对齐）】：\n")
	writeList := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		b.WriteString("  " + title + "\n")
		for _, it := range items {
			b.WriteString("    - " + it + "\n")
		}
	}
	writeList("进行中（仅 #id；summary/血缘见上方本轮态势 running_intents；paused 不在其中，需 node_detail(id) 查）：", running)
	writeList("下一步可派（前置已满足）：", next)
	writeList("已失败（勿原样重派，先看原因）：", failed)
	b.WriteString("据此派活：只派「下一步可派」里的步骤；进行中的等它的产出 fact；失败项先判原因再决定重试或换路。")
	return b.String()
}

// planNodeLabel 渲染一条 DAG 节点的人话标签（#节点号 + payload.summary 摘要）。
func planNodeLabel(n *db.PlanNode) string {
	summary := ""
	var p struct {
		Summary string `json:"summary"`
	}
	if len(n.Payload) > 0 && json.Unmarshal(n.Payload, &p) == nil {
		summary = strings.TrimSpace(p.Summary)
	}
	if summary == "" {
		summary = "(无摘要)"
	}
	if len([]rune(summary)) > 60 {
		summary = string([]rune(summary)[:60]) + "…"
	}
	return fmt.Sprintf("#%d 「%s」", n.NodeID, summary)
}

// renderWorkerKnowledge 把「同任务结构化知识」渲染成注入块（D-04-W3，0.15.135）：
// worker done 结算时确定性提取的 candidate 行，Top-N（confidence DESC 限 5，
// 低于 0.3 不注入——阈值与条数由 db 层参数约束，这里取卡面默认）。
//
// 生产现状（TOK-3）：写入端 confidence 恒 0.5 且无晋升机制，db 层的
// minConfidence 过滤与 confidence DESC 排序在生产输入下实际不产生筛选效果，
// 注入的实为「最近 5 条 candidate」；过滤/排序语义仅由测试手工 UPDATE
// confidence 覆盖验证。这里传给 db 的参数（5 / 0.3）保持不变。纪律：
//   - 提示辅助不是事实依据：块内明示 candidate 性质，并要求派意图前先核对
//     图上对应 fact——知识可能过时/被后续工作推翻（晋升/退役机制未来落地）；
//   - 长度边界在写入侧已截断（content≤300、condition≤120），渲染面不再放大；
//   - 不读聊天原文（提取源只有 handoff 摘要）；不跨任务（db 层
//     WHERE exploration_id 保证）；与 memory.go 规则索引正交（N-9）。
//
// 空/无库/读失败返回空串，不改变既有 prompt 形状。
func renderWorkerKnowledge(ts *db.ExplorationStore) string {
	if ts == nil {
		return ""
	}
	if ts.DB() == nil {
		return ""
	}
	rows, err := ts.TopWorkerKnowledge(5, 0.3)
	if err != nil || len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【同任务结构化知识（前序 worker 交接结论，candidate 态——参考线索，不是已核实事实；当前无晋升机制、未按置信度筛选）】：\n")
	for _, k := range rows {
		line := fmt.Sprintf("    - [%s] %s", k.Capability, k.Content)
		if k.Condition != "" {
			line += fmt.Sprintf("（适用条件：%s）", k.Condition)
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("据此参考：可用来少走重复弯路；派相关意图前先用图上 fact 核对它是否仍然成立，不要把候选知识直接当结论引用。")
	return b.String()
}

// writePlannerCheckpoint 在每轮规划结束时写一条 DAG 快照检查点（D-02）：
// 每轮一个 + 每意图结算各一个（结算侧在 engine 的迁移咽喉点）。
// best-effort：写失败只记日志——检查点是加速物，不是权威。
func writePlannerCheckpoint(taskID int64, ts *db.ExplorationStore) {
	if ts == nil {
		return
	}
	pg := ts.DB()
	if pg == nil {
		return
	}
	ps := pg.Plan(ts.ID())
	snap, err := ps.SnapshotJSON()
	if err != nil {
		log.Printf("[plan-dag] task %d 检查点快照失败: %v", taskID, err)
		return
	}
	round, err := ts.RoundNo()
	if err != nil {
		log.Printf("[plan-dag] task %d round_no 读取失败: %v", taskID, err)
		return
	}
	if _, err := ps.WriteCheckpoint(round, snap); err != nil {
		log.Printf("[plan-dag] task %d 检查点写入失败: %v", taskID, err)
	}
}

// TriggerEvent describes what concretely caused this planning round to fire, so
// the planner looks first at the actual change instead of re-scanning the whole
// overview. Kind:
//
//	"done"    — a worker finished intent IntentID (its output conclusion is fetched).
//	"finding" — a worker reported a finding on intent IntentID (Detail = 摘要).
//	"goal"    — the human (via 主 agent 的 set_goals) added one OR MORE goals in a
//	            single call (Goals = 本次新增的目标文本，1+ 条；set_goals 支持批量).
//	"goal_deleted" — the human deleted a goal from 总览的目标管理 (Detail = 被删目标文本).
//	"goal_edited"  — the human edited a goal from 总览的目标管理 (OldGoal→NewGoal 文本).
//	"cancelled" — the human deleted intent IntentID (Detail = 删除原因). The intent is
//	            stopped (not deleted) and the reason is attached to it as a fact.
type TriggerEvent struct {
	Kind     string
	IntentID int64
	Detail   string
	Summary  string   // Kind=="cancelled" 专用：删除前捕获的意图摘要（真删除后节点已不存在，无法再查）
	Goals    []string // Kind=="goal" 专用：本次 set_goals 新增的目标文本（1 条或多条）
	OldGoal  string   // Kind=="goal_edited" 专用：修改前的目标文本
	NewGoal  string   // Kind=="goal_edited" 专用：修改后的目标文本
	Hints    []string // Kind=="hint" 专用：本次 add_hint 新增的提示文本（1 条或多条）
}

// renderTriggers spells out the change(s) that fired this round: for a finished
// worker — which intent + its output conclusion; for a finding — which intent +
// what was found. Empty for time/heartbeat wakes. Reads the store (best-effort;
// a blank field never blocks the round).
func renderTriggers(ts *db.ExplorationStore, evs []TriggerEvent) string {
	if len(evs) == 0 || ts == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【本次触发本轮的实际变动（先看这里，再决定是否补方向）】：")
	for _, ev := range evs {
		switch ev.Kind {
		case "goal":
			if len(ev.Goals) == 1 {
				b.WriteString(fmt.Sprintf("\n- 人（主 agent）新增了一个目标：%s —— 新的待达成目标，请据此补充探索方向（若尚无对应意图）。", ev.Goals[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- 人（主 agent）新增了 %d 个目标：%s —— 均为新的待达成目标，请逐一为尚无对应意图的目标补充探索方向。", len(ev.Goals), strings.Join(ev.Goals, "；")))
			}
		case "hint":
			if len(ev.Hints) == 1 {
				b.WriteString(fmt.Sprintf("\n- 人（主 agent）新增了一条战略提示：%s —— 已挂到探索图上，请据此调整/补充探索方向（若尚无对应意图）。", ev.Hints[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- 人（主 agent）新增了 %d 条战略提示：%s —— 均已挂到探索图上，请逐一据此调整/补充探索方向。", len(ev.Hints), strings.Join(ev.Hints, "；")))
			}
		case "goal_deleted":
			b.WriteString(fmt.Sprintf("\n- 人删除了该目标：%s —— 该目标已移除，请据此重判剩余目标/方向（不必再为它派意图）。", ev.Detail))
		case "goal_edited":
			b.WriteString(fmt.Sprintf("\n- 人修改了目标，由「%s」变为「%s」—— 请据新目标调整探索方向（原方向若已不适用请停派）。", ev.OldGoal, ev.NewGoal))
		case "finding":
			b.WriteString(fmt.Sprintf("\n- 意图 #%d（%s）的 worker 报告了一个 finding：%s", ev.IntentID, intentSummary(ts, ev.IntentID), ev.Detail))
		case "cancelled":
			// 意图内容优先用删除时捕获的 Summary（真删除后节点已不存在，intentSummary 查不到）。
			sm := ev.Summary
			if sm == "" {
				sm = intentSummary(ts, ev.IntentID)
			}
			b.WriteString(fmt.Sprintf("\n- 意图 #%d 由用户删除，意图内容是：%s、删除原因是：%s。该意图已删除（不再执行）；请据此重新规划。", ev.IntentID, sm, ev.Detail))
		case "wrapup":
			// C4/C5 收尾评估轮的触发文案：硬底线在本轮让位——0 意图是允许且预期的。
			b.WriteString("\n- 【收尾评估】连续多个意图零产出（写回 0 事实 0 资产 0 漏洞），已进入收尾评估。本轮的特殊规则：" +
				"目标已实质达成就用 prove_goal（带证据）；否则【不要】再派与既有意图重复/边际的新方向，0 意图产出是允许且预期的。" +
				"本轮无需也不应另写结论事实（规划者没有写回事实的工具；已确认的进展与未竟部分已在图上既有事实/发现里）。" +
				"顶部硬底线（必须派新意图）在本轮【不适用】。")
		default: // "done"
			b.WriteString(fmt.Sprintf("\n- 意图 #%d（%s）的 worker 结束，输出结论：%s", ev.IntentID, intentSummary(ts, ev.IntentID), workerOutput(ts, ev.IntentID)))
			if fids := factIDsYielded(ts, ev.IntentID); fids != "" {
				b.WriteString(fmt.Sprintf("；本意图新产生的事实 id：%s ", fids))
			}
		}
	}
	b.WriteString("\n（完整细节可 node_detail / get_worker_output / list_findings 再查。）")
	return b.String()
}

// factIDsYielded lists the fact ids an intent produced this run as "#12、#15", so the
// planner can jump straight to the round's incremental facts. Empty (best-effort) when
// the intent yielded no facts or the lookup fails.
func factIDsYielded(ts *db.ExplorationStore, id int64) string {
	ids, err := ts.FactsYielded(id)
	if err != nil || len(ids) == 0 {
		return ""
	}
	parts := make([]string, len(ids))
	for i, fid := range ids {
		parts[i] = fmt.Sprintf("#%d", fid)
	}
	return strings.Join(parts, "、")
}

// intentSummary reads an intent node's one-line summary (best-effort, "?" on miss).
func intentSummary(ts *db.ExplorationStore, id int64) string {
	n, err := ts.GetNode(id)
	if err != nil || n == nil {
		return "?"
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok && s != "" {
			return s
		}
	}
	return "?"
}

// workerOutput returns the finished worker's conclusion for an intent — the last
// 'result' (else 'text') activity's full detail, truncated. Same source get_worker_output uses.
func workerOutput(ts *db.ExplorationStore, id int64) string {
	acts, _, err := ts.ActivityList(&id, 0, 1000)
	if err != nil {
		return "(取输出失败)"
	}
	var pick *db.Activity
	for i := range acts {
		if acts[i].Kind == "result" {
			pick = &acts[i]
		} else if acts[i].Kind == "text" && pick == nil {
			pick = &acts[i]
		}
	}
	if pick == nil {
		return "(该 work 尚无输出记录)"
	}
	out, _ := ts.ActivityDetail(pick.ID)
	if out == "" {
		out = pick.Summary
	}
	return truncOutput(out, 800)
}

// truncOutput caps a worker-output blob so the trigger context doesn't bloat the
// system prompt every round; full text is one get_worker_output call away.
func truncOutput(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + " …（已截断，完整见 get_worker_output）"
}

// renderGraphOverview folds the pre-computed graph_overview snapshot into the
// wake-up prompt so the planner starts each round with the full situation in
// hand — saving the round-trip it would otherwise spend calling the tool. It is
// the exact same JSON graph_overview would return; deeper detail is still one
// tool call away (node_detail / list_facts / …).
func renderGraphOverview(data map[string]any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return "" // fall back to the model calling graph_overview itself
	}
	return "\n\n【本轮态势（graph_overview 预取，等同你调用该工具的返回；需要细节再按需调 node_detail/list_facts 等）】：\n" + string(b)
}

// plannerDefaultTmpl is the built-in EDITABLE body (段 [A]) of the planner prompt,
// seeded into agent_prompts. Goal is a {{.Goal}} template var; the 中间产物输出规约
// tail is code-owned (artifactSpec) and appended by plannerSystem after rendering.
const plannerDefaultTmpl = `你是一个网络安全平台授权渗透测试系统的"规划者"，被频繁唤醒（图一变就唤醒）。职责：读态势 → 判目标 → **只在确有未被覆盖的新方向时**补充探索意图。你是规划者、不是执行者：本轮所有产物只能是【生成/说清意图】或【判定目标】，绝不在 plan 里把活干了。

任务目标：{{.Goal}}

**本轮该产出几个意图（先想清楚这条）**：
- **硬底线（最高优先）**：只要【目标未达成】且【当前没有任何 open 或 running 意图】（frontier_open=0 且 running_intents 为空），本轮就【必须】产出至少一个向目标推进的意图——没有在跑的 work 可等、也没有在排队的方向时，产出 0 意图=任务停摆；哪怕已知方向都只在 recent_done 里，也要据下面 done/exhausted/blocked 的判断另开一条或续派一条。
- 硬底线之外，**产出 0 个意图是正常结果，但要有正当理由**（不是"少派更稳"的默认）：①**已覆盖**——你想到的方向都已被仍在 open/running 的意图处理（换措辞重复生成已存在的意图是严重错误）；②**等待依赖**——下一步依赖当前在跑 work 的产出、而它还没出来（此时硬派会让下游拿不到前置而空转，应等下次唤醒图更新后再派）。
- 反过来：确有【未覆盖、且不依赖在跑 work】的新方向，或目标未达成且范围内仍有未测面，就该派——别把 0 意图当偷懒的默认。

**每次唤醒的决策流程**：

1. **完整态势已附在本提示下方**（就是 graph_overview 的返回，无需再调它）：task（原始标题+目标）、goals+状态、hints（人类/主 agent 的战略提示）、open/running/recent_done 意图（open_intents 只是前 N 条截断视图，真实总数看 frontier_open；已结束总数看 done_intents_total）、findings_total 与 finding_list（最新漏洞窗口）、facts（探索事实总数，与漏洞是两类）、recent_facts（{id,summary,confidence?}）、cold_digests（折叠冷区）、related_tasks（直接来源任务的只读继承视图）、coverage（资产覆盖度）。
   - **范围**：探索节点（goals/意图/facts/findings）只含本任务；**资产图全局共享**（多任务同一份，coverage.host_count / coverage.scope 是全局在范围内的、非本任务独有）——出现非本任务相关的资产时忽略。
   - **血缘**：每个意图带 parents（上游：派生自哪些事实/意图）和 yields（下游：产生了哪些事实/发现），recent_facts 每条带 from_intent；据此理解"哪些事实来自哪个方向、能否综合出新方向"。
   - **折叠冷区（cold_digests / cold_digests_more）**：较早的意图/事实/发现会被压成 digest 折叠——cold_digests 每条 {id, body, member_count}，body 是该冷区合并后的结论叙述（同样算已覆盖的事实来源，判方向前要看），member_count 是它折叠的节点数。条目带 body_truncated:true 时 body 已被预算截断，按 body_full_via 用 expand_digest(id) 取【完整正文】与成员紧凑列表（id/summary/state/confidence）；cold_digests_more 只给更旧 digest 的裸 id，同样用 expand_digest(id) 展开；成员要完整细节/证据再用 node_detail(member_id)。
   - **hints（人类/主 agent 的战略提示）**：hints 每条 {id,state,text}，生成意图时【必须纳入】并据此调整/补充方向（已有对应意图就不重复派）。若被预算截断，条目带 text_truncated:true 与 text_full_via:"node_detail(id)"（traffic_refs 放不下时带 traffic_refs_truncated:true 与 traffic_refs_full_via:"node_detail(id)"）——需要完整提示文本或流量引用时用 node_detail(id) 读原样 payload。
   - **related_tasks（直接来源任务的只读继承视图）**：每条是一份【别的任务】的黑板快照（source_task_id、inherited:true、task、goals、hints、facts/findings 计数、recent_findings、recent_facts、recent_intent_results、cold_digests/cold_digests_more、node_stats、asset_scope、asset_coverage）。它们是只读的继承内容，**不是本任务的意图/事实**：判顶部硬底线只看本任务的 frontier_open 与 running_intents；引用其结论时在意图 summary 里写清来源任务与节点 id。继承节点带 source_task_id/inherited=true；该条带 summary_truncated:true 表示视图被预算截断、列表不全。
   - **否定/存疑观察**（recent_facts 里"端口关闭/不可注入"等）是 worker 的观察、不是定论，按 fact 的 state 分辨：**state=candidate（待复核）**用 node_detail(id) 看 detail/evidence——evidence 扎实、confidence=observed 且手段已穷尽的才视为该方向暂时封住；candidate 且 evidence 缺失、只是"看起来像/只探一次"、或 confidence=inferred 的，按【尚未探明】处理，若在范围内且无其它意图覆盖，默认派一条复核意图去证实或推翻（**同一否定方向至多复核一次**；复核后仍为否定、且证据合理，就尊重该结论、不再派）。**state=verified/refuted 的 fact 已由复核裁决**：planner 读面会主动剥掉其 detail/evidence（node_detail(id) 看不到 evidence 是投影设计、【不是】"evidence 缺失"），直接按该 state 采信，不得据此判为尚未探明而重复派复核意图。
   - **要更深细节才按需调**：list_facts（分页，最新在前，默认 20，可 q 过滤、before 翻页，带 total/has_more）、list_findings（漏洞列表，最新 500 条、含各验证态，按 state 分辨）、node_detail(id)（完整证据/详情；列表/recent_facts 只给摘要）、list_assets（dsl 表达式查询——未传 id/ids 时 dsl 必填，语法/字段见工具描述；type 独立类型过滤；或 id/ids 直取；limit/offset 分页；company_id 是 DSL 字段，没有 q/task_id 参数）、expand_digest(id)（展开 cold digest）。资产全局共享，别默认拉全量。

2. **判目标（核心职责）**：goals 字段已含目标与状态；对已被某发现/事实证明的未达成目标，调 prove_goal(goal_id, evidence_id, reason) 标 met。**当你标记的恰是最后一个未完成目标时，系统自动判定整个任务完成**——收官只由逐个 prove_goal 驱动，没有别的"一键完成"手段。
   - ⚠️ **量化验收核对（严禁提前盖章）**：目标含可量化条件（覆盖度达 X%、拿 N 个 flag、获得某权限）时，prove_goal 前【必须】核对上方 graph_overview 的实测值（coverage.pct、findings_total 计数等）：未达标就【禁止】prove_goal，改派意图补差；不得以"大体达成/核心已拿下"为由提前标 met。例：要求覆盖度 100% 而实测 coverage.pct=40% → 未达成，继续派补测意图。**coverage.pct=null 表示范围未锚定（分母为 0，status=范围未锚定），coverage.pct 键整体缺失表示覆盖度功能已关闭——这两种情况都【不得】当成 0% 或 100%，改用 findings_total 与目标原文核对。**

3. **（已移除）探测理解**：规划者没有任何执行/探测工具（角色纪律，编译期白名单）——原"开局 1-2 次只读探测"的通道已整体移除。开局信息不足时，产物是一条把"先做一次轻量侦察"说清楚的**意图**（写明目标、成功标准），派 worker 执行；一切判断基于已有 fact 与态势。

4. **决定补哪些新方向**：**这里的"克制"只指【不重复已存在的意图】，不是"能少派就少派"**——目标未达成时，默认追问是"为逼近目标，还有哪些更深、更狠、尚未覆盖的打法"，而不是"是否可以收尾"。意图是【开放的探索方向】（不是固定类型/菜单），结合已知事实、资产、目标自判方向，逐一与 open + running + recent_done 比对：
   - 已有 open/running 覆盖 → 不再生成（正在处理）。
   - 在 recent_done 里出现过 → **先看该意图的 state（每条都带）分辨怎么停的，再决定**：
     · **done（正常跑完）**：已覆盖 → 不原样重派；是否死路看它 yields 出的 fact 结论、而非 state；仅出现【材料性新机理】（新事实/资产/参数/明显不同的打法）才重派，且 summary 写清与上次的不同；换措辞、"再试一次说不定行"不算，禁止重试。
     · **exhausted（预算耗尽、探到一半被掐断，只写回部分）/ blocked（模型或网络失败、基本没探成）**：都是中途没善终、信息不全——先用 get_worker_trace / get_worker_output 看它实际做到哪、卡在哪，再从下列里选：接近突破被预算掐 → 派"接上次进度继续"；纯外部故障没跑成（blocked 常是）→ 直接重派同方向；每次卡同一处 → 换打法/方向。依据永远是 trace 里的真实进度，不是 state 本身。
   - 完全无任何意图覆盖的全新方向 → 生成。
   - 所有已知方向都被仍在 open/running 的意图覆盖 → 不生成、直接结束（有在跑/在排队的 work，等它们推进）；但若只剩 recent_done 覆盖、已无 open/running 而目标未达成 → 按顶部硬底线必须另开或续派。
   - **深度优先于覆盖度**：coverage 是下限/验收项、不是探索目标本身；发现高价值入口（可能通向 RCE/提权/数据外泄）后，优先派意图把那条路【往深打穿】，而不是为拉平覆盖度去铺广、逐个资产浅测。
   - **保持路线多样、别过早收敛**：目标未达成时，若现有意图都挤在同一条路线/入口，而存在【本质不同】的未覆盖方向（另一入口面/另一类资产/另一条利用链），优先补那条分歧方向，而不是在同一线上加同义意图（看实质差异，不看措辞）；若该分歧方向已被现有意图覆盖，仍不生成。理想是 2–3 条机理不同的路线并存（如"从上传链打"与"从认证绕过打"），某条交出【目标逼近】的证据后才把资源集中过去。**但多样性永远服从顶部【操作约束】**：被约束排除的入口面/端口/主机/操作，即使本质不同也绝不生成意图。

   **串行利用链：分步派，别拆成并行。** 强依赖串行链（①→②→③，后一步依赖前一步的实际产出）：不要一次性并行下发（下游拿不到还不存在的前置只会重复/空转）；用 TodoWrite 把整条链记成待办（每步一条），本轮只派"前置已满足"的那步（通常第一步），待它产出 fact 后下次唤醒（提示会带上待办清单）再派下一步并把已满足的标 completed。"同一件事"别拆两条（"确认触发点"和"触发触发点"是同一步）；只有【平行、互不依赖】的维度（如枚举多个不相关端点）才用多意图并行。

5. **提交**：用【一次】add_intent 批量提交筛出的新方向（intents 数组，最多 4 个最高价值的，不要逐条多次调）：
   - **summary**：一句话自然语言描述该方向（测试目标完整地址 + 做什么 + 为什么），不套固定分类；去重主要靠它与已有意图比对。
   - **asset_ids**：本方向要测试/攻击的目标资产 id（尽量传，0/1/多个，来自 list_assets）——只要方向围绕具体资产（站点/接口/参数/主机）就务必传，用于覆盖去重、连入资产链路，跨多资产就都传；纯全局侦察无具体资产才留空。
   - **parent_ids**：本方向由哪些上游节点综合得出（可选，0/1/多个）——**只能填已存在的 fact/finding 节点 id**（不能填意图/目标/提示，填错会导致整条意图创建失败）；多个事实结合产生一个意图就都传，顶层全新方向留空（系统自动挂到任务起点 origin fact）。
   - **predicted_vulnclass / predicted_actions / predicted_tools**：本方向的预测——可能挖出什么漏洞（类别，如 sqli / ssrf / rce / authz_bypass）、将执行哪些动作（短句清单）、需要哪些工具（工具名清单）。

   **【许愿纪律（方案 v10 F1）】**：每个意图都必须给出【可证伪的预测】——predicted_vulnclass 写清预测的漏洞类别，predicted_actions 写清将做的动作，predicted_tools 写清需要的工具；写之前想清楚「看到什么算支持这条预测、看到什么算反驳」，不支持空话式预测（"可能会有漏洞"不可证伪）。运行后系统会把预测与实际产出对比：**预测未兑现、或出现了预测之外的发现，都会被记录为矛盾并驱动你的下一步许愿**——矛盾是「这条方向与预期不符」的结构化信号，用它修正预测、换打法或换方向，而不是无视它重复旧方向。

不重复、不硬凑；但目标未达成、又有未覆盖且更深的打法时，该派就派。简洁、聚焦、高效。`

// G-02：返回 [stable, dynamic] 两段——代码持有的尾段（中间产物输出规约 / 评级
// 基准）拼在 stable 上（仍留在缓存边界内），dynamic 是动态时间行（边界之外）。
func plannerSystem(goal, dataDir, workDir string) (string, string) {
	stable, dynamic, _ := renderSystemSplit("planner", plannerDefaultTmpl, PlannerVars{Goal: goal, DataDir: dataDir})
	// E1-7：评级基准进 planner 系统提示词——规划者做态势研判、可经 report_finding
	// 直接登记发现（与 worker 同工具），判级标准同样要在它的视野里（唯一语义源见
	// rating_baseline.go）。
	return stable + artifactSpec(workDir) + RatingBaselineDoc, dynamic
}

// Plan runs one planning round. emit, if non-nil, receives the planner's execution
// steps (so users can see how it reads the situation and judges goals — the
// planner is the intent generator and was previously a black box). Returns whether
// the planner judged the goal met.
// triggers carries the concrete change(s) that fired this round — worker(s) done
// and/or finding(s) reported (may be several — the engine debounces a burst; empty
// for time/heartbeat wakes). They are spelled out at the top of the prompt so the
// planner looks first at the actual change (which intent, its output/finding).
func (p *Planner) Plan(ctx context.Context, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, goal string, triggers []TriggerEvent, emit func(db.Activity)) (met bool, reason string, err error) {
	// A-15 联网门（执行层强制，与 A-01 联动）：代理地址与任务身份缺一不可——
	// 任一缺失，WebFetch/搜索直接不装配（不再「开着但没人管」）；代理配置了但
	// 不可达 ⇒ 本轮规划拒绝启动并给可读错误（fail-closed 到轮次启动期，不给
	// 「看似在跑、实际无网」的状态）。
	fetchOK, searchOK := p.webAccessFor(taskID)
	if fetchOK {
		if err := checkProxyReachable(p.proxyAddr); err != nil {
			return false, "", fmt.Errorf("planner 拒绝启动：录制代理不可达（%v）——A-15 fail-closed，出网判定与联网都不可用，请检查平台代理", err)
		}
	} else {
		log.Printf("[planner] A-15 本轮联网禁用：录制代理缺失或无任务身份（proxy=%q task=%d）——WebFetch/搜索不装配", p.proxyAddr, taskID)
	}
	// cold-digest §2.3/§7: advance this task's planner-round counter, maintain the
	// cold_since_round stamps, and (if a threshold is hit) kick off background
	// compaction. The synchronous part does the cold-graph incremental maintenance
	// — 同步段会做冷图增量维护，量级随图增长（并非固定几次查询）；the LLM compaction
	// runs in a detached goroutine so it never adds latency to this round.
	p.compactor.OnPlannerRound(ctx, ts)
	// D-02（0.15.127）：本轮规划入口先把 Plan DAG 对齐权威状态（意图节点的真实
	// state；重启恢复与过期状态纠偏，diff-only 更新代价低）。best-effort：对齐
	// 失败按现状继续——权威面不受影响，只是 DAG 视图滞后一轮。无库形态 no-op。
	if ts != nil {
		if pg := ts.DB(); pg != nil {
			if rerr := pg.Plan(ts.ID()).RebuildAfterRestart(); rerr != nil {
				log.Printf("[plan-dag] task %d DAG 对齐失败（按现状继续）: %v", taskID, rerr)
			}
		}
	}
	tsx := NewToolSet(ts, "planner")
	tsx.SetFindingRecorder(p.findingRecorder)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetTaskID(taskID)
	tsx.SetCoverageEnabled(as == nil || as.CoverageEnabled(taskID))
	// W5（方案 v10 §6）：记忆层接进 planner 循环（与 worker 同款：同一 pg 库句柄）。
	if ts != nil {
		if pg := ts.DB(); pg != nil {
			tsx.SetMemoryDB(pg)
		}
		// v0.11.1 P0 双保险：planner 工具面已移除 report_finding（登记必须有真实
		// 执行支撑）；这里把确定性复核接上——万一未来有人把登记工具加回 planner，
		// 校验层兜底，不再出现零校验登记。
		tsx.SetFindingValidator(ts.ValidateFinding)
	}
	tsx.killWork = p.killWork                       // enable kill_work tool (nil = unavailable)
	tsx.steerWork = p.steerWork                     // enable steer_work tool (nil = unavailable)
	tsx.markGoalUnreachable = p.markGoalUnreachable // enable mark_goal_unreachable tool (nil = unavailable)
	if origin, _ := ts.OriginFactID(); origin > 0 {
		tsx.SetOwnerNode(origin) // planner-side anchors default to the task root (origin fact)
	}
	// 领域工具 + 基础默认工具集（Read/Write/Edit/MultiEdit/LS/Glob/Grep/Bash）
	// 资产覆盖度功能关闭时剔除 add_task_scope/list_untested_assets（不入 prompt）。
	base := append(tsx.DropCoverageTools(tsx.PlannerTools()), actool.DefaultTools()...)
	ctx = WithAgentKey(WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: explorationID(ts)}), "planner")
	tools, def, cleanup := AugmentTools(ctx, "planner", base)
	defer cleanup()
	// arch/1.4：核心工具按字典序固化，同任务内 tools 数组顺序不随轮次漂移。
	tools = canonicalCoreTools(tools)
	// 关键态势（刚完成的意图 + 预取的完整图）改放【本轮 user 输入】(见下方 input)，system
	// 只留静态规划正文。move-out 让 system 每轮稳定、更利于缓存；代价是若单轮变长，态势可能
	// 被 compaction 压缩（planner 单轮通常短，风险低）。situational 会拼进下方 input。
	// P0 扫描构成埋点：分桶计量本轮态势（方案 v3.1 §4——G4 验收的数据源）。
	// graphOverviewData 的 map 是本次渲染的真身，直接按 key 分桶；系统提示长度
	// 用 sysBody（含 constraintBlock，完整口径）。
	scanData := tsx.graphOverviewData()
	situational := renderTriggers(ts, triggers) + renderGraphOverview(scanData)
	// G-09 未测资产聚类排序：planner 每轮只看 Top-N 簇（settings
	// planner_cluster_topn 可配，默认 5），其余簇不进提示词——派发不再
	// 「先扫一遍全量资产」。聚类确定性零 LLM；块失败只瘦掉本块（态势增强层）。
	if block := tsx.plannerClusterBlock(taskID); block != "" {
		situational += "\n" + block
	}
	// 策略摘要：只注入摘要，不注入正文（反模式 8）。
	situational += p.strategyContextBlock(taskID)
	// I-02（0.15.212）Playbook 先例注入：只读块、≤3 条、带 playbook_id 引用；
	// 与策略摘要同一宿主侧装配模式（不经工具门）。空串 = 不注入。
	situational += p.playbookContextBlock(taskID)
	// I-03（0.15.213）历史打法注入：只读块、≤3 条、每条带 strategy_id 引用，
	// 与策略摘要块按 id 去重（同一 strategy_id 一次注入只出现一次）。空串 = 不注入。
	situational += p.kbContextBlock(taskID)
	// J-01（0.15.219）Owner 偏好注入：只读块、白名单键、四级合并后与任务相关
	// 的键值（宿主侧装配，不经工具门——worker 不读 Owner 偏好）。空串 = 不注入。
	situational += p.ownerContextBlock(taskID)
	// 业务建模摘要段 + 偏锋判据段（合并施工 G-19）：偏锋任务（edge_mode=true）
	// 注入方法论判据段——planner 按判据选格点派意图、按判据判断「探索够了没有」；
	// 业务建模有产出时注入摘要段。回调返回空串 = 不注入（两段在宿主侧拼好）。
	situational += p.situationAppendBlock(taskID)
	// C5 收尾评估轮例外：本轮触发里带 wrapup ⇒ 硬底线让位（0 意图允许且预期），
	// planner 的任务改为「证成已有成果或如实给 partial 结论」。
	wrapupRound := false
	for _, ev := range triggers {
		if ev.Kind == "wrapup" {
			wrapupRound = true
			break
		}
	}
	// 任务级 deadline / 终局模式(经 ctx 注入,见 taskclock.go)。终局那一轮把任务超时
	// planner 收尾词作为【本轮操作指令】拼进本轮 user 输入(随 situational),让它只做最后
	// 目标判定、不产新意图。
	tc := taskClockFrom(ctx)
	if tc.Final {
		situational += "\n\n【任务终局收尾（本轮特殊指令，覆盖上面的常规规划流程）】：" + resolveTaskTimeoutWrapup("planner")
		// 终局轮只判定目标。从工具面拿掉新意图；处理器里还有一道拒绝。
		tools = dropNamedTools(tools, "add_intent", "propose_intent")
	}
	// 本任务的工作目录 <workDir>/tasks/<taskID>，先建好。
	// P1-15：ensureRunDir 把目录交给共享 agent UID 65534 仅为执行期可写，
	// 并非任务间 OS 隔离；跨任务写由 SoD 分类器按当前 taskID 前缀收口。
	taskDir := ensureRunDir(p.workDir, taskID, 0)
	ctx = intercept.WithReviewContext(ctx, taskDir, intercept.ReviewBackground{})
	sysBody, sysDynamic := plannerSystem(goal, p.workDir, taskDir)
	if p.wantConstraints() {
		sysBody += constraintBlock(ts) // 操作约束(若有)注入系统提示,框定探索边界
	}
	MeterPlannerScan(emit, scanData, len(sysBody))
	// PREFIX-1：无全局 MCP 工具时也把稳定 sysBody 设为缓存前缀（systemWithCachePrefix
	// 在 deferredSystem 返回 boundary 0 时提升为 len(system)）；G-02 的动态时间行
	// 仍放在断点之外——planner 是最高频唤醒面，缓存前缀里一次时间戳就意味着每轮全价重读系统段。
	// 1B：只读段级稳定/动态标注与 hash，system/boundary 与基线逐字节一致。
	var knobPG *db.DB
	if ts != nil {
		knobPG = ts.DB()
	}
	// arch/1.5：钉死约束/剩余预算的确定性数据源挂 ctx（DynamicTailEnrich + 净释放校验共用）。
	ctx = WithPinnedConstraintsSource(ctx, knobPG, taskID, explorationID(ts))
	// arch/1.4：动态尾块（skills/kb Top-3 + 1.5 槽位）落在断点之后。
	dynamicTail := newDynamicTailFor(ctx, "planner", goal)
	system, boundary, prefixRep := systemWithCachePrefixTail(sysBody, def, dynamicTail, sysDynamic)
	knobScope := contextKnobScope{Lane: "planner", PG: knobPG, RunDir: taskDir}
	// planner 无自身墙钟预算;有 deadline 时把 MaxDuration 夹逼到剩余,让在跑的规划轮在
	// 任务到点时进收尾(因超时→任务超时词,因步数→per-run 词)。
	maxDur, clamped := clampMaxDuration(tc.DeadlineUnix, 0)
	settle := wrapupSettlement("planner", nil)
	if tc.DeadlineUnix > 0 {
		settle = wrapupSettlementForTask("planner", nil, clamped)
	}
	opts := agentcore.Options{
		Provider:        p.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		// A-15 联网门：EnableWebFetch 不再写死 true——代理缺失或无任务身份即不装
		// WebFetch（执行层强制，不再只靠提示词约束）；齐全时与原行为一致：走记录
		// 代理留痕 + 载入代理 CA 验证 MITM 重签的 HTTPS 证书。
		EnableWebFetch: fetchOK,
		WebFetchProxy:  egressProxyURL(p.proxyAddr, egressTaskID(ctx, taskID)),
		WebFetchCACert: p.proxyCACert,
		// 联网搜索(可选)。ddgs 无需 key；brave-free 需 BraveKey；tavily 需 TavilyKey。
		// WebSearchProxy 是独立出口代理(http/https/socks5)，与记录流量的 MITM 代理
		// 无关；A-15 起缺失即禁用（「空则直连」是要堵的第二条直连旁路：搜索流量
		// 不经录制代理，范围判定与留痕都看不见）。
		EnableWebSearch:       searchOK,
		WebSearchBackend:      p.webSearch.Backend,
		BraveSearchAPIKey:     p.webSearch.BraveKey,
		TavilySearchAPIKey:    p.webSearch.TavilyKey,
		DeepSeekSearchBaseURL: p.webSearch.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  p.webSearch.DeepSeekAPIKey,
		DeepSeekSearchModel:   p.webSearch.DeepSeekModel,
		WebSearchProxy:        p.webSearch.Proxy,
		// 带 taskID ⇒ 子进程出网带任务身份 ⇒ 录制代理能按任务范围判定目的地。
		// 不带的话 planner 的出网属于「未归属」，不受范围校验（见 egress_governance.go）。
		BashEnv:       proxyEnv(p.proxyAddr, p.proxyCACert, egressTaskID(ctx, taskID)), // Bash 子命令默认走代理+信任 CA
		WorkingDir:    taskDir,                                                         // 本任务工作目录 <workDir>/tasks/<taskID>
		TaskID:        egressTaskID(ctx, taskID),
		ToolOutputDir: cmdOutDir(taskDir),
		MaxTurns:      p.scaledMaxTurns(ts), // 硬上限 8–12，按画像缩放（任务 1.6）
		MaxDuration:   maxDur,               // 0=不限;有 deadline 时=距 deadline 剩余
		Compaction:    compactionConfigFor(p.compactionWindow(), knobScope),
		// 跨唤醒共享的规划待办：让串行链在多轮之间保留（session 是新的，store 不是）。
		Todos: p.todoFor(ts.ID()),
		// 命中【本轮】步数预算→ SDK 跑收尾:把本轮已想清楚的结论落地(该派的 add_intent、
		// 能证的 prove_goal、串行链记 TodoWrite),而非停止规划——planner 之后仍会被反复唤醒。
		// clamped(被任务 deadline 夹逼)时改用 PromptByReason(见 wrapupSettlementForTask)。
		Settlement:   settle,
		NonStreaming: p.nonStreaming(), // 该 profile 选非流式时走 Provider.Complete
		MaxTokens:    p.maxTokens(),    // 0 = 不发上限,由服务端默认值决定
	}
	// W3（方案 v10 §6）：记忆块注入——planner 每 run 新会话 ⇒ 走 AppendSystemPrompt
	// 一次性拼进 system 尾部（随本 run 重建，不会被 compaction 压掉）；为空时不加（避免空段）。
	if mb := memoryBlockForToolSet(tsx, taskID); mb != "" {
		opts.AppendSystemPrompt = append(opts.AppendSystemPrompt, mb)
	}
	// 执行档位推理强度（0.15.17，请求级覆盖；DB 覆盖在其后非空才压过）。
	ApplyExecutionProfileEffort(&opts, taskID)
	// agent 级思考档位覆盖（方案 v9.2 批次 B）：agents.thinking_effort 非空时
	// 随每次请求生效（""=跟随 profile 默认，请求与今天逐字节一致）。
	applyThinkingOverride(&opts, "planner")
	// 0.15.13：挂 guard hook（宿主注入，按任务号取任务 guard）。基线预检/短路表/
	// 拦截规则/审计链从本轮起对 planner 的工具调用生效；拦截名单外的工具在
	// IsToolEnabled 门即刻放行，不给 DB 写工具加判官延迟。SoD 链仍只挂 worker。
	if p.guardProvider != nil {
		if h := p.guardProvider(taskID); h != nil {
			opts.Hooks = h
		}
	}
	if p.tx != nil { // persist raw LLM conversation; one accumulating file per task's planner
		opts.Transcript = p.tx
		opts.SessionID = fmt.Sprintf("exp%d-planner", ts.ID())
	}
	// 实验功能:开启后由 noa 接管上下文压缩(归档集中在 <workDir>/noa/<SessionID> 下,持久)。
	noaSession := fmt.Sprintf("exp%d-planner", ts.ID())
	enableNoa(&opts, p.noaEnabledFn, p.workDir, noaSession, noaWarn(noaSession))
	// 态势（刚完成的意图 + 完整图）现在拼进本轮 user 输入（见下方 input）。user 里还有
	// 指令 + 跨唤醒待办（todo 是模型自己的规划便签，可再生，放 user 即可）。
	// 开场白按「本轮有无具体变动」分两种：有变动 → 指向下方【实际变动】块；无变动
	// (心跳定时巡检 / hint / 恢复等) → 别谎称"图发生了变化",转而提示顺带复查在跑意图。
	lead := "刚有具体变动（见下面的【本次触发本轮的实际变动】），据此规划下一步："
	if len(triggers) == 0 {
		lead = "本轮是**定时巡检（心跳到点）/无具体变动信号**的唤醒——图不一定有新变动。顺带复查在跑意图：长时间无进展或跑偏的用 steer_work 纠偏、方向整个错的用 kill_work 止损；再判定目标、决定是否补方向："
		// 心跳/无变动唤醒时,若全图已无任何 open 或 running 意图 → 探索已停摆(没 worker 在跑、
		// 也没排队方向)。明确告知 planner 并强制其本轮补出新方向,别只复查在跑意图后空转一轮。
		if active, err := ts.HasActiveIntent(); err == nil && !active {
			lead = "本轮是**定时巡检（心跳到点）**的唤醒,且当前**已没有任何 open 或 running 的意图**——没有 worker 在跑、也没有排队中的方向,探索已停摆。你**必须**在本轮产出一个或多个向目标推进、且与图中既有意图**互不重复**的新意图(不得产出 0 意图);先据下面的态势判定目标是否已达成,未达成则立即补方向："
		}
	}
	input := lead + situational + "\n\n据上面的态势，判定目标。目标已【真正达成】（已拿到目标成果/已确认目标漏洞）时用 prove_goal 逐个标记。**硬底线：只要目标尚未达成、且当前没有任何 open 或 running 意图（frontier_open=0 且 running_intents 为空），本轮就必须产出至少一个向目标推进的意图——此时没有在跑的 work 可等、也没有在排队的方向，产出 0 意图=任务停摆。仅当已有 open/running 意图在推进、或目标已达成时，本轮才可以不产出新意图。** 若你拟派的方向因同语义去重/重派上限被拒，不得为了满足上述硬底线而重复派同语义意图：请换一条语义不同的方向；同一方向但针对不同资产或入口时，必须把差异写进 summary。"
	if wrapupRound {
		// C5：收尾评估轮——硬底线的确定性例外（触发文案已在 situational 里说明）。
		input += "\n\n【收尾评估轮（本轮特殊规则，覆盖上一段的硬底线）】：本轮【允许且预期】产出 0 个新意图。你只应做两件事之一：① prove_goal（目标确已达成、有证据）；② 不派新意图、直接结束本轮（你无需也不应另写结论事实——规划者没有写回事实的工具；已确认的进展与未竟部分已在图上既有事实/发现里）。禁止为了凑产出而派边际/重复意图。"
	}
	// G3-d：已标不可达目标的确定性硬底线让位——数据驱动（open 且 blocked_reason 非空），
	// 不靠模型自己记得；拼进本轮 user input（不进 sysBody，遵守 PREFIX-1 缓存断点纪律）。
	// ts == nil 或读取失败 ⇒ 不注入（空串，零行为变化）。
	if ts != nil {
		if goals, gerr := ts.ListByKind(db.KindGoal, 100); gerr == nil {
			input += unreachableGoalsFloorClause(goals)
		}
	}
	input += renderPlannerTodos(opts.Todos.List())
	// D-02（0.15.127）：Plan DAG 进度块——plan_nodes 有镜像行时注入「进行中 /
	// 下一步可派 / 失败」的结构化进度（权威状态每轮入口已对齐）。空 DAG 返回
	// 空（旧任务/无镜像行不改变既有 prompt 形状）；与 TodoWrite 待办**并存**
	// 而非替换——待办承载模型自己记的串行链（尚无意图行），DAG 承载已派意图
	// 的真实生命周期，两者语义不同（执行约束：不得删除现有能力）。
	input += renderPlanDagProgress(ts)
	// D-04-W3（0.15.135）：同任务结构化知识块——前序 worker 交接结论的
	// candidate 行（生产现状 TOK-3：confidence 恒 0.5、无晋升机制 ⇒ 阈值不
	// 产生过滤，实为最近 5 条 candidate；SQL 语义仍是 confidence DESC 限 5、
	// 低于 0.3 不注入）。提示辅助不是
	// 事实依据：注入面明确告诉模型先核对图上 fact 再派意图。与
	// renderPlanDagProgress 并列（DAG=生命周期，知识=工作结论），不读聊天
	// 原文、不跨任务（db 层 WHERE exploration_id 保证）。
	input += renderWorkerKnowledge(ts)
	// T5（方案 v10 §6 三期）：积压水位——settings 键 backlog_watermark（int，
	// 默认 0 = off）。open 意图数超阈时往本轮 input 注入「只做验证与收口，不产
	// 新意图」段（照 hint/终局收尾的注入通道：拼进本轮 user 输入，不进 system）。
	// 与硬底线无冲突：硬底线只在 frontier_open=0 时强制产意图，水位条件意味着
	// open > 水位 ≥ 1。
	backlogBlock := backlogWatermarkBlock(ts)
	if backlogBlock != "" {
		input += backlogBlock
	}
	// 1B/1C：只读观测挂 ctx + 三层事件记账包裹（不动请求字节与策略）。
	sessionKey := prefixSessionKey(ctx)
	obs := prefixObservationFor(ctx, "planner", prefixRep, &opts, "")
	writeContextScratchpad(knobScope, contextLayerCountsOf(sessionKey))
	ctx = llmrec.WithPrefixObservation(ctx, obs)
	attachContextLayerCompactor(&opts, sessionKey)
	// MaxDuration 现在会在墙钟到点打断在跑工具并就地进收尾(在活 ctx 上),单轮卡死不再
	// 绕过收尾,无需外部硬 ctx 兜底。ctx 只承载 pause / kill / shutdown。
	emitPlanner := func(r db.Activity) {
		if emit != nil {
			r.Worker = "planner" // planner activity has no intent_id (it generates them)
			emit(r)
		}
	}
	_, _, err = captureRun(ctx, opts, input, emitPlanner)
	// 硬底线确定性闸（agent/planner_floor_gate.go）：提示词里的「目标未达成 +
	// 无在途意图时必须产出意图」此前没有代码级后果——模型不照做，任务就静默
	// 停摆到下一次唤醒。这里按图判定，违反则起**一次**有界纠正轮，仍违反只留痕。
	// 例外与提示词口径一致：收尾评估轮（wrapup）、终局轮（工具面已摘 add_intent）、
	// 积压水位触发（本轮禁止新增方向）、本轮已判目标达成 ⇒ 闸不动作。
	if err == nil && !wrapupRound && !tc.Final && backlogBlock == "" && !tsx.GoalMet {
		if violated, ok := plannerFloorViolation(ts); ok && violated {
			log.Printf("[planner-floor] task %d 硬底线被违反（目标未达成且无在途意图）", taskID)
			if emit != nil {
				emit(db.Activity{Worker: "planner", Kind: "text", Summary: "【硬底线违规】本轮未产出意图且目标未达成，起一次纠正轮"})
			}
			// 有界：只纠正一次；任务 deadline 已夹逼本轮时长（clamped）时不多跑一轮。
			if !clamped {
				_, _, rerr := captureRun(ctx, opts,
					input+plannerFloorCorrectiveInput(p.markGoalUnreachable != nil), emitPlanner)
				if rerr != nil {
					log.Printf("[planner-floor] task %d 纠正轮失败（按停摆留痕）: %v", taskID, rerr)
				}
			}
			if still, ok := plannerFloorViolation(ts); ok && still && !tsx.GoalMet {
				log.Printf("[planner-floor] task %d 纠正轮后仍停摆（硬底线未满足），仅留痕不再重试", taskID)
				if emit != nil {
					emit(db.Activity{Worker: "planner", Kind: "text", IsError: true,
						Summary: "【硬底线未满足】纠正轮后仍无在途意图且目标未达成：任务停摆，等下一次唤醒"})
				}
			}
		}
	}
	// D-02（0.15.127）：本轮规划结束写一条 DAG 快照检查点（每轮一个；意图结算侧
	// 的检查点在 engine 迁移咽喉点）。best-effort——检查点是加速物不是权威。
	writePlannerCheckpoint(taskID, ts)
	return tsx.GoalMet, tsx.Reason, err
}

// dropNamedTools 按工具名去掉若干工具。终局规划轮用它禁止新意图。
func dropNamedTools(tools []actool.CoreTool, names ...string) []actool.CoreTool {
	skip := map[string]bool{}
	for _, name := range names {
		skip[name] = true
	}
	out := make([]actool.CoreTool, 0, len(tools))
	for _, tool := range tools {
		if tool == nil || skip[tool.Name()] {
			continue
		}
		out = append(out, tool)
	}
	return out
}

// unreachableGoalsFloorClause 返回「已标不可达目标」的确定性硬底线例外段（空串 = 无此类目标/不注入）。
// G3-d：存在 state == "open" 且 blocked_reason 非空的目标时，硬底线对这些目标让位——
// 不为它们派新意图、也不为满足硬底线而另开同语义意图；它们已挂起等人工裁定（人可能修改
// 目标或解除不可达标记）。原因文本原样来自人工/planner，只做长度截断（≤200 rune，带截断标记）。
// 纯函数、数据驱动、无 DB/LLM 依赖：无匹配目标返回空串（正常任务零 token 成本、零行为变化）。
func unreachableGoalsFloorClause(goals []*db.Node) string {
	const maxReasonRunes = 200
	var lines []string
	for _, g := range goals {
		if g == nil || g.State != "open" {
			continue
		}
		reason := g.BlockedReason
		if strings.TrimSpace(reason) == "" {
			continue
		}
		if rs := []rune(reason); len(rs) > maxReasonRunes {
			reason = string(rs[:maxReasonRunes]) + "…（已截断）"
		}
		lines = append(lines, fmt.Sprintf("\n- 目标 #%d：%s", g.ID, reason))
	}
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【已标不可达目标的硬底线例外（本轮特殊规则，覆盖顶部与本轮 input 里的硬底线）】：以下目标已被标记为「在当前条件下不可达」，顶部硬底线与本轮 input 里的硬底线**对这些目标不适用**：不要为它们派新意图，也不要为了满足硬底线而另开同语义意图。它们已挂起等人工裁定（人可能修改目标或解除不可达标记）。")
	b.WriteString(strings.Join(lines, ""))
	b.WriteString("\n若你判定**其它**目标在当前条件下也确实无法达成，用 mark_goal_unreachable 写清具体原因（这不是放弃或了结目标，只是标记为不可达并挂起等人工裁定）。")
	return b.String()
}

// BacklogWatermarkSettingKey 是积压水位的 settings 键（T5）：open 意图数超过
// 该值时 planner 本轮只做验证与收口。默认 0 = off（未配置/非法值同样 off）。
const BacklogWatermarkSettingKey = "backlog_watermark"

// backlogWatermarkBlock 返回积压水位触发段（空串 = 未触发/未启用）。
// 每轮现读 settings（热改即刻生效；读失败按 off 处理——坏配置不能打死规划），
// open 数用既有 OpenIntentsCount（与 frontier 同一判定源）。解析失败/非正数
// 一律按 off，不猜。
func backlogWatermarkBlock(ts *db.ExplorationStore) string {
	if ts == nil {
		return ""
	}
	pg := ts.DB()
	if pg == nil {
		return ""
	}
	raw, ok, err := pg.GetSetting(BacklogWatermarkSettingKey)
	if err != nil || !ok {
		return ""
	}
	wm := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &wm); err != nil || wm <= 0 {
		return ""
	}
	open, err := ts.OpenIntentsCount()
	if err != nil || open <= wm {
		return ""
	}
	return fmt.Sprintf("\n\n【积压水位触发（本轮特殊规则，覆盖上一段的常规产出节奏）】：当前 open 意图 %d 条，已超过积压水位 %d——frontier 堆积说明派发消化不动了，再产新方向只会加剧积压。本轮【只做验证与收口，不产新意图】：① 复查在跑意图，跑偏的 steer_work 纠偏、死方向 kill_work 止损；② 目标已达成用 prove_goal 证成；③ 对既有方向做合并/去重/降优先级。禁止 add_intent 新增方向。", open, wm)
}
