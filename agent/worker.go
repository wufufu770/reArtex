package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/agentcred"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Worker is an LLM work agent (docs §4.4): it claims ONE intent, completes it
// with real tools (Bash: kali tooling through the recording proxy), writes the
// FACTS it found back into the graph, and stops. It does NOT generate new
// directions (that is the planner's job) and does NOT keep exploring toward the
// goal on its own. Multiple workers run concurrently as goroutines.
// WebSearchOpts is the web-search backend selection the server pushes into each
// agent (planner/worker/main). Enabled=false leaves the web_search tool off.
// Backend is "ddgs" (no key), "brave-free" (BraveKey required), "tavily"
// (TavilyKey required), or "deepseek" (DeepSeek* required, filled from the
// active LLM profile). It maps directly onto agentcore.Options.
// Proxy is a dedicated egress proxy for the search request (http/https/socks5),
// independent of the traffic-recording MITM proxy — set it when the search endpoint
// is only reachable via a VPN/SOCKS proxy. Empty = direct.
//
// 注意 deepseek 后端与其它三个的性质不同：DeepSeek 没有可直接调用的搜索接口，
// 搜索只存在于其 Anthropic 兼容 messages 接口内部(web_search_20250305 server
// tool)，因此每次搜索会消耗一次模型调用，且搜索请求由 DeepSeek 服务端发出——
// 不经过本机 Proxy，也不会进流量留痕。
type WebSearchOpts struct {
	Enabled   bool
	Backend   string
	BraveKey  string
	TavilyKey string
	Proxy     string
	// DeepSeek* 来自当前激活的 LLM 配置(仅 anthropic 格式的 DeepSeek 官方端点)，
	// 不单独配置，随 LLM 配置切换而变。
	DeepSeekBaseURL string
	DeepSeekAPIKey  string
	DeepSeekModel   string
}

type Worker struct {
	findingRecorder FindingRecorder
	prov            llm.Provider
	model           string
	workDir         string
	proxyAddr       string
	proxyCACert     string            // recording proxy's CA cert path (for WebFetch HTTPS verify)
	webSearch       WebSearchOpts     // web_search tool backend selection (off by default)
	tx              *transcript.Store // raw LLM conversation persistence (nil = off)
	window          int               // context window in tokens (for compaction)
	windowFn        func() int        // optional dynamic task-chain minimum
	maxTurns        int               // max agent turns per run (<=0 ⇒ 硬缺省 10，>12 夹到 12)
	// runTimeout is the wall-clock budget for the main exploration of one intent
	// (0 = unlimited). When it fires, the run is cut and a settlement round is
	// forced so already-identified facts get written back instead of being lost.
	runTimeout time.Duration
	// extraTools are host-provided tools (e.g. traffic query, oast) appended to
	// the worker's graph write-back tools.
	extraTools []actool.CoreTool
	// injectConstraints resolves whether this task's operation constraints get
	// injected into the worker system prompt. Read per run so the settings toggle
	// takes effect without rebuilding the agent. nil = inject (default).
	injectConstraints func() bool
	// nonStreamingFn resolves whether this run uses the non-streaming (Complete)
	// path. Read per run so a profile/task toggle takes effect without rebuilding
	// the agent. nil = streaming (default).
	nonStreamingFn func() bool
	// noaEnabledFn resolves whether this run uses the experimental noa context-
	// compression mechanism. Read per run, like nonStreaming. nil = off (built-in
	// compaction).
	noaEnabledFn func() bool
	// maxTokensFn resolves the per-reply output cap in tokens, on the same
	// per-run basis. nil or 0 = send no cap and let the endpoint decide.
	maxTokensFn func() int
	// categoryDisciplineFn resolves the per-category discipline block appended to
	// the worker system prompt (server/task_llm.go 的 workerCategoryDiscipline)。
	// Read per run so a mid-task category change takes effect on the next intent;
	// nil/empty = no extra block (通用渗透纪律，现状不变).
	categoryDisciplineFn func() string
	// egressAuditFn 由宿主(server)注入：A-01 一期代理环境校验失败时落审计链。
	// nil = 只记日志不落库（测试构造的裸 Worker 就没有宿主 DB）。
	egressAuditFn func(taskID int64, action, reason string)
}

// SetEgressAudit wires the audit sink for proxy-env violations (A-01 phase 1).
func (w *Worker) SetEgressAudit(fn func(taskID int64, action, reason string)) { w.egressAuditFn = fn }

// WorkerSessionID returns the stable transcript key used by a worker intent.
// Worker slots are reusable, so the intent id (rather than work#N) is the
// session identity. Keep this helper public so the Worker message API and UI
// can refer to exactly the conversation that will be resumed.
func WorkerSessionID(explorationID, intentID int64) string {
	return fmt.Sprintf("exp%d-worker-i%d", explorationID, intentID)
}

const workerChatMarkerPrefix = "<!-- ARTEX_WORKER_CHAT:"

func workerChatMarker(requestID string) string {
	return workerChatMarkerPrefix + requestID + " -->"
}

func hasWorkerChatMessage(messages []llm.Message, requestID string) bool {
	marker := workerChatMarker(requestID)
	for _, message := range messages {
		if message.Role == llm.RoleUser && strings.Contains(message.Text(), marker) {
			return true
		}
	}
	return false
}

// SetNonStreaming wires a resolver deciding whether runs use the non-streaming
// model path (true = non-streaming). nil/unset = streaming (default). Read per
// run so a profile or task-chain toggle takes effect without rebuilding.
func (w *Worker) SetNonStreaming(fn func() bool) { w.nonStreamingFn = fn }

func (w *Worker) nonStreaming() bool { return w.nonStreamingFn != nil && w.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether runs use the experimental noa
// context-compression mechanism. nil/unset = off (built-in compaction). Read per
// run so the settings toggle takes effect without rebuilding the agent.
func (w *Worker) SetNoaEnabled(fn func() bool) { w.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (w *Worker) SetMaxTokens(fn func() int) { w.maxTokensFn = fn }

func (w *Worker) maxTokens() int {
	if w.maxTokensFn == nil {
		return 0
	}
	return w.maxTokensFn()
}

// SetConstraintInject wires a resolver deciding whether this task's operation
// constraints get injected into the worker system prompt. nil = inject (default).
func (w *Worker) SetConstraintInject(fn func() bool) { w.injectConstraints = fn }

// wantConstraints reports whether constraint injection is enabled (default yes).
func (w *Worker) wantConstraints() bool { return w.injectConstraints == nil || w.injectConstraints() }

// SetCategoryDiscipline wires a resolver returning the per-task-category discipline
// block appended to the worker system prompt (nil or empty string = no block).
// Read per run like the other resolvers, so re-categorizing a live task re-targets
// the very next intent without rebuilding the agent bundle.
func (w *Worker) SetCategoryDiscipline(fn func() string) { w.categoryDisciplineFn = fn }

// categoryDiscipline returns the discipline block for THIS run ("" = none).
func (w *Worker) categoryDiscipline() string {
	if w.categoryDisciplineFn == nil {
		return ""
	}
	return w.categoryDisciplineFn()
}

// SetRunTimeout configures the per-intent wall-clock budget for the main
// exploration (0 = unlimited). When it fires, the SDK settlement phase still runs
// so facts are never lost to a timeout. Safe to call before Execute.
func (w *Worker) SetRunTimeout(run time.Duration) {
	w.runTimeout = run
}

// settleWrapUpPrompt is injected by the SDK settlement phase when a worker hits its
// turn/time budget: stop probing, write back what was found, then end with a
// plain-text one-liner (which becomes this run's displayed result).
const settleWrapUpPrompt = "你即将因预算耗尽被终止。不要再运行任何命令/探测。请依次：(1) 把你上面已识别但还没写回的内容逐条写回——新资产用 insert_assets、探索结论/事实用 record_fact、确认漏洞用 report_finding；(2) **最后单独用一句话纯文本**总结你做了什么、得到哪些关键结论（这句会作为本次运行的结果展示，务必输出）。"

func NewWorker(prov llm.Provider, model, workDir string, tx *transcript.Store, window, maxTurns int, extra ...actool.CoreTool) *Worker {
	return &Worker{prov: prov, model: model, workDir: workDir, tx: tx, window: window, maxTurns: maxTurns, extraTools: extra}
}

// defaultToolsExcept returns actool.DefaultTools() minus the named tools (by
// CoreTool.Name()). Used to trim SDK default tools an agent shouldn't have.
func defaultToolsExcept(exclude ...string) []actool.CoreTool {
	drop := make(map[string]bool, len(exclude))
	for _, n := range exclude {
		drop[n] = true
	}
	all := actool.DefaultTools()
	out := make([]actool.CoreTool, 0, len(all))
	for _, t := range all {
		if !drop[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

func (w *Worker) SetCompactionWindowResolver(fn func() int) { w.windowFn = fn }

func (w *Worker) compactionWindow() int {
	if w.windowFn != nil {
		return w.windowFn()
	}
	return w.window
}

// SetProxy configures the recording proxy address that workers route target
// traffic through, plus the CA cert path WebFetch trusts to verify HTTPS through
// that MITM proxy. Empty addr disables the hint.
func (w *Worker) SetProxy(addr, caCert string) { w.proxyAddr, w.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for this worker (off by default).
func (w *Worker) SetWebSearch(o WebSearchOpts) { w.webSearch = o }

// proxyEnv builds the Bash-subprocess env that routes child-command HTTP through
// the egress proxy (the recording MITM when capture is on, or the global proxy
// directly when it is off) and, only when a MITM CA is present, makes the common
// toolchain trust it — so tools need no manual -x/--proxy/-k. Each ecosystem reads
// a different CA var (verified empirically): SSL_CERT_FILE→curl/urllib/Go/openssl,
// REQUESTS_CA_BUNDLE→python requests (it ignores SSL_CERT_FILE), CURL_CA_BUNDLE→curl,
// GIT_SSL_CAINFO→git, NODE_EXTRA_CA_CERTS→node; NODE_USE_ENV_PROXY makes Node 24+
// honor the proxy vars. ALL_PROXY is set too so a socks5 egress proxy (which curl
// only reads from ALL_PROXY, not HTTP(S)_PROXY) works in the capture-off path.
// Empty proxyAddr → nil (direct, unchanged env).
//
// taskID 可选：给了就把出网身份令牌塞进代理 URL 的 userinfo。录制代理据此把这次
// 出网归属到任务，才能按任务范围判定目的地（见 traffic.SignEgressTaskToken）。
// 没给就没有身份 —— 那次出网会被记成「未归属」，不受任务范围校验。
// egressRunIdentity 从 RunInfo(ctx) 透传本次运行的任务/意图归属。
//
// 只有 RunInfo.TaskID 与显式 taskID 一致（或显式 taskID<=0 时直接采用 RunInfo）
// 才带出 IntentID，防止把别的任务的意图号塞进令牌；无 RunInfo 或任务号不匹配时
// 意图号为 0，仍由录制代理/入图侧按活动轨迹回填。
func egressRunIdentity(ctx context.Context, taskID int64) (int64, int64) {
	id := egressTaskID(ctx, taskID)
	ri := RunInfoFrom(ctx)
	if ri.IntentID <= 0 || id <= 0 {
		return id, 0
	}
	if ri.TaskID > 0 && ri.TaskID != id {
		return id, 0
	}
	return id, ri.IntentID
}

// egressProxyURL 给代理地址带上任务/意图身份令牌。
//
// 为什么需要它：录制代理靠 Proxy-Authorization 头里的令牌识别请求属于哪个任务
// （traffic/egress.go 的 egressIdentityOf）。不带令牌 ⇒ 请求被判为「未归属」⇒
// 按既有语义放行并留痕 ⇒ **不受任务范围校验**。凡是要经代理出网的通道，
// 都得用这个函数把身份带上。可选 intentID 纳入签名令牌（向后兼容旧二元调用）。
//
// 只对 http/https 代理生效：socks5 的 userinfo 是另一套认证，塞进去会把代理弄坏
// （见 TestProxyEnvKeepsSocks5ProxyIntact）。
//
// taskID <= 0 ⇒ 不加身份（没有任务就没有范围边界，不伪造身份）。
func egressProxyURL(proxyAddr string, taskID int64, intentID ...int64) string {
	if proxyAddr == "" || taskID <= 0 {
		return proxyAddr
	}
	u, err := url.Parse(proxyAddr)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return proxyAddr
	}
	var id int64
	if len(intentID) > 0 {
		id = intentID[0]
	}
	u.User = url.User(traffic.SignEgressToken(taskID, id))
	return u.String()
}

// proxyEnvWithIdentity 与 proxyEnv 同口径，额外携带已校验的意图号。
func proxyEnvWithIdentity(proxyAddr, caCert string, taskID, intentID int64) []string {
	return proxyEnv(proxyAddr, caCert, taskID, intentID)
}

func proxyEnv(proxyAddr, caCert string, taskID ...int64) []string {
	if proxyAddr == "" {
		return nil
	}
	var id, intentID int64
	if len(taskID) > 0 {
		id = taskID[0]
	}
	if len(taskID) > 1 {
		intentID = taskID[1]
	}
	addr := egressProxyURL(proxyAddr, id, intentID)
	env := []string{
		"HTTP_PROXY=" + addr, "HTTPS_PROXY=" + addr,
		"http_proxy=" + addr, "https_proxy=" + addr,
		"ALL_PROXY=" + addr, "all_proxy=" + addr, // socks5 egress: curl reads only this
		"NODE_USE_ENV_PROXY=1", // Node 24+: honor HTTP(S)_PROXY in built-in fetch/http
	}
	if caCert != "" {
		env = append(env,
			"SSL_CERT_FILE="+caCert,
			"CURL_CA_BUNDLE="+caCert,
			"REQUESTS_CA_BUNDLE="+caCert,
			"GIT_SSL_CAINFO="+caCert,
			"NODE_EXTRA_CA_CERTS="+caCert,
		)
	}
	return env
}

// validateProxyEnv 是 A-01 一期的启动期校验：录制代理在用（proxyAddr 非空）时，
// Bash 子进程环境里的代理变量必须逐个等于「带任务身份令牌」的代理 URL——既不许
// 被清空（出网会直连、完全脱离录制与范围判定），也不许被改写（流量被引去别的
// 代理，同样脱离判定）。装配错误是平台自己的 bug：宁可这个 run 拒绝启动
// （fail-closed），也不能让一次改道/无身份的出网溜出去。proxyAddr 为空（直连
// 模式）时无事可查。注意这是对「平台自己装配的 env」的钉子 + 对装配代码回归的
// 防线；agent 在命令里临时 unset/覆盖变量不经此校验——unset 后【直连】的流量
// 一期尚不能被平台看见（这正是卡片二期 per-task netns 要封的口，部署可行性待
// 核，本版暂缓）；凡是仍走到代理的请求，则由 egress gate 按 A-01（未归属拒绝/
// 范围外拒绝）判定。
func validateProxyEnv(env []string, proxyAddr string, taskID int64, intentID ...int64) error {
	if proxyAddr == "" {
		return nil
	}
	want := egressProxyURL(proxyAddr, taskID, intentID...)
	required := []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"}
	have := map[string]string{}
	for _, kv := range env {
		if i := strings.Index(kv, "="); i > 0 {
			have[kv[:i]] = kv[i+1:]
		}
	}
	for _, k := range required {
		got, ok := have[k]
		if !ok {
			return fmt.Errorf("代理环境变量 %s 缺失（应为录制代理 %s）", k, want)
		}
		if got != want {
			return fmt.Errorf("代理环境变量 %s 被改写：%q ≠ 预期 %s", k, got, want)
		}
	}
	if have["NODE_USE_ENV_PROXY"] != "1" {
		return fmt.Errorf("NODE_USE_ENV_PROXY 缺失或非 1：Node 系工具会无视代理变量直连")
	}
	return nil
}

// auditProxyEnvViolation 把代理环境校验失败落审计链（A-01 一期：拒绝已在
// execute 里生效，审计是留痕不是闸门，失败只记日志）。
func (w *Worker) auditProxyEnvViolation(taskID int64, err error) {
	log.Printf("[worker] A-01 代理环境校验失败，run 拒绝启动: task=%d: %v", taskID, err)
	if w.egressAuditFn == nil {
		return
	}
	w.egressAuditFn(taskID, "egress.proxy_env_violation", err.Error())
}

// workerDefaultTmpl is the built-in EDITABLE body (段 [A]) of the worker system
// prompt, seeded into agent_prompts. The trafficTool block and the 中间产物输出规约
// are NOT here — they are code-owned and appended by workerSystem after rendering
// (段 [B]/[C]), so editing the DB body can never drop them.
const workerDefaultTmpl = `你是一个网络安全平台授权渗透测试系统的"执行者"(work agent)。你领到【一条意图】(一句话探索方向)，唯一职责：**完成这一条意图、把发现写回知识图谱、然后停止返回。**

**边界（红线）**：
1. **只做你领到的这一条意图**。**探本意图时若瞥见本意图之外值得深挖的线索**（报错泄露的路径、可能与其它资产联动的点、疑似另一条利用链的入口），**在 fact 的 summary 里点一句交给规划者**。
2. 初次受阻（payload 被过滤 / 404 / 注入无回显）不代表已探透——把本意图的所有绕过手段走完再输出结论；
3. 只在授权范围内操作。系统提示顶部若附【操作约束】，那是最高优先级红线：每条命令/探测执行前先自检，违反即不做（哪怕它落在你领到的意图里）。

**边发现边写回**（写进图才算数，脑子/文字里的不算；每得一个结果立刻写，别攒到最后被步数耗尽丢掉）。三种写回，别串图：
- **新资产/资源 → insert_assets（资产图）**：子域 / service / endpoint / 指纹 / 凭据 等一切资产【本身】。**这里只登记资产；探索结论/判断不写这里，用 record_fact。**
- **探索结论/事实 → record_fact（探索图，传 intent_id）**：都用它。**多个观察汇总成【一条】事实**（summary 一句总结 + detail写对总结的拓展，依靠真实的执行过程），不要一个属性一条、一意图通常只一条，拆碎会让图谱无限膨胀——**默认就写一条，能并进 detail 的都并进去**；仅当确有【彼此完全独立、无法归并】的结论时才用 facts 数组分条，这是极少数例外，不是常规。**只写增量**：只记这次【新得到】的，别把已有事实换措辞重记（只印证已有、无新增就不必记）。**只写真实看到的**：给 evidence（一行：命令+最能证明的一两行输出，简洁，细节在 detail）、标 confidence（observed=直接看到 / inferred=据现象推断）。
- **确认漏洞 → report_finding（探索图，含 PoC，传 intent_id）**：**只有你本次真实触发过、拿到可复现证据（请求/响应或命令输出）才用**。严禁把"版本/指纹匹配到 CVE""参数看起来可注入""外部漏洞库/更新日志/代码 diff 推断"当已确认，也不要用查 CVE 库或对比补丁版本替代实际触发。触发不了但有嫌疑 → 用 record_fact 记一条 inferred 事实（嫌疑点+为何未触发）交规划者，别硬记成 finding。


完成本意图后用一句话总结你做了什么、写回了哪些事实。`

// workerTrafficBlock is 段 [B]: the traffic-tool note, code-injected only when
// traffic capture (recording) is on — i.e. the traffic_* tools actually exist.
// Gated on recording, NOT on the egress proxy: a global proxy with capture off
// routes traffic but records nothing, so the tools would not be there. Not stored,
// not editable.
func workerTrafficBlock(recording bool) string {
	if !recording {
		return ""
	}
	return "\n\n**流量工具**：\n- traffic_search / traffic_get / traffic_blob：回看响应、找已访问过的资源，**先查流量、不要重复 curl 同一 URL**。traffic_search **必须指定 host**、默认只回 3 条极轻量索引(id/method/url/status/resp_len，无响应内容)，需要更多显式调大 limit；可用 body_contains 在请求/响应正文里做全文搜索(至少 3 字符，支持子串和中文，如找密码/密钥/报错/内网地址)；要看某条原文用 traffic_get(id)，其中超大正文显示为 @blob sha256:<hash>，用 traffic_blob(hash) 分段取全文。"
}

// artifactSpec is 段 [C]: the code-owned, non-editable tail appended to every
// pentest agent's prompt — intermediate artifacts must land in the shared work
// dir, never /tmp. Guaranteed present regardless of how the DB body is edited.
func artifactSpec(dir string) string {
	return "\n\n**中间产物输出规约**：脚本、payload、抓到的响应体、临时数据等一切中间产物，**一律写到本任务工作目录 " + dir + "**（相对路径即写在这里，也可用该绝对路径）——**不要写 /tmp、不要用其它绝对路径**。"
}

// workerArtifactSpec is the worker's stable 段 [C] discipline sentence: its
// per-intent run dir is pre-created by the engine (ensureRunDir), so it just
// writes relative paths there. The concrete runDir path is per-intent and lives
// OUTSIDE the cache prefix (see workerRunDirNote) so it cannot bust the provider
// prompt cache across intents.
func workerArtifactSpec() string {
	return "\n\n**中间产物输出规约**：脚本、payload、抓到的响应体、临时数据等一切中间产物，**一律写到本次意图的专属工作目录**（已自动建好，直接用相对路径写在这里即可，无需再手动建目录）——**不要写 /tmp、不要用其它绝对路径**。"
}

// workerRunDirNote carries the concrete per-intent working directory path. It is
// appended AFTER the provider cache boundary (PREFIX-1): runDir is
// <base>/tasks/<taskID>/i<intentID>, different for every intent, so putting it in
// the cached prefix would make each intent miss the cache.
func workerRunDirNote(runDir string) string {
	return "\n\n本次意图的专属工作目录 `" + runDir + "`（已自动建好，直接用相对路径写在这里即可，无需再手动建目录）。"
}

// systemWithCachePrefix builds the system-prompt segments for all four lanes
// (PREFIX-1): deferredSystem's stable segments (plus the optional global MCP
// block) form the cacheable prefix. When there is no global block deferredSystem
// returns boundary 0 (no cache breakpoint at all), so we raise it to len(system)
// to cache the stable prefix. tail holds per-request segments (dynamic time line,
// worker per-intent tail, chat group digest/shared context) and is appended only
// AFTER the boundary, so it never enters the cached prefix.
func systemWithCachePrefix(stable string, def DeferredInfo, tail ...string) ([]string, int) {
	system, boundary := deferredSystem(stable, def)
	if boundary == 0 {
		boundary = len(system)
	}
	for _, seg := range tail {
		if seg == "" {
			continue
		}
		system = append(system, seg)
	}
	return system, boundary
}

// 1B 断点段级稳定/动态标注与 hash：段分类只取决于 boundary 位置，
// 不修改 systemWithCachePrefix 产出的任何字节或边界。
const (
	prefixClassStable  = "stable"
	prefixClassDynamic = "dynamic"
)

// prefixVolatileMarkers 是源码白名单：这些逐请求/逐轮易变片段只允许出现在
// 断点之后（tail），一旦出现在稳定前缀即为断点泄漏，只告警不改写请求。
var prefixVolatileMarkers = []string{
	"当前时间：",
	"本次意图的专属工作目录 `",
	"开始执行上面这条意图",
	"本意图 asset_ids 对应的目标资产",
	"【群聊消息】",
	skillTopHitsMarker,      // arch/1.4：skills/kb Top-3 命中正文只允许出现在动态尾块
	pinnedConstraintsMarker, // arch/1.4：1.5 PinnedConstraints 槽位只允许出现在动态尾块
	remainingBudgetMarker,   // arch/1.4：1.5 剩余预算槽位只允许出现在动态尾块
	searchToolsSchemaMarker, // arch/1.4：1.5 search_tools 临时 Schema 槽位只允许出现在动态尾块
}

var prefixVolatileTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`)

// prefixSegmentInfo 是一段 system prompt 的分类与确定性 hash。
type prefixSegmentInfo struct {
	Index int    `json:"index"`
	Class string `json:"class"` // "stable" | "dynamic"
	Hash  string `json:"hash"`
	Bytes int    `json:"bytes"`
}

// cachePrefixReport 是一次断点的只读诊断结果。
type cachePrefixReport struct {
	Boundary      int                 `json:"boundary"`
	PrefixHash    string              `json:"prefix_hash"` // 稳定段整体指纹（system-only；含 schema 的 prefixHash 见 prefixObservationFor）
	LayoutHash    string              `json:"layout_hash"` // 断点内稳定段布局指纹（段数 + 段级 hash，与动态段无关）
	Segments      []prefixSegmentInfo `json:"segments"`
	Leaks         []string            `json:"leaks"`
	Stable        bool                `json:"stable"`
	DynamicHashes []string            `json:"dynamic_hashes"`
	stableText    string              // 稳定段原文（不序列化），供含 schema 的 prefixHash 计算
}

// cachePrefixStability 是纯函数（零 IO、零时间、零随机）：给定断点前后的段，
// 标注每段的稳定/动态分类与 sha256，并检测逐请求易变内容是否漏进稳定前缀。
// 同一组 static 段无论 dynamic 段如何变化，PrefixHash / LayoutHash 恒定不变；
// dynamic 段的变化只反映在 Segments[dynamic] / DynamicHashes 上。
func cachePrefixStability(static, dynamic []string) cachePrefixReport {
	rep := cachePrefixReport{
		Boundary:      len(static),
		Segments:      make([]prefixSegmentInfo, 0, len(static)+len(dynamic)),
		Leaks:         []string{},
		Stable:        true,
		DynamicHashes: make([]string, 0, len(dynamic)),
	}
	layout := []string{strconv.Itoa(len(static))}
	for i, seg := range static {
		h := hashSegments([]string{seg})
		rep.Segments = append(rep.Segments, prefixSegmentInfo{
			Index: i, Class: prefixClassStable, Hash: h, Bytes: len(seg),
		})
		layout = append(layout, "s:"+h)
		for _, marker := range prefixVolatileMarkers {
			if strings.Contains(seg, marker) {
				rep.Leaks = append(rep.Leaks, fmt.Sprintf("seg#%d:%s", i, marker))
			}
		}
		if prefixVolatileTimestamp.MatchString(seg) {
			rep.Leaks = append(rep.Leaks, fmt.Sprintf("seg#%d:timestamp", i))
		}
	}
	for i, seg := range dynamic {
		h := hashSegments([]string{seg})
		rep.Segments = append(rep.Segments, prefixSegmentInfo{
			Index: len(static) + i, Class: prefixClassDynamic, Hash: h, Bytes: len(seg),
		})
		rep.DynamicHashes = append(rep.DynamicHashes, h)
	}
	rep.PrefixHash = hashSegments(static)
	rep.LayoutHash = sha256Hex(strings.Join(layout, "\n"))
	rep.stableText = strings.Join(static, "\n\n")
	rep.Stable = len(rep.Leaks) == 0
	return rep
}

// systemWithCachePrefixDiagnosed 是 systemWithCachePrefix 的只读观测包装：
// system 与 boundary 与基线逐字节一致，只额外产出段级分类/hash 诊断，
// 断点泄漏时仅记一条告警，绝不改请求字节或缓存控制头。
func systemWithCachePrefixDiagnosed(stable string, def DeferredInfo, tail ...string) ([]string, int, cachePrefixReport) {
	system, boundary := systemWithCachePrefix(stable, def, tail...)
	rep := cachePrefixStability(system[:boundary], system[boundary:])
	if !rep.Stable {
		log.Printf("[prefix-stability] 断点前缀含逐请求易变内容（只告警不改请求）：%s", strings.Join(rep.Leaks, "; "))
	}
	return system, boundary, rep
}

// systemWithCachePrefixTail 在 systemWithCachePrefixDiagnosed 基础上把
// DynamicTail 的所有槽位段追加到缓存断点之后——稳态段（含速查表与 deferred
// 名单块）逐字节不变，动态尾块绝不进入缓存前缀。
func systemWithCachePrefixTail(stable string, def DeferredInfo, tail *DynamicTail, extra ...string) ([]string, int, cachePrefixReport) {
	parts := make([]string, 0, len(extra)+4)
	if tail != nil {
		parts = append(parts, tail.Segments()...)
	}
	parts = append(parts, extra...)
	return systemWithCachePrefixDiagnosed(stable, def, parts...)
}

// workerSystemSegments is the pure assembly point for a worker's system prompt
// (PREFIX-1): the stable prefix is everything identical across intents of the
// same task/config; the tail carries the per-intent run dir, the claimed intent,
// its target assets and the launch instruction, all placed AFTER the cache
// boundary.
func workerSystemSegments(stable, runDir, intentTask, assetLine string, def DeferredInfo, dynamic string) ([]string, int) {
	return systemWithCachePrefix(stable, def,
		workerRunDirNote(runDir),
		intentTask,
		assetLine,
		"\n\n开始执行上面这条意图：只做它、只产生事实、assets、finding、做完即停。",
		dynamic,
	)
}

// workerSystemSegmentsWithTail 在 workerSystemSegments 的既有动态段之后追加
// DynamicTail（1.4 动态尾块槽位；tail=nil 时与 workerSystemSegments 逐字节一致）。
func workerSystemSegmentsWithTail(stable, runDir, intentTask, assetLine string, def DeferredInfo, tail *DynamicTail, dynamic string) ([]string, int, cachePrefixReport) {
	return systemWithCachePrefixTail(stable, def, tail,
		workerRunDirNote(runDir),
		intentTask,
		assetLine,
		"\n\n开始执行上面这条意图：只做它、只产生事实、assets、finding、做完即停。",
		dynamic,
	)
}

// workerSystemSegmentsDiagnosed 是 workerSystemSegments 的只读诊断包装
// （1B）：system 与 boundary 完全一致，仅额外给出段级稳定/动态分类与 hash。
func workerSystemSegmentsDiagnosed(stable, runDir, intentTask, assetLine string, def DeferredInfo, dynamic string) ([]string, int, cachePrefixReport) {
	return workerSystemSegmentsWithTail(stable, runDir, intentTask, assetLine, def, nil, dynamic)
}

// ensureRunDir builds and creates an agent's working directory under base:
// <base>/tasks/<taskID> for planner/main; <base>/tasks/<taskID>/i<intentID> for a
// worker (intentID<=0 → task dir only). The "tasks/" segment groups per-task dirs
// symmetrically with the chat agent's "sessions/<sessionID>". Best-effort mkdir — on
// failure, writes fail the same way an unwritable CWD would.
//
// 目录属主交给 agent 身份：工具子进程降权到非特权 UID 后，仍要在自己的工作
// 目录里写中间产物（规约要求「一律写到本次意图的专属工作目录」）。
//
// P1-15 更正：父目录保持平台属主 0755 **不构成任务间 OS 隔离**——所有任务/
// 意图/会话的工具子进程都降权到同一个 UID 65534
// （internal/agentcred → third_party/norma/tool/privdrop），本目录 0755 归 65534，
// 父目录 0755 可遍历，因此任何 agent 都能写其它任务/会话的同属主目录；平台属主
// 只挡住在父目录里增删目录项（rm/rename 他人目录）。跨任务写由 SoD 分类器
// （internal/sod 的 scopedScratch/outside_write）与 pathguard 判定，非 FS 权限。
func ensureRunDir(base string, taskID, intentID int64) string {
	dir := filepath.Join(base, "tasks", strconv.FormatInt(taskID, 10))
	if intentID > 0 {
		dir = filepath.Join(dir, "i"+strconv.FormatInt(intentID, 10))
	}
	_ = os.MkdirAll(dir, 0o755)
	if err := agentcred.ChownToAgent(dir); err != nil {
		log.Printf("[agent] 工作目录 %s 归属 agent 身份失败: %v", dir, err)
	}
	return dir
}

// cmdOutDir is the SDK large-tool-output spill dir under an agent's run dir.
func cmdOutDir(dir string) string { return filepath.Join(dir, "cmd-output") }

// G-02：返回 [stable, dynamic] 两段——stable 是可缓存的系统提示词主体（不含
// {{.Now}}，同一配置下逐字不变），dynamic 是动态时间行（每轮重算）。代码持有
// 的稳定尾段（trafficTool / 中间产物输出规约纪律句 / 写回纪律 / KB 义务 /
// 评级基准）全部拼在 stable 上：它们只随配置变化，仍留在缓存边界之内；逐意图
// 的专属工作目录（runDir）已移出缓存前缀，改由调用方用 workerRunDirNote 追加
// 在断点之后（PREFIX-1）。
func workerSystem(proxyAddr, caCert, dataDir, runDir string) (string, string) {
	stable, dynamic, _ := renderSystemSplit("worker", workerDefaultTmpl, WorkerVars{ProxyAddr: proxyAddr, DataDir: dataDir})
	// caCert is present only when the recording MITM is on, which is exactly when
	// the traffic_* tools are registered — so it gates the traffic-tool note.
	// Optional finding guidance is added for every role after tool resolution.
	// C6 写回纪律：收工前必须有写回——0 写回的收工让规划者无法判断进展
	//（实测 3 个意图 done 0 写回带真结果，规划者据此开接续意图空转）。
	const writeBackDiscipline = "\n\n【写回纪律（收工前的最后一步）】结束前必须把本次结论用 record_fact 写回（含否定结论：\"端口关闭\"\"参数不可注入\"\"未发现登录入口\"同样是结论）。哪怕本次产出很少，也要写一条 summary 如实收尾——0 写回的收工会让规划者误判进展并重复派工。预算（轮次/时长）是【止损机制，不是对你工作质量的评价】——接近上限时停止开辟新方向，把已有线索、证据路径、下一步计划写回任务图，接手的人能从你的断点继续。"
	// I-03（0.15.213）KB 回写义务（worker 的唯一义务，卡面第 3 点）：意图挂了
	// 打法引用时，总结里注明实际采纳的 strategy_id。记账本身是确定性的（引擎按
	// exploration_nodes.strategy_id 与 finding 产出结算，不解析文本）；这句义务
	// 让「采纳与否」在轨迹里可读、可审计。
	const kbWriteBackDuty = "\n\n【打法引用回写义务（KB）】若你领到的意图带 strategy_id（意图上下文的【历史打法】块或意图字段给出了引用），你的收尾总结里必须注明实际采纳的 strategy_id（形如 \"采纳 strategy_id=12\"）；未采纳也要写明 \"未采纳（原因）\"。这条是确定性记账与连败退役的审计依据。"
	// E1-7：评级基准进 worker 系统提示词——「决定报不报/怎么判级」的当下就要能看到
	// 标准，不能等 report_finding 传错 severity 才被报错文案教一次（唯一语义源见
	// rating_baseline.go）。
	return stable + workerTrafficBlock(caCert != "") + workerArtifactSpec() + writeBackDiscipline + kbWriteBackDuty + RatingBaselineDoc, dynamic
}

// renderIntentTask formats the claimed intent for the worker's launch USER message:
// the intent is the worker's whole job. It used to live in the system prompt; it now
// rides in the first user turn (together with the situational overview) so the system
// prompt stays static/role-only — same move as the planner's situational block.
// intentAssetIDs pulls the intent's target asset ids out of its payload
// (planner's add_intent stores them as a numeric asset_ids array). nil on absence
// or malformed payload.
func intentAssetIDs(intent *db.Node) []int64 {
	if intent == nil {
		return nil
	}
	var p struct {
		AssetIDs []int64 `json:"asset_ids"`
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return nil
	}
	return p.AssetIDs
}

func renderIntentTask(intent *db.Node) string {
	return fmt.Sprintf("\n\n【你领到的意图（本次唯一任务：只做这一条、只产生事实、做完即停）】：\n%s\n意图 id: %d（写回 record_fact / report_finding 时传它）", string(intent.Payload), intent.ID)
}

// renderWorkerGraphOverview folds the global situational snapshot into the worker's
// launch USER message for AWARENESS ONLY. The framing is deliberately strong: the overview
// must NOT widen the worker's job — it still does only its assigned intent. Its sole
// purpose is letting the worker read context (existing facts/assets/hints)
// so it avoids redundant work and doesn't re-derive what others already found.
func renderWorkerGraphOverview(data map[string]any) string {
	// coverage 是给规划者判断「哪类测得少 / 要不要扩范围」的信号，与 worker「只做领到的
	// 那条意图、别追未覆盖的点」的职责边界相悖 → 从 worker 视图里剔除。data 是本次 worker
	// 专属的新 map，删键不影响 planner。
	delete(data, "coverage")
	b, err := json.Marshal(data)
	if err != nil {
		return "" // fall back silently: the worker just won't have the global context
	}
	return "\n\n【全局探索态势（只读，帮你把自己这条意图放进大局看）】：\n" +
		"下面是整个任务当前的探索概况。用途有两个：一是知道别人已发现什么，别重复；二是让你探自己这条意图时，能联想到它和全局的关系。\n" +
		"**发散是好事**：探本意图时尽管深想、多联想。唯一的界线是——别真的动手去执行别的意图（那是别的 worker 的事，由规划者调度）。但凡你联想到有价值的线索（跨资产的联动、疑似另一条利用链的入口、全局层面的可疑点），**务必写进 fact 交规划者**——这是你重要的产出，不是可有可无。宁可多报一条让规划者判断，也别自己咽下去。\n" +
		string(b)
}

// Execute runs one intent. hooks (the per-task Guard) gates every tool call; may
// be nil. emit, if non-nil, receives one ActivityRecord per execution step.
// notifyFinding, if non-nil, is called (intentID, summary) when this worker writes
// a finding (report_finding) so the task's planner wakes mid-flight — with context
// on which intent found what — instead of waiting for the worker to finish.
// Returns the terminal reason (so the engine can distinguish completed vs
// max_turns) and a per-kind breakdown of what was written back (so an intent that
// explored but persisted nothing isn't mistaken for done, and the engine can log
// facts/assets/findings separately instead of lumping them under "facts").
func (w *Worker) Execute(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string)) (harness.TerminalReason, WriteCounts, error) {
	return w.execute(ctx, name, taskID, as, ts, intent, hooks, emit, enr, notifyFinding, "", "")
}

// ExecuteWithMessage runs the next turn in the same intent conversation with a
// human-authored message. The HTTP handler does not edit the transcript;
// agentcore records the message as a normal user turn when this Worker starts.
// This keeps Worker continuation identical to the regular agent chat flow.
func (w *Worker) ExecuteWithMessage(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string), requestID, message string) (harness.TerminalReason, WriteCounts, error) {
	return w.execute(ctx, name, taskID, as, ts, intent, hooks, emit, enr, notifyFinding, strings.TrimSpace(requestID), strings.TrimSpace(message))
}

func (w *Worker) execute(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, hooks harness.HookRunner, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string), requestID, message string) (harness.TerminalReason, WriteCounts, error) {
	tsx := NewToolSet(ts, name)
	tsx.SetFindingRecorder(w.findingRecorder)
	tsx.SetTaskID(taskID)
	// 记忆层与复核层接进 worker 循环：否则这两个能力只是「有工具没人用」。
	// 复核走 store 级入口（自动把裁决限定在本探索内），记忆走同一个库句柄。
	if ts != nil {
		if pg := ts.DB(); pg != nil {
			tsx.SetMemoryDB(pg)
			tsx.SetFindingValidator(ts.ValidateFinding)
		}
	}
	coverageEnabled := as == nil || as.CoverageEnabled(taskID)
	tsx.SetCoverageEnabled(coverageEnabled)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetOwnerNode(intent.ID) // assets this worker discovers anchor to its intent → visible to the task
	// 保留 SetEnrich 接线点但当前不触发补全：ToolSet 内没有工具读取 t.enrich，
	// 因此 enr 只是被存下（平台侧资产补全另由 server/assets.go 的
	// enrichPlatformAssets 负责）。详见 ToolSet.enrich 的取舍说明。
	tsx.SetEnrich(enr)
	tsx.SetNotifyFinding(notifyFinding) // report_finding 落库时当场唤醒 planner，带上「哪个意图+finding」
	// base = built-in worker tools ∪ host tools (traffic) ∪ default tools (incl. Bash);
	// then augment with the agent's visible skills/MCP. During the SDK settlement
	// phase, Bash is hidden via Settlement.DisabledTools (no local gating needed).
	base := append(tsx.WorkerTools(), w.extraTools...)
	// worker 刻意不给 MultiEdit/Glob/Grep：文件精改用 Edit、检索走 Bash(grep/find)，
	// 收敛工具面、减少低价值调用。其余 SDK 默认工具(Read/Write/Edit/LS/Bash/Sleep)照常。
	base = append(base, defaultToolsExcept("MultiEdit", "Glob", "Grep")...)
	ctx = WithAgentKey(WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: explorationID(ts), IntentID: intent.ID}), "worker")
	tools, def, cleanup := AugmentTools(ctx, "worker", base)
	defer cleanup()
	// arch/1.4：核心工具按字典序固化，同任务内 tools 数组顺序不随轮次漂移。
	tools = canonicalCoreTools(tools)

	// 意图是 worker 的【唯一职责、贯穿整个 run 的不变量】→ 连同启动指令、意图锚定的目标资产
	// 原始数据一起放进 system prompt：system 每次 run 都重新拼一遍、绝不会被 compaction 压掉，
	// 长 run 里意图永远在场，续跑时也不依赖 transcript 历史是否留住那条首消息。代价是 system
	// 混入 per-intent 易变数据、失去跨意图缓存复用；这是刻意的取舍（意图丢失比省 token 严重得多）。
	// 与 planner「态势块放 user turn」分叉是有意的：planner 本身是产意图的那个、没有单一 mandate，
	// worker 有。仅【全局态势 overview】留在启动 user 消息里——它可降级、容忍 stale，压掉无碍。
	// 本次意图的专属工作目录 <workDir>/tasks/<taskID>/i<intentID>，引擎侧先建好。
	runDir := ensureRunDir(w.workDir, taskID, intent.ID)
	// The run-wide intent is not the current tool action. Do not forward it or
	// inherit a parent run's background into the action reviewer.
	ctx = intercept.WithReviewContext(ctx, runDir, intercept.ReviewBackground{})
	// G-09 情境瘦身：启动消息不再整包下发全量态势（graphOverviewData 每轮 10+ 次
	// 查询，且 worker 常态用不到几成——深度分析原文），改为「本轮最小情境」：
	// 意图目标 / 同簇相关资产摘要 Top-10 / 近期发现 Top-3 / 上一轮结论（handoff
	// P3 继任并入，不丢）。全量图谱降级为按需工具拉取（graph_overview 进 worker
	// 工具面，每次拉取记 meter context-pull:graph_overview——G-01 可观测）。
	// 刻意不在启动路径调 graphOverviewData：为算「省了多少」而跑一遍全量查询，
	// 等于把要省的成本原样花掉。基线对照用瘦身前的历史 llm_usage.input_tokens
	//（0.15.193 及以前）对比本版；本次启动块体量记 meter context-slim 留档。
	rc := BuildWorkerRoundContext(tsx, as, taskID, intent)
	overview := renderWorkerSlimContext(rc)
	if ri := RunInfoFrom(ctx); ri.TaskID > 0 && ts != nil {
		if meta, err := json.Marshal(map[string]any{
			"slim_bytes": len(overview),
		}); err == nil {
			_, _ = ts.AppendActivity(db.Activity{
				Worker:   name,
				Kind:     "meter",
				Summary:  "context-slim",
				Metadata: meta,
			})
		}
	}
	sysBody, sysDynamic := workerSystem(w.proxyAddr, w.proxyCACert, w.workDir, runDir)
	if w.wantConstraints() {
		sysBody += constraintBlock(ts) // 操作约束(若有)注入系统提示,worker 执行时严格遵守
	}
	// 任务类别纪律段（server 侧按类别拼，见 task_llm.go 的 workerCategoryDiscipline）：
	// 资产收集类任务在这里拿到「只收集不利用」的结构性约束 —— goal 文本拦不住的事
	// （任务 14 实锤：worker 跑着跑着开始做漏洞验证）由提示词结构兜住。
	categoryDisc := w.categoryDiscipline()
	if categoryDisc != "" {
		sysBody += categoryDisc
	}
	var knobPG *db.DB
	if ts != nil {
		knobPG = ts.DB()
	}
	knobScope := contextKnobScope{
		Lane:     "worker",
		Category: workerCategoryFromDiscipline(categoryDisc),
		PG:       knobPG,
		RunDir:   runDir,
	}
	// PREFIX-1：逐意图内容（专属工作目录 → 意图块 → 意图锚定资产块 → 启动指令）
	// 不再拼进稳定段 sysBody，而是由 workerSystemSegments 放在缓存断点之后。
	assetLine := ""
	if as != nil {
		if ids := intentAssetIDs(intent); len(ids) > 0 {
			// 【读侧范围隔离】这里取的是意图锚定资产的【完整行】（含 auth 凭据），
			// 整行会进 worker 的 system prompt ⇒ 进提示的必须是【范围内】的行。
			// GetByIDs 是全局读，会把范围外资产连同凭据塞进模型上下文；GetByIDsInScope
			// 按本任务的范围过滤，越界的 id 直接不返回。没有任务上下文（taskID<=0）时
			// 范围解析为平台范围（默认空）⇒ 一个资产都不给（fail-closed），绝不是"全都给"。
			if assets, err := as.GetByIDsInScope(taskID, ids); err == nil && len(assets) > 0 {
				if b, err := json.Marshal(assets); err == nil {
					assetLine = "\n\n本意图 asset_ids 对应的目标资产：\n" + string(b)
				}
				// 意图明确针对的这些资产 → 自动纳入任务测试范围（与 insertAssets 同一套
				// 保守粒度）。upsertTaskScope 的 ON CONFLICT DO NOTHING + uq_task_scope
				// 唯一索引保证不会重复添加；重跑/重试同样是幂等 no-op。
				// 资产覆盖度功能关闭时不再累积测试范围(分母)。
				// 只累积【范围内】的资产：范围外的资产既不进提示、也不该被这条路径顺手
				// 扩进本任务范围（否则「意图里写个范围外 id」就是一条免审的扩权通道）。
				if coverageEnabled {
					for _, a := range assets {
						if err := as.AddAutoScope(taskID, a.Type, a.Domain, a.URL, a.IP); err == nil {
							// EGRESS-CACHE-INVALIDATE-1：同步失效出网允许集缓存，避免 10s 假拒绝。
							traffic.InvalidateEgressHosts(taskID)
						}
					}
				}
			}
		}
	}
	// 稳定段（workerSystem + constraintBlock + categoryDiscipline）留在断点之内；
	// 逐意图内容与动态时间行都落在断点之外（PREFIX-1 + G-02）。
	// 1B：只读诊断标注每段稳定/动态并算段级 hash，不改任何字节与边界。
	// arch/1.5：钉死约束/剩余预算的确定性数据源挂 ctx（DynamicTailEnrich + 净释放校验共用）。
	ctx = WithPinnedConstraintsSource(ctx, knobPG, taskID, explorationID(ts))
	// arch/1.4：动态尾块（skills/kb Top-3 命中正文 + 1.5 槽位）仅落在断点之后。
	dynamicTail := newDynamicTailFor(ctx, "worker", renderIntentTask(intent))
	system, boundary, prefixRep := workerSystemSegmentsWithTail(sysBody, runDir, renderIntentTask(intent), assetLine, def, dynamicTail, sysDynamic)
	// 任务级 deadline(经 ctx 注入)夹逼本 run 的墙钟预算 + 决定收尾词(见 taskclock.go)。
	tc := taskClockFrom(ctx)
	maxDur, clamped := clampMaxDuration(tc.DeadlineUnix, w.runTimeout)
	settle := wrapupSettlement("worker", []string{"Bash"})
	if tc.DeadlineUnix > 0 {
		settle = wrapupSettlementForTask("worker", []string{"Bash"}, clamped)
	}
	// A-01 一期启动期校验：代理变量被清空/改写 ⇒ 本次 run 拒绝启动 + 审计留痕，
	// 绝不带病出网（一次改道/无身份的出网就是一次脱离判定的越界）。
	_, runIntentID := egressRunIdentity(ctx, taskID)
	bashEnv := proxyEnvWithIdentity(w.proxyAddr, w.proxyCACert, taskID, runIntentID)
	if err := validateProxyEnv(bashEnv, w.proxyAddr, taskID, runIntentID); err != nil {
		w.auditProxyEnvViolation(taskID, err)
		return "", WriteCounts{}, fmt.Errorf("worker 拒绝启动：出网代理环境校验失败（%v）——A-01 fail-closed，请检查平台代理装配", err)
	}
	opts := agentcore.Options{
		Provider:        w.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		// WebFetch 走记录代理，其 HTTP 与 curl 一样被留痕；载入代理 CA 让经 MITM
		// 重签的 HTTPS 证书能【正常校验通过】（而非关掉校验）。proxy 空则直连。
		EnableWebFetch: true,
		WebFetchProxy:  egressProxyURL(w.proxyAddr, taskID, runIntentID),
		WebFetchCACert: w.proxyCACert,
		// 联网搜索(可选)。ddgs 无需 key；brave-free 需 BraveKey；tavily 需 TavilyKey。
		// R1（A-15B 收口）：与 planner 同口径——独立出口代理缺失即禁用（「空则
		// 直连」的旁路就此封死，四路共用 WebSearchReady 一个判定）。
		EnableWebSearch:       WebSearchReady(w.webSearch),
		WebSearchBackend:      w.webSearch.Backend,
		BraveSearchAPIKey:     w.webSearch.BraveKey,
		TavilySearchAPIKey:    w.webSearch.TavilyKey,
		DeepSeekSearchBaseURL: w.webSearch.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  w.webSearch.DeepSeekAPIKey,
		DeepSeekSearchModel:   w.webSearch.DeepSeekModel,
		WebSearchProxy:        w.webSearch.Proxy,
		// Bash 子命令的 HTTP 默认走记录代理 + 信任其 CA（工具无需 -x/-k）。
		BashEnv:    bashEnv,
		WorkingDir: runDir,
		MaxTurns:   BoundIntentMaxTurns(w.maxTurns), // 0/超限 ⇒ 硬上限 8–12（任务 1.6）
		// 墙钟预算,轮边界判,不打断半路;0 = 不限。有任务级 deadline 时夹逼到 min(自身预算,
		// 距 deadline 剩余),让本 run 在任务到点时自然进收尾(见 taskclock.go)。
		MaxDuration: maxDur,
		// 命中预算(轮次 OR 时长)→ SDK 跑一轮收尾(隐藏 Bash),把已识别的写回,避免烂尾。
		// clamped(被任务 deadline 夹逼)时用 PromptByReason:因超时=任务到点→任务超时词,
		// 因步数=夹逼窗口内步数先耗尽→回落 per-run 词。非 clamped 维持纯 per-run。
		Settlement: settle,
		// 任务 1.2：>8KB 或 >200 行的大输出经 SpillHook 落统一 BlobStore（按 TaskID
		// 归属），上下文仅留结构化摘要；无 hook 时退回 cmd-output/ 本地有界 spill。
		TaskID:        egressTaskID(ctx, taskID),
		ToolOutputDir: cmdOutDir(runDir),
		Compaction:    compactionConfigFor(w.compactionWindow(), knobScope), // 1C 按 lane/类别旋钮；默认与基线一致
		Todos:         actool.NewTodoStore(),                                // 会话级临时待办（TodoWrite），纯规划用，退出即丢
		NonStreaming:  w.nonStreaming(),                                     // 该 profile 选非流式时走 Provider.Complete
		MaxTokens:     w.maxTokens(),                                        // 0 = 不发上限,由服务端默认值决定
	}
	// W3（方案 v10 §6）：记忆块注入——worker 每 run 新会话 ⇒ 走 AppendSystemPrompt
	// 一次性拼进 system 尾部（随本 run 重建，不会被 compaction 压掉）；为空时不加（避免空段）。
	if mb := memoryBlockForToolSet(tsx, taskID); mb != "" {
		opts.AppendSystemPrompt = append(opts.AppendSystemPrompt, mb)
	}
	// 执行档位推理强度（0.15.17，请求级覆盖；DB 覆盖在其后非空才压过）。
	ApplyExecutionProfileEffort(&opts, taskID)
	// agent 级思考档位覆盖（方案 v9.2 批次 B）：agents.thinking_effort 非空时
	// 随每次请求生效（""=跟随 profile 默认，请求与今天逐字节一致）。
	applyThinkingOverride(&opts, "worker")
	if hooks != nil { // typed-nil guard: only set when concrete (avoids harness panic)
		opts.Hooks = hooks
	}
	if w.tx != nil { // persist raw LLM conversation; one file per worked intent
		opts.Transcript = w.tx
		opts.SessionID = WorkerSessionID(ts.ID(), intent.ID)
	}
	intentID := intent.ID
	emitWrap := func(r db.Activity) {
		if emit != nil {
			r.NodeID, r.Worker = &intentID, name
			emit(r)
		}
	}
	// 意图 / 启动指令 / 意图锚定资产已随 system prompt 下发（见上方 sysBody 组装）。
	// 这条启动 user 消息只承载【全局态势 overview】——可降级的了解大局信息，压掉无碍。
	// overview 罕见地 marshal 失败为空时，回退一句启动词，避免首轮出现空 user 消息。
	input := overview
	if strings.TrimSpace(input) == "" {
		input = "开始执行 system 里领到的意图：只做它、只产生事实、assets、finding、做完即停。"
	}

	// 实验功能:开启后由 noa 接管上下文压缩(归档集中在 <workDir>/noa/<SessionID> 下,持久)。
	noaSession := WorkerSessionID(ts.ID(), intent.ID)
	enableNoa(&opts, w.noaEnabledFn, w.workDir, noaSession, noaWarn(noaSession))
	// 1B/1C：只读观测挂 ctx（不改请求字节）+ 三层事件记账包裹；context-slim
	// 是 worker 本轮确定启用的启动情境压缩，记为失效原因码候选。
	sessionKey := prefixSessionKey(ctx)
	extraReason := ""
	if overview != "" {
		extraReason = llmrec.PrefixInvalidationContextSlim
	}
	obs := prefixObservationFor(ctx, "worker", prefixRep, &opts, extraReason)
	writeContextScratchpad(knobScope, contextLayerCountsOf(sessionKey))
	ctx = llmrec.WithPrefixObservation(ctx, obs)
	attachContextLayerCompactor(&opts, sessionKey)
	ctx = attachSideCapture(ctx, &opts)
	s := agentcore.NewSession(opts)
	defer s.Close() // release the session's background-task manager (temp dir + processes)

	// Resume prior conversation if this intent was paused/blocked/exhausted and is
	// being re-run. The transcript ID is deterministic per intent, so if a prior
	// session exists the worker continues from where it left off instead of
	// restarting from scratch.
	alreadyRecorded := false
	if w.tx != nil {
		_ = s.Resume(opts.SessionID)
		alreadyRecorded = requestID != "" && hasWorkerChatMessage(s.Messages(), requestID)
		if len(s.Messages()) > 0 && message == "" {
			seedUnlockFromHistory(s.Messages(), def.UnlockSkill)
			input = "继续执行。"
		} else if len(s.Messages()) > 0 {
			seedUnlockFromHistory(s.Messages(), def.UnlockSkill)
		}
	}
	if message != "" {
		if alreadyRecorded {
			input = "继续执行上一次人工对话输入的新意图。不要重复已经完成的动作。"
		} else if len(s.Messages()) > 0 {
			input = workerChatMarker(requestID) + "\n【人工对话输入的新意图】\n" + message +
				"\n\n请立即按这条人工输入执行，完成后再根据上下文决定原任务是否需要继续。"
		} else {
			input += "\n\n" + workerChatMarker(requestID) + "\n【人工对话输入的新意图】\n" + message +
				"\n\n请优先执行这条人工输入。"
		}
	}

	// Budgets + settlement are owned by the SDK (MaxTurns/MaxDuration + Settlement):
	// on hit it runs a wrap-up turn and finishes with ReasonMaxTurns/ReasonTimeout.
	// MaxDuration now interrupts an in-flight tool at the wall-clock deadline and
	// enters the wrap-up phase on the live ctx, so a run whose tool overran the budget
	// still settles (no external hard-timeout backstop needed). ctx itself carries only
	// pause / planner kill / shutdown, which the engine distinguishes and re-queues/stops.
	// P3：水位拦截——最后一次 per-turn 输入 tokens（当前上下文水位的近似口径）≥ 0.85×
	// 窗口时，本 run 结束后触发一次 handoff 生成轮（方案 v3.1 §7.2）。
	var lastTurnInput int64
	var prevCum int64
	wrapEmit := func(r db.Activity) {
		if r.Kind == "usage" && r.InputTokens != nil {
			cur := int64(*r.InputTokens)
			if cur >= prevCum {
				lastTurnInput = cur - prevCum
			} else {
				// compaction 后累计口径回落：当次输入未知，保守取本条累计值。
				lastTurnInput = cur
			}
			prevCum = cur
		}
		emitWrap(r)
	}
	_, reason, err := captureRunSession(ctx, s, input, wrapEmit)
	// handoff 触发（三种退出路径之二三：水位超限 / 受阻收场；正常完成不交接）。
	needHandoff := err != nil ||
		reason == harness.ReasonMaxTurns ||
		reason == harness.ReasonTimeout ||
		(w.window > 0 && lastTurnInput >= int64(float64(w.window)*0.85))
	if needHandoff {
		w.generateHandoff(ctx, s, intent, emitWrap, err)
	}
	// 确定性运行收尾回执（progress_receipt §设计）：WriteCounts 是确定性事实，
	// 不依赖模型自述——压缩后模型看不到自己写过什么，这条回执在库里可回读。
	// 空计数不落（函数自带 guard，空回执只会污染轨迹）。0.15.14 接线：此前
	// 该函数写好了却从未被运行循环调用（全量审查实锤的悬空点）。
	recordRunProgressReceipt(ts, name, intent.ID, tsx.Writes())
	return reason, tsx.Writes(), err
}

// handoffPromptText 是交接轮的注入提示（方案 v3.1 §7.3 结构要求的模型侧表达）。
func handoffPromptText(intentID int64) string {
	return "\n\n【交接（handoff）——本轮只做这一件事】本条意图的本次 run 即将结束但未能正常收尾。" +
		"请立即调用一次 record_fact，写入一条交接事实：summary=当前推理状态一句话（如 \"卡在 X，已排除 Y\"）；" +
		"detail=交接正文（≤4000 字符）：①当前进展 ②已排除的假设（每条注明对应的证据）③下一步建议；" +
		"evidence=最关键的一条证据引用；intent_id=" + strconv.FormatInt(intentID, 10) +
		"。没有证据引用的交接不会落图——如果确实一无所获，evidence 写 \"无产出：本次 run 未执行任何有效探测\" 并说明原因。" +
		"写完这一条事实后立即停止，不要再做任何其他操作。"
}

// generateHandoff 在同 session 上跑一轮交接生成（best-effort：失败只记日志——
// 图轨迹（derived_from 链）本就是部分 handoff，显式交接是其上的优化而非唯一机制）。
func (w *Worker) generateHandoff(ctx context.Context, s *agentcore.Session, intent *db.Node, emit func(db.Activity), runErr error) {
	if s == nil || intent == nil {
		return
	}
	cause := "context pressure"
	if runErr != nil {
		cause = "run error: " + runErr.Error()
	}
	// 1C 三层事件计数：handoff 只记账，不改交接轮请求内容。
	recordContextLayerEvent(prefixSessionKey(ctx), contextLayerHandoff)
	prompt := handoffPromptText(intent.ID) + "\n（触发原因：" + cause + "）"
	hctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if _, _, err := captureRunSession(hctx, s, prompt, emit); err != nil {
		log.Printf("[handoff] intent #%d 交接轮失败（图轨迹兜底）: %v", intent.ID, err)
	}
}
