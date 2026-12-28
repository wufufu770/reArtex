package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/agentcred"
	"github.com/Autumn-27/artex/internal/edge"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// ChatAgent is the generic, task-independent conversational runner behind the chat
// page. It generalizes MainAgent.Chat: any agent (built-in OR a custom one, by
// key) can be chatted with, multi-turn history resumed from the transcript. It is
// a PURE ASSISTANT — base tools are the SDK DefaultTools (Bash/Read/Write/Edit/
// LS/Glob/Grep) plus whatever skills/MCP the key is made visible; NO pentest
// graph/task context is injected (that stays exclusive to MainAgent).
type ChatAgent struct {
	prov           llm.Provider
	model          string
	workDir        string
	tx             *transcript.Store
	window         int
	proxyAddr      string
	proxyCACert    string
	webSearch      WebSearchOpts
	guard          *guard.Guard                                // optional; nil disables intercept hooks for chat
	nonStreamingFn func() bool                                 // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn   func() bool                                 // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn    func() int                                  // resolver: per-reply output cap (nil/0 = send no cap)
	groupMailbox   GroupMailbox                                // 群内消息箱句柄；nil = 回退到包级 DefaultGroupMailbox
	memoryDB       *db.DB                                      // 记忆层句柄（方案 v10 W5/W3）；nil = 本 runner 不注入记忆
	hookWrapper    func(harness.HookRunner) harness.HookRunner // SEC-01：宿主注入的 SoD 链包装器；nil = 不包装
	singleLoopFn   func(sessionID string) bool                 // H-01：单循环锁解析器（nil = 全部按未锁处理）
}

func NewChatAgent(prov llm.Provider, model, workDir string, tx *transcript.Store, window int) *ChatAgent {
	return &ChatAgent{prov: prov, model: model, workDir: workDir, tx: tx, window: window}
}

// SetMemoryDB wires the memory-layer handle for this chat runner (nil = off).
// chat 侧没有 ToolSet，句柄由 server 装配段直接给（与 worker/planner 的
// ToolSet.SetMemoryDB 同一来源：pg 库句柄）。
func (c *ChatAgent) SetMemoryDB(pg *db.DB) { c.memoryDB = pg }

// SetNonStreaming wires a resolver deciding whether chat runs use the
// non-streaming model path (true = non-streaming). nil/unset = streaming.
func (c *ChatAgent) SetNonStreaming(fn func() bool) { c.nonStreamingFn = fn }

func (c *ChatAgent) nonStreaming() bool { return c.nonStreamingFn != nil && c.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether chat runs use the experimental
// noa context-compression mechanism. nil/unset = off (built-in compaction). Read
// per run so the settings toggle takes effect without rebuilding the agent.
func (c *ChatAgent) SetNoaEnabled(fn func() bool) { c.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (c *ChatAgent) SetMaxTokens(fn func() int) { c.maxTokensFn = fn }

func (c *ChatAgent) maxTokens() int {
	if c.maxTokensFn == nil {
		return 0
	}
	return c.maxTokensFn()
}

// SetProxy points the chat agent's WebFetch/Bash at the recording proxy plus the
// CA cert it trusts (empty addr = direct). Kept for parity with the other agents.
func (c *ChatAgent) SetProxy(addr, caCert string) { c.proxyAddr, c.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the chat agent (off by default).
func (c *ChatAgent) SetWebSearch(o WebSearchOpts) { c.webSearch = o }

// SetGuard attaches a guard (with user-configured intercept rules) to this chat
// agent. Must be called before Chat; safe to call multiple times.
func (c *ChatAgent) SetGuard(g *guard.Guard) { c.guard = g }

// SetHookWrapper 注入 hook 装饰器（SEC-01，A-03 第一批，0.15.95）：chat 不能
// import server（反向依赖），由 server 装配段把 WrapHookRunner 传进来，
// buildOptions 在挂 guard hooks 时经它包装——chat 的工具调用从本项起与 worker
// 走同一条 SoD 链（无任务上下文的 gated 调用被链 fail-closed 拒绝并留审计；
// NotGatedTools 只读直通，行为不变）。nil = 不包装（无链部署行为不变）。
func (c *ChatAgent) SetHookWrapper(fn func(harness.HookRunner) harness.HookRunner) {
	c.hookWrapper = fn
}

// SetSingleLoopResolver 注入单循环锁解析器（H-01，0.15.197）：chat 不能 import
// server（反向依赖），由装配段把带 30s TTL 缓存的 ConversationSingleLoop 查询
// 传进来。锁定的会话在 buildOptions 里得到两层兜底：① 工具面剥离已在装配层做
// （server/assembly.go ToolResolve → agent.StripSpawnTools）；② 这里再把 spawn
// 类工具名加进 Disallowed——万一未来装配路径漏剥，permission.Evaluate 在钩子
// 之前确定性拒绝（不执行、不进 SoD/审批）。nil 解析器 = 全部按未锁处理（与
// server 侧「读失败偏向不锁」的可用性纪律一致）。
func (c *ChatAgent) SetSingleLoopResolver(fn func(sessionID string) bool) {
	c.singleLoopFn = fn
}

// SetGroupMailbox wires the group mailbox reader used to collect unread group
// messages each turn. A nil handle disables group collection for this runner.
func (c *ChatAgent) SetGroupMailbox(m GroupMailbox) { c.groupMailbox = m }

// chatWorkDirSpec returns a working-directory notice appended to every chat
// agent's system prompt. Mirrors artifactSpec but without pentest-specific
// wording ("payload", "抓响应体") that would be odd in a general assistant.
func chatWorkDirSpec(workDir string) string {
	return "\n\n**文件输出规约**：需要写文件时，一律写到工作目录 " + workDir + "（这是默认 CWD，相对路径即落在这里，也可用该绝对路径）——不要写 /tmp 或其他绝对路径。"
}

// chatSystem renders the DB-managed prompt body for agentKey. Custom agents have
// no per-key in-code default, so DefaultAssistantPrompt is the render fallback.
// G-02：返回 [stable, dynamic] 两段——dynamic 只含 {{.Now}} 时间行（每轮重算），
// 调用方把它放在缓存边界之外；稳定段同一 agentKey 下逐字不变，可命中缓存。
func chatSystem(agentKey, dataDir, workDir string) (string, string) {
	stable, dynamic, _ := renderSystemSplit(agentKey, DefaultAssistantPrompt, chatVars{DataDir: dataDir})
	return stable + chatWorkDirSpec(workDir), dynamic
}

// chatVars carries the runtime variables a custom agent's prompt may reference.
// DataDir (server data root) + Now (server wall-clock, refreshed each turn) are the
// universal ones; any other {{.X}} fails to render and falls back to
// DefaultAssistantPrompt.
type chatVars struct{ DataDir, Now string }

// WithRunInfoMerged merges the given RunInfo into the context instead of
// replacing it: every field the caller leaves at its zero value keeps the value
// already in the context.
//
// Why it lives here and not next to WithRunInfo: agent/runinfo.go belongs to
// another unit's file domain in this worktree, and this is the merge point of
// the chat runner.
//
// Why merging matters: a group-chat member session already knows its task
// (the group binds exactly one task). Replacing the RunInfo would drop
// TaskID/ExplorationID and the member would lose its exploration-graph tools.
func WithRunInfoMerged(ctx context.Context, ri RunInfo) context.Context {
	cur := RunInfoFrom(ctx)
	if ri.TaskID == 0 {
		ri.TaskID = cur.TaskID
	}
	if ri.ExplorationID == 0 {
		ri.ExplorationID = cur.ExplorationID
	}
	if ri.IntentID == 0 {
		ri.IntentID = cur.IntentID
	}
	if ri.SessionID == "" {
		ri.SessionID = cur.SessionID
	}
	return WithRunInfo(ctx, ri)
}

// chatSessionIDMaxLen 与 chatSessionIDRe 定义 chat 会话键的白名单
// ^[A-Za-z0-9._-]{1,64}$：单个路径段，安全用作目录名、transcript 文件名、
// noa 归档段与记忆 scope 句柄。
const chatSessionIDMaxLen = 64

const chatSessionIDChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"

var chatSessionIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func validChatSessionID(s string) bool {
	return s != "." && s != ".." && chatSessionIDRe.MatchString(s)
}

// sanitizeChatSessionID 把 Chat 入口的 sessionID 净化为白名单内的单个路径段。
// 合法值（含生产口径 "conv-<id>"）逐字不动；非法字符替换为 '_'，超过 64 截断，
// 空 / "." / ".." 回退 "unnamed"。
func sanitizeChatSessionID(sessionID string) string {
	if validChatSessionID(sessionID) {
		return sessionID
	}
	s := strings.NewReplacer("/", "_", `\`, "_", "..", "_").Replace(sessionID)
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= chatSessionIDMaxLen {
			break
		}
		if strings.ContainsRune(chatSessionIDChars, r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if !validChatSessionID(out) {
		return "unnamed"
	}
	return out
}

// sessionDirSegment 是目录段的兼容入口：与 Chat 入口净化完全同口径。
func sessionDirSegment(sessionID string) string {
	return sanitizeChatSessionID(sessionID)
}

// Chat runs ONE turn of a conversation with the agent identified by agentKey,
// resuming prior history keyed by sessionID. maxTurns is the per-turn agent step
// budget (0 ⇒ 硬缺省 10，>12 夹到 12). maxDuration is the wall-clock run budget per turn
// (0 = unlimited); the timer resets each time Chat is called, so a new user
// message always starts a fresh countdown. webSearch gates network search for
// THIS agent (the global backend/key still come from the chat agent's config,
// but each agent decides on/off). emit receives each execution step (thinking /
// tool_use / tool_result / text / result), tagged with the agent key as the
// worker lane.
func (c *ChatAgent) Chat(ctx context.Context, agentKey, sessionID, message string, maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) (string, error) {
	// W4D-6：入口一次白名单净化，统一贯通会话目录、RunInfo、记忆 scope、
	// 单循环锁、noa 归档目录、transcript 与自动快照；"conv-<id>" 逐字不回归。
	chatSID := sanitizeChatSessionID(sessionID)
	// gate the global web-search opts by this agent's own flag.
	ws := c.webSearch
	if !webSearch {
		ws.Enabled = false
	}

	// Per-session working directory（路径分桶，非 OS 隔离）：
	//   - 群聊成员会话带 TaskID ⇒ <workDir>/tasks/<taskID>/sessions/<sessionID>/
	//     使本会话的 Bash 写产物落在 SoD 的「当前任务工作区」前缀内（P1-15）；
	//   - 纯独立聊天会话无任务身份 ⇒ <workDir>/sessions/<sessionID>/。
	//
	// P1-15 更正：这里并不「隔离跨会话文件写」。所有工具子进程降权到同一个
	// UID 65534（internal/agentcred → third_party/norma/tool/privdrop），各会话
	// 目录 0755 归 65534、父目录 0755 可遍历 ⇒ 65534 可写其它会话目录内的文件；
	// 平台属主父目录只阻止在父目录增删目录项。跨会话写由 SoD 分类器与 pathguard
	// 判定，而非文件系统权限。
	taskID := egressTaskID(ctx, 0)
	// arch/2.4：任务级预算账本的身份来源。chat lane（edge / edge_exec / auto /
	// mainagent）此前只把任务号放在 RunInfo 里，llmrec.TaskIDFrom 恒空 ⇒
	// 共享 provider 链上的 TaskBudgetProvider（ReserveTaskBudget）对偏锋调用零命中。
	// 与 server/task_llm.go 的 taskLLMRuntime 同源挂 id，主 Loop 与 pianfeng
	// 走同一张任务预算表（未配置限额时 ReserveTaskBudget 返回 0,nil，行为不变）。
	if taskID > 0 {
		ctx = llmrec.WithTaskID(ctx, strconv.FormatInt(taskID, 10))
	}
	// arch/1.5：钉死约束的确定性数据源挂 ctx（经 DynamicTailEnrich 进动态尾块，
	// 经 compactReleaseGuard 参与压缩后净释放统一口径计算）。
	ctx = WithPinnedConstraintsSource(ctx, c.memoryDB, taskID, RunInfoFrom(ctx).ExplorationID)
	sessionSeg := chatSID
	sessionWorkDir := filepath.Join(c.workDir, "sessions", sessionSeg)
	if taskID > 0 {
		sessionWorkDir = filepath.Join(c.workDir, "tasks", strconv.FormatInt(taskID, 10), "sessions", sessionSeg)
	}
	_ = os.MkdirAll(sessionWorkDir, 0o755)
	// 目录属主交给 agent 身份：工具子进程降权后仍要在自己的工作目录里写东西。
	if err := agentcred.ChownToAgent(sessionWorkDir); err != nil {
		log.Printf("[agent] 会话工作目录 %s 归属 agent 身份失败: %v", sessionWorkDir, err)
	}
	ctx = intercept.WithReviewWorkingDirectory(ctx, sessionWorkDir)

	// Pure assistant: DefaultTools as the base; AugmentTools layers in the key's
	// visible skills/MCP and lets the DB tools table filter/override. DefaultTools
	// have no tools-table rows, so they always pass through.
	base := actool.DefaultTools()
	// 合并而不是覆盖：调用方（群聊成员会话）可能已经把 TaskID/ExplorationID 放进
	// ctx，覆盖掉会让群聊里的 agent 拿不到任务上下文（report_finding 会直接拒）。
	ctx = WithAgentKey(WithRunInfoMerged(ctx, RunInfo{SessionID: chatSID}), agentKey)
	tools, def, cleanup := AugmentTools(ctx, agentKey, base)
	defer cleanup()
	// arch/1.4：常驻核心工具按名称字典序稳定序列化（含 deferred 名单块进缓存前缀的既有口径）。
	tools = canonicalCoreTools(tools)

	// 群聊消息：每轮开始时收取本成员的未读群消息并注入提示（协商上下文，不授权）。
	groupDigest := c.collectGroupMailbox(ctx, agentKey)
	// W6（方案 v10 §6）：跨会话共享读线最后一跳——与群 digest 同位拼进 system
	// （函数自带空串兜底：未授权/额度冻结/读不出来 ⇒ 空串，调用方不必特判）。
	shared := c.collectSessionSharedContext(ctx, agentKey)

	chatStable, chatDynamic := chatSystem(agentKey, c.workDir, sessionWorkDir)
	// H-09（0.15.205）：Skill 速查表拼进稳定段（装配缓存产物，会话内不变 ⇒
	// G-02 缓存继续命中；无技能的 agent 为空串不注入）。
	// PREFIX-1：稳定前缀只留 chatStable + SkillCheatSheet；逐轮的群消息 groupDigest
	// 与跨会话共享 shared 挪到缓存断点之后的独立段（相对顺序不变），动态时间行
	// 仍在断点之外。无全局 MCP 工具时也设断点。
	// 1B：只读段级稳定/动态标注与 hash，system/boundary 与基线逐字节一致。
	// arch/1.4：速查表（def.SkillCheatSheet）仍留稳定段；skills/kb Top-3 命中正文
	// 与 1.5 槽位（PinnedConstraints/剩余预算/search_tools 临时 Schema）只进动态尾块，
	// 绝不打掉稳定前缀缓存。
	dynamicTail := newDynamicTailFor(ctx, agentKey, message)
	system, boundary, prefixRep := systemWithCachePrefixTail(chatStable+def.SkillCheatSheet, def, dynamicTail, groupDigest, shared, chatDynamic)
	knobScope := contextKnobScope{Lane: "chat", PG: c.memoryDB, RunDir: sessionWorkDir}
	// 触发词闸门（EDGE E6，合并施工）：确定性检测「用户明确提出偏锋探索」。
	// 注入走【本轮】（拼进传给 runner 的消息），不拼死进 system——chat 是常驻
	// 会话（transcript 跨轮复用），system 前缀直接关系 KV 缓存（W3 记忆块为
	// 此改走本轮通道，同一纪律）。硬命中保留 edge 触发文案，工具集仍按字典序
	// 固化（arch/1.4：不再按本轮消息把 edge_* 前置重排）；软命中只注入建议。
	if hit := edge.Scan(message); hit != nil {
		if hit.Hard {
			message += edge.HardGatePrompt(hit)
			tools = promoteEdgeTools(tools)
		} else {
			message += edge.SoftHintPrompt(hit)
		}
		c.auditTriggerGate(agentKey, hit)
	}
	// 会话的任务身份决定 WebFetch 是否可用：没有任务身份时录制代理会按
	// 「未归属」拒绝（A-01 翻转），装上也只会得到 403 噪声；直接关掉并留一行日志。
	// taskID 已在会话工作目录装配前从 ctx 取出，同源复用。
	webFetchOK := webFetchAvailable(taskID)
	if !webFetchOK {
		log.Printf("[chat] WebFetch 关闭：会话无任务身份（proxy=%q）", c.proxyAddr)
	}
	opts := agentcore.Options{
		Provider:        c.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		EnableWebFetch:  webFetchOK, // 有任务身份才装：无身份的出网在代理侧必被拒
		// WebFetchProxy 带任务身份令牌（egressProxyURL）：代理靠 Proxy-Authorization
		// 识别归属，没有令牌 ⇒ 请求被判「未归属」⇒ 不受任务范围校验。
		WebFetchProxy:  egressProxyURL(c.proxyAddr, taskID),
		WebFetchCACert: c.proxyCACert,
		// 联网搜索(可选)。ddgs 无需 key；brave-free 需 BraveKey；tavily 需 TavilyKey。
		// R1（A-15B 收口）：与 planner/worker/mainagent 同口径——独立出口代理缺失
		// 即禁用（「空则直连」的旁路就此封死，四路共用 WebSearchReady 一个判定）。
		EnableWebSearch:       WebSearchReady(ws),
		WebSearchBackend:      ws.Backend,
		BraveSearchAPIKey:     ws.BraveKey,
		TavilySearchAPIKey:    ws.TavilyKey,
		DeepSeekSearchBaseURL: ws.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  ws.DeepSeekAPIKey,
		DeepSeekSearchModel:   ws.DeepSeekModel,
		WebSearchProxy:        ws.Proxy,
		// 任务身份从 ctx 的 RunInfo 取：群聊成员会话带着 TaskID（群绑一个任务），
		// 纯独立聊天会话没有任务（TaskID=0）⇒ 不带令牌 ⇒ 属「未归属的出网」，
		// A-01 翻转后这类请求在代理侧被拒绝并留 traffic 记录（平台通道白名单是
		// 唯一例外，WebFetch/Bash 属 agent 发起、不在白名单语义内）——要联网就把
		// 会话绑定任务，而不是伪装成有任务范围。
		BashEnv:     proxyEnv(c.proxyAddr, c.proxyCACert, taskID), // Bash 子命令默认走代理+信任 CA
		WorkingDir:  sessionWorkDir,
		MaxTurns:    BoundIntentMaxTurns(maxTurns), // 0/超限 ⇒ 硬上限 8–12（任务 1.6）
		MaxDuration: maxDuration,
		Compaction:  compactionConfigFor(c.window, knobScope),
		Todos:       actool.NewTodoStore(),
		// 任务 1.2：>8KB 或 >200 行的大输出经 SpillHook 按任务归属落统一 BlobStore；
		// 无任务身份(TaskID=0)或无 hook 时退回 cmd-output/ 本地有界 spill。
		TaskID:        egressTaskID(ctx, taskID),
		ToolOutputDir: filepath.Join(sessionWorkDir, "cmd-output"),
		// 命中预算(步数)→ SDK 跑收尾:输出一句总结。Prompt 与收尾轮数按本 agent key 后台可编辑
		// (自定义 agent 各自一份;留空/0 用通用默认:10 轮)。
		Settlement:   wrapupSettlement(agentKey, nil),
		NonStreaming: c.nonStreaming(), // 该 profile 选非流式时走 Provider.Complete
		MaxTokens:    c.maxTokens(),    // 0 = 不发上限,由服务端默认值决定
	}
	// W3（方案 v10 §6）+ 0.15.12 修订：chat 是常驻会话（transcript 跨轮复用）。
	// 记忆块原先走 SystemReminderFunc——那条通道在 harness 里是【每轮前插为
	// messages[0]】，记忆一变整个会话前缀从第 0 字节发散、缓存全失（命中率
	// 的真实损耗源）。改拼进【本轮输入尾部】（与上方 edge 触发词同通道）：
	// 历史轮次字节稳定、前缀缓存保得住，只有本轮增量进上下文；块随本轮消息
	// 留档，回放可见。无记忆/句柄未接线时 MemoryPromptBlock 返回空串（不塞空段）。
	if c.memoryDB != nil {
		if mb := MemoryPromptBlock(c.memoryDB, memoryScopeOfChatSession(chatSID)); mb != "" {
			message += "\n\n" + mb
		}
	}
	// agent 级思考档位覆盖（方案 v9.2 批次 B）：会话成员各自的 thinking_effort
	// 随每次请求生效（""=跟随 profile 默认）。
	applyThinkingOverride(&opts, agentKey)
	// H-01（0.15.197）单循环分发层兜底：锁定的会话把 spawn 类工具名放进
	// Disallowed——工具面剥离在装配层已做（ToolResolve），这里是第二道闸：
	// 若装配路径漏剥，permission.Evaluate 在钩子之前确定性拒绝。singleLoop
	// 变量同时供钩子层的单循环守卫复用（H-03 接线）。
	singleLoop := c.singleLoopFn != nil && c.singleLoopFn(chatSID)
	sessionMode := SessionMode("")
	if singleLoop {
		sessionMode = SessionModeSingleLoop
		opts.DisallowedTools = append(opts.DisallowedTools, SingleLoopForbiddenToolNames()...)
	}
	// arch/2.4：偏锋角色与所有带任务身份的 chat lane 均挂主 Loop 同款两层
	// LoopGuard（精确签名层 + 归一目标层，第 2 次提醒经 loopguardResultWrap
	// 进入模型上下文，新去重事实/资产写入才 ResetOnProgress）。每枚 per-run
	// 随 Chat 丢弃；edge 宿主侧另有一枚进程级守卫把 halt 持久化进 scheduler_state。
	useLoopGuard := singleLoop || RoleUsesLoopGuard(agentKey) || taskID > 0
	var chatLoopGuard *LoopGuard
	var batchHooks harness.HookRunner
	var h harness.HookRunner
	if c.guard != nil {
		// SEC-01（A-03 第一批，0.15.95）：宿主注入了链包装器则先包一层——顺序
		// 与 worker 一致（guard 短路在前、SoD 链在后，链看到的入参是 guard 可能
		// 改写后的最终字节）。接口类型声明：Guard.Hooks() 返回具体类型
		// *hook.Registry，包装器返回 harness.HookRunner 接口。
		h = c.guard.Hooks()
	}
	if useLoopGuard {
		// H-03（0.15.199）+ arch/2.4：每次 Chat = 一枚 LoopGuard（per-run 计数；
		// 链外层顺序与 worker 一致——loopguard 在 SoD 包装之内；不回退 worker
		// 侧 0.15.34 起的既有覆盖）。
		// H-04（0.15.200）：loopguard 之内再挂空转停止（链序与 worker 一致：
		// loopguard → idlestop → guard）。
		chatLoopGuard = NewLoopGuard()
		h = NewLoopGuardRunner(NewIdleStopRunner(h, NewIdleStop()), chatLoopGuard)
	}
	if h != nil {
		if c.hookWrapper != nil {
			h = c.hookWrapper(h)
		}
		opts.Hooks = h
		batchHooks = h
	}
	// H-11（0.15.208）：受控批量执行——batch_tools 常驻（LeanCore 第 8 席，见
	// singleloop_core.go）。批量步完整复刻 harness 管道（schema 校验→权限评估→
	// 单循环闸→会话钩子链→批级 loopguard→装饰实例 Call），无批量快车道；
	// 「写/执行类单批至多 1 个+拒绝任意命令字符串」在 ExecuteBatch 批级 fail-closed。
	// 工具面含 deferred 实例（agentcore 注册表同源），未解锁不解析。
	batchEnv := BatchEnv{
		Tools:          opts.Tools,
		Deferred:       def.Deferred,
		Unlock:         def.Unlock,
		Mode:           sessionMode,
		PermMode:       opts.PermissionMode,
		Hooks:          batchHooks,
		WorkingDir:     sessionWorkDir,
		CanUseTool:     opts.CanUseTool,
		TaskID:         opts.TaskID,
		MaxOutputChars: opts.MaxToolOutputChars,
	}
	// A-P2-9：batch_tools 在 AugmentTools 之后追加，必须补过同一道角色闸与
	// 装饰链（enforceToolPolicy → resultCacheWrap → guardPanic → SoD executor），
	// 与 assembly.go 的 AugmentTools 逐工具包装口径一致，避免绕过角色白名单与
	// panic 兜底。角色闸不放行则不追加。
	if kept, _ := filterToolsForRole(agentKey, []actool.CoreTool{NewBatchToolsTool(batchEnv)}, def); len(kept) > 0 {
		t := kept[0]
		opts.Tools = append(opts.Tools, enforceToolPolicy(resultCacheWrap(guardPanic(sod.WrapExecutor(t, nil, sod.GatedTool(t.Name()))))))
		opts.Tools = canonicalCoreTools(opts.Tools)
	}
	if c.tx != nil { // persist raw human↔AI conversation; one accumulating file per thread
		opts.Transcript = c.tx
		opts.SessionID = chatSID
	}
	// 实验功能:开启后由 noa 接管上下文压缩(归档集中在 <workDir>/noa/<SessionID> 下,持久)。
	enableNoa(&opts, c.noaEnabledFn, c.workDir, "chat-"+chatSID, noaWarn("chat-"+chatSID))
	// H-07（0.15.203）：noa 未启用时换上并行块摘要 Compactor——压缩策略仍是
	// norma compaction（阈值/尾部保留/续跑前导不变），只把「一次全量摘要」换成
	// 「轮次块并行摘要+确定性合并（三样 verbatim 保留）」。meter 回调预留 G-08。
	// H-12（0.15.209）：压缩前强制 pre_compact 快照——快照存失败时
	// snapshotCompactor 返回原 msgs 拒绝本轮压缩（「无快照不压缩」，卡面验收 1）；
	// db 未接（memoryDB nil）时不挂回调，压缩语义与既有一致。
	var preCompactSave func([]llm.Message) error
	var preCompactLoad func() (*db.ContextSnapshot, error)
	if c.memoryDB != nil && chatSID != "" {
		unlockNames := def.Unlock.List()
		var snapMu sync.Mutex
		var lastSnapID int64
		preCompactSave = func(msgs []llm.Message) error {
			id, err := SaveMessagesSnapshot(c.memoryDB, chatSID,
				"pre-compact-"+time.Now().UTC().Format("20060102-150405"),
				"pre_compact", "system", msgs, unlockNames)
			if err == nil {
				snapMu.Lock()
				lastSnapID = id
				snapMu.Unlock()
			}
			return err
		}
		// arch/1.5：保真锚点只能取 pre_compact 快照，绝不从已压缩文本取。
		preCompactLoad = func() (*db.ContextSnapshot, error) {
			snapMu.Lock()
			id := lastSnapID
			snapMu.Unlock()
			if id <= 0 {
				return nil, fmt.Errorf("尚无 pre_compact 快照")
			}
			return c.memoryDB.RestoreContextSnapshot(id)
		}
		ctx = WithPreCompactSnapshotLoader(ctx, preCompactLoad)
	}
	enablePinnedCompactSnap(&opts, c.prov, nil, preCompactSave, preCompactLoad)
	// 1B/1C：只读观测挂 ctx + 三层事件记账包裹，不改请求字节与压缩策略。
	sessionKey := prefixSessionKey(ctx)
	obs := prefixObservationFor(ctx, "chat", prefixRep, &opts, "")
	writeContextScratchpad(knobScope, contextLayerCountsOf(sessionKey))
	ctx = llmrec.WithPrefixObservation(ctx, obs)
	attachContextLayerCompactor(&opts, sessionKey)
	ctx = attachSideCapture(ctx, &opts)
	if chatLoopGuard != nil {
		ctx = WithLoopGuard(ctx, chatLoopGuard)
	}
	s := agentcore.NewSession(opts)
	defer s.Close()
	// reload prior conversation so the agent has context across turns (each Chat is
	// a fresh session). First turn: no file yet → Resume loads nothing and proceeds.
	if c.tx != nil {
		_ = s.Resume(chatSID)
	}
	// re-unlock skill-gated MCPs from prior Skill() calls in the reloaded history so
	// revealed tools stay callable across the fresh session.
	seedUnlockFromHistory(s.Messages(), def.UnlockSkill)
	text, _, err := captureRunSession(ctx, s, message, func(r db.Activity) {
		if emit != nil {
			r.Worker = agentKey
			emit(r)
		}
	})
	// H-12（0.15.209）：每轮结束 auto 快照（自动检查点；每会话至多保留 20 个，
	// 超量删最旧）。db 未接静默跳过；快照失败只留痕不拦对话主路径。
	c.saveAutoSnapshot(chatSID, s.Messages(), def.Unlock)
	return text, err
}

// webFetchAvailable reports whether WebFetch may be enabled for a run: it is
// only meaningful when the request carries a task identity (the recording
// proxy rejects unattributed egress, A-01).
func webFetchAvailable(taskID int64) bool { return taskID > 0 }

// saveAutoSnapshot 写本轮自动快照（H-12）。快照只增不改；失败不影响对话。
func (c *ChatAgent) saveAutoSnapshot(sessionID string, msgs []llm.Message, unlock *actool.UnlockSet) {
	if c.memoryDB == nil || sessionID == "" || len(msgs) == 0 {
		return
	}
	var names []string
	if unlock != nil {
		names = unlock.List()
	}
	id, err := SaveMessagesSnapshot(c.memoryDB, sessionID,
		"auto-"+time.Now().UTC().Format("20060102-150405"),
		"auto", "system", msgs, names)
	if err != nil {
		log.Printf("[snapshot] auto 快照失败（会话 %s）: %v", sessionID, err)
		return
	}
	log.Printf("[snapshot] auto 快照 #%d（会话 %s，%d 条消息）", id, sessionID, len(msgs))
}
