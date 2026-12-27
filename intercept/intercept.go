// Package intercept implements the user-configurable tool-call interception layer.
// Rules are loaded from the database, cached in memory, and evaluated in priority
// order (highest first) on every PreToolUse event. Three actions are supported:
//
//   - allow: immediately permits the call, skipping lower-priority rules.
//   - deny:  blocks the call and returns a message to the model.
//   - ask:   blocks the call, creates an intercept_pending record, writes an
//     activity to the active conversation, then waits for the user to approve or
//     deny via the /api/intercept/pending/{id}/decide endpoint.
//
// The timeout behaviour is configurable at runtime via SetTimeoutConfig.
package intercept

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/shellcmd"
	"github.com/Autumn-27/artex/pathguard"
)

// ctxKey is the unexported context key type to avoid collisions.
type ctxKey int

// ConvIDKey stores the active conversation ID in a context.Context so the
// interceptor can associate "ask" pending records with the right conversation.
const ConvIDKey ctxKey = 0

// WithConvID returns a child context carrying convID.
func WithConvID(ctx context.Context, convID int64) context.Context {
	return context.WithValue(ctx, ConvIDKey, convID)
}

// ConvIDFromContext extracts the conversation ID (0 if absent).
func ConvIDFromContext(ctx context.Context) int64 {
	v, _ := ctx.Value(ConvIDKey).(int64)
	return v
}

// taskCtxKey is a separate unexported key type for task context values.
type taskCtxKey int

const (
	taskInfoCtxKey taskCtxKey = 1
	taskEmitCtxKey taskCtxKey = 2
)

// sodAgentKey 是 SoD agent_key 分量（agent.SodScopeAgentKey 的产物）。与展示用
// agentName 分开携带：审批 pending 行落库时优先用 sodAgentKey——执行器查「同类
// 放行」凭据按它逐字节匹配（E1-5）；展示/审计仍用 agentName。
type taskCtxInfo struct{ taskID, agentName, sodAgentKey string }

// WithTaskContext injects task metadata and an emit function into ctx so that
// HandleAsk can tag pending records and write intercept_request activities to
// the task's exploration stream (making them appear inline in session transcripts).
func WithTaskContext(ctx context.Context, taskID, agentName, sodAgentKey string, emit func(db.Activity)) context.Context {
	ctx = context.WithValue(ctx, taskInfoCtxKey, taskCtxInfo{taskID, agentName, sodAgentKey})
	if emit != nil {
		ctx = context.WithValue(ctx, taskEmitCtxKey, emit)
	}
	return ctx
}

func taskInfoFromCtx(ctx context.Context) (taskID, agentName, sodAgentKey string) {
	if v, ok := ctx.Value(taskInfoCtxKey).(taskCtxInfo); ok {
		return v.taskID, v.agentName, v.sodAgentKey
	}
	return "", "", ""
}

// pendingAgentName 选审批 pending 行落库的 agent 分量：有 SoD 口径键（worker 执行
// 体）用键——它与执行器查「同类放行」凭据的 agent_key 同源同值（E1-5）；没有键
// （会话侧等）退回展示名。
func pendingAgentName(agentName, sodAgentKey string) string {
	if sodAgentKey != "" {
		return sodAgentKey
	}
	return agentName
}

func taskEmitFromCtx(ctx context.Context) func(db.Activity) {
	f, _ := ctx.Value(taskEmitCtxKey).(func(db.Activity))
	return f
}

// compiledRule is an InterceptRule with the regex pre-compiled (nil for string rules).
type compiledRule struct {
	db.InterceptRule
	re *regexp.Regexp
}

// pendingManager tracks in-flight "ask" requests via per-request channels.
type pendingManager struct {
	mu sync.Mutex
	ch map[int64]chan bool
}

func newPendingManager() *pendingManager { return &pendingManager{ch: map[int64]chan bool{}} }

func (p *pendingManager) add(id int64) chan bool {
	ch := make(chan bool, 1)
	p.mu.Lock()
	p.ch[id] = ch
	p.mu.Unlock()
	return ch
}

func (p *pendingManager) resolve(id int64, allowed bool) {
	p.mu.Lock()
	ch, ok := p.ch[id]
	delete(p.ch, id)
	p.mu.Unlock()
	if ok {
		ch <- allowed
	}
}

func (p *pendingManager) remove(id int64) {
	p.mu.Lock()
	delete(p.ch, id)
	p.mu.Unlock()
}

// Reviewer runs the LLM fallback judge for one tool call and returns its verdict
// as a Decision (Action ∈ allow|ask|deny; empty Action means the reply could not
// be parsed). It is injected by the server layer so the intercept package stays
// free of any llm dependency. profileID == 0 means "use the active/default profile".
type Reviewer func(ctx context.Context, profileID int64, prompt string, input ReviewInput) (Decision, error)

// Interceptor loads intercept rules from the database and evaluates them on
// tool calls. It is safe for concurrent use.
type Interceptor struct {
	db           *db.DB
	mu           sync.RWMutex
	cached       []compiledRule  // sorted by priority DESC; nil means not loaded yet
	enabledTools map[string]bool // nil means not loaded yet
	pending      *pendingManager
	reviewer     Reviewer // nil = LLM fallback judge not wired
	// askListener 在 ask pending 行落库后异步触发（0.15.19 外部通道广播挂点，
	// 例：飞书桥把审批推到手机）。nil = 不广播。回调自行兜底：不得阻塞、不得
	// panic（拦截主链不为增值面买单）。
	askListener func(pendingID int64, convID int64, taskID, agentName, toolName string, input []byte, reason string)
	// failOpenWarnOnce 保证 Audit #42 的「存量 allow 未确认」警告每个进程只打
	// 一次（judgeConfig 在每次兜底裁决与 GET 时都会走这条路径）。
	failOpenWarnOnce sync.Once
	// epoch 是规则版本轮询闸（INTERCEPT-EPOCH-1）：外部直接改库时让缓存在
	// 节流窗口（1s）后失效。nil = 未装配（无数据源或纯单测）。
	epoch *ruleEpochGate
}

// SetAskListener 注册 ask pending 广播回调（0.15.19 外部通道；nil=卸载）。回调
// 在独立 goroutine 里跑：本方法只存指针。
func (i *Interceptor) SetAskListener(
	fn func(pendingID int64, convID int64, taskID, agentName, toolName string, input []byte, reason string),
) {
	i.mu.Lock()
	i.askListener = fn
	i.mu.Unlock()
}

// SetReviewer installs the LLM fallback judge callback. Passing nil disables it.
func (i *Interceptor) SetReviewer(r Reviewer) {
	i.mu.Lock()
	i.reviewer = r
	i.mu.Unlock()
}

// defaultEnabledTools is the hard-coded set of tools that enter the intercept
// rule system when no intercept_enabled_tools setting has been saved.
var defaultEnabledTools = []string{
	"Bash", "WebFetch", "web_search",
	"shell_open", "shell_send",
	"Write", "Edit", "MultiEdit",
}

// New creates an Interceptor backed by d. The rule cache is lazy-loaded on
// first use.
func New(d *db.DB) *Interceptor {
	i := &Interceptor{db: d, pending: newPendingManager()}
	i.migrateJudgeFailAction()
	if d != nil {
		// INTERCEPT-EPOCH-1：规则版本轮询（db 层 epoch 由触发器维护）。60s
		// ticker 保留兜底；这里负责把「外部改库」的可见延迟压到 ~1s。
		i.epoch = newRuleEpochGate(d.InterceptRuleEpoch)
		// A-08：防疲劳覆盖面在启动时显式留痕（阈值/窗口是可热改的可用性参数，
		// 这里打的是【当前值】，运行期以 settings 现读为准）。
		log.Printf("[intercept] 审批防疲劳覆盖三档来源（shortcircuit/rule/model），阈值 %d、窗口 %ds",
			i.getSettingInt(settingAskBurstThreshold, defaultAskBurstThreshold),
			i.getSettingInt(settingAskBurstWindowSecs, defaultAskBurstWindowSecs))
	}
	return i
}

// migrateJudgeFailAction 是 Audit #42 的启动期迁移检查：存量
// llm_judge_fail_action=allow 在 operator 显式确认前运行时按 deny 执行（不改库内
// 值），启动时记一条警告——是否保留 allow 由 operator 在「系统 → 命令拦截」页
// 带 confirm_fail_open=true 显式确认。
func (i *Interceptor) migrateJudgeFailAction() {
	if i.db == nil {
		return
	}
	stored, ok, _ := i.db.GetSetting(settingJudgeFailAction)
	confirmed, _, _ := i.db.GetSetting(settingJudgeFailOpenConfirmed)
	if _, unconfirmed := judgeFailActionEffective(stored, confirmed); ok && unconfirmed {
		i.warnUnconfirmedFailOpen()
	}
}

func (i *Interceptor) warnUnconfirmedFailOpen() {
	i.failOpenWarnOnce.Do(func() {
		log.Printf("[intercept] 警告：存量 llm_judge_fail_action=allow 未显式确认，按 Audit #42 运行时视为 deny；" +
			"如确需判官失败放行，请在拦截设置页带 confirm_fail_open=true 显式确认")
	})
}

// Invalidate clears the in-memory rule cache and the enabled-tools cache.
// The next call to Match or IsToolEnabled will reload from the database.
// Call this after any CRUD operation on rules or tool config.
func (i *Interceptor) Invalidate() {
	i.mu.Lock()
	i.cached = nil
	i.enabledTools = nil
	i.mu.Unlock()
}

// 规则版本轮询（INTERCEPT-EPOCH-1）的节奏。
const (
	// ruleEpochPollInterval 是每进程最短轮询间隔：1 秒最多读一次库。
	ruleEpochPollInterval = time.Second
	// ruleEpochReadTimeout 是单次读 epoch 的超时：库抖时不拖住工具调用主链。
	ruleEpochReadTimeout = 2 * time.Second
	// ruleEpochErrLogEvery 是读失败日志的限频：每秒一条会刷屏，1 分钟一条够定位。
	ruleEpochErrLogEvery = time.Minute
)

// ruleEpochGate 把「规则面版本」轮询限频成每进程每秒最多一次，并只在版本
// 变化时告诉调用方失效缓存。
//
// 两级锁：probe 用 TryLock 保证同一时刻只有一个探测在跑（已有探测则本次直接
// 跳过，不排队、不阻塞主链）；state 保护节流时间戳、已知版本与错误日志时间。
// read 与 now 可注入，纯单测不需要真库、不需要真等待。
type ruleEpochGate struct {
	read func(context.Context) (int64, error)
	now  func() time.Time

	probe sync.Mutex
	state sync.Mutex
	// 以下字段由 state 保护。
	last       time.Time // 上次探测时刻（节流基准）
	lastErrLog time.Time // 上次读失败日志时刻（限频）
	version    int64     // 最近一次成功读到的版本
	known      bool      // 是否已有一次成功读（失败不得清掉它）
}

func newRuleEpochGate(read func(context.Context) (int64, error)) *ruleEpochGate {
	return &ruleEpochGate{read: read, now: time.Now}
}

// refresh 探测一次版本；返回 true 表示调用方应失效缓存。
//
// 语义：
//   - 1 秒节流：距上次探测不足 1 秒直接跳过；
//   - 单飞：已有探测在跑（TryLock 失败）本次跳过，不排队；
//   - 读超时 2 秒；读失败保留旧缓存与已知版本，日志至少间隔 1 分钟；
//   - 首次成功读保守失效一次（缓存可能在本进程开始跟踪版本之前就已加载）；
//   - 版本变化才失效（同版本不失效，避免每秒重载规则）。
func (g *ruleEpochGate) refresh() bool {
	if g == nil || g.read == nil {
		return false
	}
	if !g.probe.TryLock() {
		return false
	}
	now := g.now()
	g.state.Lock()
	if !g.last.IsZero() && now.Sub(g.last) < ruleEpochPollInterval {
		g.state.Unlock()
		g.probe.Unlock()
		return false
	}
	g.last = now
	g.state.Unlock()

	// 探测期间持有 probe：并发调用者在 TryLock 处直接跳过。
	ctx, cancel := context.WithTimeout(context.Background(), ruleEpochReadTimeout)
	v, err := g.read(ctx)
	cancel()

	g.state.Lock()
	invalidate := false
	var logErr error
	switch {
	case err != nil:
		// 读失败：不动 version/known，旧缓存照用；日志限频。
		if g.lastErrLog.IsZero() || now.Sub(g.lastErrLog) >= ruleEpochErrLogEvery {
			g.lastErrLog = now
			logErr = err
		}
	case !g.known:
		g.known = true
		g.version = v
		invalidate = true
	case v != g.version:
		g.version = v
		invalidate = true
	}
	g.state.Unlock()
	g.probe.Unlock()
	if logErr != nil {
		log.Printf("[intercept] 规则版本轮询失败，沿用旧缓存: %v", logErr)
	}
	return invalidate
}

// refreshRuleEpoch 是 rules() / IsToolEnabled() 的入口钩子：版本变化才失效
// 缓存（Invalidate 在 gate 锁外调用）。nil gate = 未装配，空操作。
func (i *Interceptor) refreshRuleEpoch() {
	if i.epoch == nil {
		return
	}
	if i.epoch.refresh() {
		i.Invalidate()
	}
}

func (i *Interceptor) loadLocked() error {
	if i.db == nil {
		// 0.18.5（A6）：数据源不可用按读库失败处理并上抛——旧实现会 panic，
		// 或（吞错路径下）让 enabledTools 保持 nil 而被读成 false = 放行。
		return errors.New("拦截规则数据源未连接（fail-closed）")
	}
	rules, err := i.db.ListInterceptRules()
	if err != nil {
		return err
	}
	var out []compiledRule
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		cr := compiledRule{InterceptRule: r}
		if r.MatchType == "regex" {
			re, err := regexp.Compile(r.Pattern)
			if err != nil {
				// D-P2-11：非法正则不再 continue 静默丢弃该规则——跳过拦截规则
				// 等于这条策略静默失效（fail-open）。记日志并上抛，让
				// rules()/IsToolEnabled() 走与读库失败同一条 fail-closed 路径。
				log.Printf("[intercept][error] 规则 %q(id=%d) 正则非法，拒绝加载规则表（fail-closed）: %v",
					r.Name, r.ID, err)
				return fmt.Errorf("拦截规则 %q(id=%d) 正则非法（fail-closed）: %w", r.Name, r.ID, err)
			}
			cr.re = re
		}
		out = append(out, cr)
	}

	// Load enabled-tools set from settings, falling back to hard-coded defaults
	// only when the setting has never been saved.
	val, ok, err := i.db.GetSetting("intercept_enabled_tools")
	if err != nil {
		// D-P2-12：读设置失败不得吞错回落默认名单（那会让管理员已改的名单失效）。
		log.Printf("[intercept][error] 读取 intercept_enabled_tools 失败，拒绝加载规则表（fail-closed）: %v", err)
		return fmt.Errorf("读取 intercept_enabled_tools 失败（fail-closed）: %w", err)
	}
	enabled := make(map[string]bool)
	if !ok {
		for _, n := range defaultEnabledTools {
			enabled[n] = true
		}
	} else {
		var names []string
		if err := json.Unmarshal([]byte(val), &names); err != nil {
			// 已保存但内容非法：保持空名单（不回落默认名单），与 GetEnabledTools 一致。
			log.Printf("[intercept][warn] intercept_enabled_tools 内容非法 JSON，按空名单处理: %v", err)
		} else {
			for _, n := range names {
				enabled[n] = true
			}
		}
	}
	// 两项都加载成功才发布缓存，避免失败后留下半套缓存。
	i.cached = out
	i.enabledTools = enabled
	return nil
}

func (i *Interceptor) rules() ([]compiledRule, error) {
	i.refreshRuleEpoch()
	i.mu.RLock()
	if i.cached != nil {
		out := i.cached
		i.mu.RUnlock()
		return out, nil
	}
	i.mu.RUnlock()

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cached != nil {
		return i.cached, nil
	}
	if err := i.loadLocked(); err != nil {
		return nil, err
	}
	return i.cached, nil
}

// IsToolEnabled 报告该工具是否在 intercept_enabled_tools 名单内（决定是否进入
// 规则匹配路径）。用与 rules() 相同的双检锁。
//
// 0.18.5（A6）：读库失败必须上抛。旧实现 `_ = i.loadLocked()` 吞错后
// enabledTools 仍是 nil，nil map 读出 false ⇒ guard 把它当「不在名单内」直接
// 放行——DB 一抖，整套规则面静默失效、调用全部放行（fail-open）。
func (i *Interceptor) IsToolEnabled(name string) (bool, error) {
	i.refreshRuleEpoch()
	i.mu.RLock()
	if i.enabledTools != nil {
		v := i.enabledTools[name]
		i.mu.RUnlock()
		return v, nil
	}
	i.mu.RUnlock()

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.enabledTools == nil {
		if err := i.loadLocked(); err != nil {
			return false, err
		}
	}
	return i.enabledTools[name], nil
}

// GetEnabledTools returns the ordered list of tool names that are currently
// configured to enter the intercept rule system. When the setting has never been
// saved the hard-coded default list is returned.
func (i *Interceptor) GetEnabledTools() ([]string, error) {
	val, ok, err := i.db.GetSetting("intercept_enabled_tools")
	if err != nil {
		return nil, err
	}
	if !ok {
		out := make([]string, len(defaultEnabledTools))
		copy(out, defaultEnabledTools)
		return out, nil
	}
	var names []string
	if err := json.Unmarshal([]byte(val), &names); err != nil {
		return []string{}, nil
	}
	return names, nil
}

// SetEnabledTools persists the list of tool names that should enter the intercept
// rule system, then invalidates the cache so the next call picks up the new list.
func (i *Interceptor) SetEnabledTools(tools []string) error {
	b, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	if err := i.db.SetSetting("intercept_enabled_tools", string(b)); err != nil {
		return err
	}
	i.Invalidate()
	return nil
}

// Decision is the outcome of a successful rule match.
type Decision struct {
	ModelInput       json.RawMessage
	ModelInputDigest string
	ModelFallback    bool
	RuleName         string
	ConfigDigest     string
	ProfileID        int64
	Action           string // "allow" | "deny" | "ask"
	Message          string
	RuleID           int64
	TimeoutEnabled   bool
	TimeoutSeconds   int
	TimeoutAction    string // "deny" | "allow"
}

// --- LLM fallback judge ---

// Judge settings keys (stored in the settings KV table). See docs §3.
const (
	settingJudgeEnabled          = "llm_judge_enabled"
	settingJudgeProfileID        = "llm_judge_profile_id"
	settingJudgePrompt           = "llm_judge_prompt"
	settingJudgeTimeoutSecs      = "llm_judge_timeout_seconds"
	settingJudgeFailAction       = "llm_judge_fail_action"
	settingJudgeAskTimeoutSecs   = "llm_judge_ask_timeout_seconds"
	settingJudgeAskTimeoutAction = "llm_judge_ask_timeout_action"
	// settingJudgeFailOpenConfirmed 是 Audit #42 的放行确认标记：llm_judge_fail_action
	// 的存量 allow 值在 operator 显式确认（confirm_fail_open=true 写入一次）之前，
	// 运行时一律按 deny 执行——存量配置不能悄悄把判官失败默认带回 allow。
	settingJudgeFailOpenConfirmed = "llm_judge_fail_open_confirmed"
)

// Judge default values.
//
// FailAction 默认 deny：判官不可用（超时、报错、输出不可解析）时若回落 allow，
// 等于「审批形同虚设」—— 只要让判官失效就能绕过全部规则。管理员仍可在
// 「系统 → 命令拦截」里显式改成 allow / ask，那是有意的放宽。
//
// AskTimeoutSecs（SD-2，0.18.32）：300 → 60，与统一 ask 超时常量（server 包的
// askDefaultTimeoutSeconds）、DDL 默认（db/schema.sql 的 intercept_rules
// .timeout_seconds DEFAULT 60）同值。本卡只搬「等多久」，不改「批不批」——
// AskTimeoutAction 仍是 deny。存量把该键写成显式 300 的实例由启动期迁移改写
// （db/ask_timeout_migration.go）。
const (
	defaultJudgeTimeoutSecs      = 15
	defaultJudgeFailAction       = "deny"
	defaultJudgeAskTimeoutSecs   = 60
	defaultJudgeAskTimeoutAction = "deny"
)

// JudgeConfig is the resolved LLM-fallback-judge configuration. Prompt is always
// non-empty (falls back to DefaultJudgePrompt).
//
// Audit #42（0.15.74）：
//   - ConfirmFailOpen 是【写入口径】：把 fail_action 写成 allow 必须显式带
//     confirm_fail_open=true，否则拒绝写入；
//   - FailActionEffective / FailOpenUnconfirmed 是【读出口径】：存量 allow 在未
//     确认前运行时按 deny 执行，GET 返回生效值与未确认标记，UI 据此提示。
type JudgeConfig struct {
	Enabled             bool   `json:"enabled"`
	ProfileID           int64  `json:"profile_id"` // 0 = follow active/default
	Prompt              string `json:"prompt"`
	TimeoutSeconds      int    `json:"timeout_seconds"`
	FailAction          string `json:"fail_action"`                 // allow|ask|deny（运行时生效值）
	FailActionEffective string `json:"fail_action_effective"`       // 同 FailAction；显式给出便于 UI 区分存量与生效
	FailOpenUnconfirmed bool   `json:"fail_open_unconfirmed"`       // 存量 allow 未确认 → 运行时按 deny
	ConfirmFailOpen     bool   `json:"confirm_fail_open,omitempty"` // 仅写入：显式确认放行默认
	AskTimeoutSeconds   int    `json:"ask_timeout_seconds"`
	AskTimeoutAction    string `json:"ask_timeout_action"` // allow|deny
}

// ErrFailOpenConfirmRequired 是「把 fail_action 写成 allow 但没带显式确认」的
// 错误。API 层据此返回 400（而不是当 500 处理）。
var ErrFailOpenConfirmRequired = errors.New("fail_action=allow 需显式确认：请求需带 confirm_fail_open=true（Audit #42：存量配置不得悄悄恢复放行默认）")

// judgeFailActionEffective 把存量 fail_action 值换算成运行时生效值。
//
// Audit #42 口径：存量（或绕过 API 直接改库）的 allow 在确认标记缺失时按 deny
// 执行；deny/ask 不受影响；缺失或非法值回落默认（defaultJudgeFailAction=deny）。
// 抽成纯函数是为了能在没有数据库的环境里确定性地测这条锁死逻辑。
func judgeFailActionEffective(stored, confirmed string) (effective string, unconfirmed bool) {
	raw := judgeFailAction(stored)
	if raw == "allow" && strings.TrimSpace(confirmed) != "1" {
		return defaultJudgeFailAction, true
	}
	return raw, false
}

// judgeFailAction 解析 llm_judge_fail_action：缺失或非法值回落到
// defaultJudgeFailAction。
//
// 抽成纯函数是为了能在没有数据库的环境里确定性地测这条安全默认值 —— 它
// 是「判官不可用时到底放不放行」的唯一开关。
func judgeFailAction(stored string) string {
	switch v := strings.TrimSpace(stored); v {
	case "allow", "ask", "deny":
		return v
	}
	return defaultJudgeFailAction
}

// judgeAskTimeoutFloorSecs 是 judge 超时的生效下界（judge 专用，独立于
// APPROVAL-1 的通用 [10,900] 下界）：判官禁用时，存量 2s/allow 不得在下次
// 启用时复活（内网实证：2s 自动放行 169 条）。
const judgeAskTimeoutFloorSecs = 60

// effectiveJudgeAskTimeout 是 judge ask 超时的生效值（纯函数，可单测）：
// 启用时用存储值（<=0 → 默认）；禁用时下界 60 且动作强制 deny。
func effectiveJudgeAskTimeout(enabled bool, secs int, action string) (int, string) {
	if secs <= 0 {
		secs = defaultJudgeAskTimeoutSecs
	}
	if !enabled {
		if secs < judgeAskTimeoutFloorSecs {
			secs = judgeAskTimeoutFloorSecs
		}
		return secs, defaultJudgeAskTimeoutAction
	}
	if action != "allow" && action != "deny" {
		action = defaultJudgeAskTimeoutAction
	}
	return secs, action
}

// judgeConfig reads the judge configuration from settings, applying defaults for
// missing/invalid keys. Read fresh on each fallback judgement — the LLM call that
// follows dwarfs a few KV reads, and freshness avoids a cache-invalidation path.
//
// P1-9：DB 读错一律上抛，绝不吞错回落 Enabled=false —— 旧行为让判官在数据库抖动时
// 静默失效、guard 走「判官未启用」直接放行。调用方（Judge）据此走 fail-closed 阻断。
func (i *Interceptor) judgeConfig() (JudgeConfig, error) {
	if i.db == nil {
		return JudgeConfig{}, errors.New("判官配置数据源未连接（fail-closed）")
	}
	failStored, _, err := i.db.GetSetting(settingJudgeFailAction)
	if err != nil {
		return JudgeConfig{}, fmt.Errorf("读取判官失败策略失败（fail-closed）: %w", err)
	}
	confirmed, _, err := i.db.GetSetting(settingJudgeFailOpenConfirmed)
	if err != nil {
		return JudgeConfig{}, fmt.Errorf("读取判官放行确认标记失败（fail-closed）: %w", err)
	}
	effective, unconfirmed := judgeFailActionEffective(failStored, confirmed)
	if unconfirmed {
		i.warnUnconfirmedFailOpen()
	}
	enabledVal, enabledOk, err := i.db.GetSetting(settingJudgeEnabled)
	if err != nil {
		return JudgeConfig{}, fmt.Errorf("读取判官启用态失败（fail-closed）: %w", err)
	}
	enabled := enabledOk && (enabledVal == "true" || enabledVal == "1")
	profileID, err := i.getSettingIntErr(settingJudgeProfileID, 0)
	if err != nil {
		return JudgeConfig{}, err
	}
	timeoutSecs, err := i.getSettingIntErr(settingJudgeTimeoutSecs, defaultJudgeTimeoutSecs)
	if err != nil {
		return JudgeConfig{}, err
	}
	askTimeoutSecs, err := i.getSettingIntErr(settingJudgeAskTimeoutSecs, defaultJudgeAskTimeoutSecs)
	if err != nil {
		return JudgeConfig{}, err
	}
	askTimeoutAction, err := i.getSettingChoiceErr(settingJudgeAskTimeoutAction, defaultJudgeAskTimeoutAction, "allow", "deny")
	if err != nil {
		return JudgeConfig{}, err
	}
	c := JudgeConfig{
		Enabled:             enabled,
		ProfileID:           int64(profileID),
		TimeoutSeconds:      timeoutSecs,
		FailAction:          effective,
		FailActionEffective: effective,
		FailOpenUnconfirmed: unconfirmed,
		AskTimeoutSeconds:   askTimeoutSecs,
		AskTimeoutAction:    askTimeoutAction,
	}
	// Prompt: stored value if non-empty, else the built-in template.
	prompt, _, err := i.db.GetSetting(settingJudgePrompt)
	if err != nil {
		return JudgeConfig{}, fmt.Errorf("读取判官提示词失败（fail-closed）: %w", err)
	}
	if strings.TrimSpace(prompt) != "" {
		c.Prompt = prompt
	} else {
		c.Prompt = DefaultJudgePrompt
	}
	if c.TimeoutSeconds <= 0 {
		c.TimeoutSeconds = defaultJudgeTimeoutSecs
	}
	// APPROVAL-2（0.18.125）：生效值收敛（禁用 ⇒ ≥60s 且 deny）。只改读出口，
	// 不动 APPROVAL-1 的通用 [10,900] 下界与落库值。
	c.AskTimeoutSeconds, c.AskTimeoutAction = effectiveJudgeAskTimeout(c.Enabled, c.AskTimeoutSeconds, c.AskTimeoutAction)
	return c, nil
}

func (i *Interceptor) getSettingInt(key string, def int) int {
	v, ok, err := i.db.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

// getSettingIntErr 与 getSettingInt 同口径（缺失/非法值取默认），但 DB 读错上抛。
func (i *Interceptor) getSettingIntErr(key string, def int) (int, error) {
	v, ok, err := i.db.GetSetting(key)
	if err != nil {
		return 0, fmt.Errorf("读取设置 %s 失败（fail-closed）: %w", key, err)
	}
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def, nil
	}
	return n, nil
}

// getSettingChoiceErr 缺失或值不在 allowed 内时取默认，DB 读错上抛。
func (i *Interceptor) getSettingChoiceErr(key, def string, allowed ...string) (string, error) {
	v, ok, err := i.db.GetSetting(key)
	if err != nil {
		return "", fmt.Errorf("读取设置 %s 失败（fail-closed）: %w", key, err)
	}
	if !ok {
		return def, nil
	}
	v = strings.TrimSpace(v)
	for _, a := range allowed {
		if v == a {
			return v, nil
		}
	}
	return def, nil
}

// GetJudgeConfig returns the resolved judge configuration for the API/UI. Prompt
// is the effective prompt (built-in template when unset), so the UI can prefill.
// 签名须保持不变（server 面直接调用）；DB 读错时返回保守的 fail-closed 配置，
// 并记录服务端日志——GET 端点另有 checkSettingsReadable 直接回 500。
func (i *Interceptor) GetJudgeConfig() JudgeConfig {
	cfg, err := i.judgeConfig()
	if err != nil {
		log.Printf("[intercept][error] 读取判官配置失败，返回 fail-closed 默认配置: %v", err)
		return JudgeConfig{
			Enabled:             false,
			Prompt:              DefaultJudgePrompt,
			FailAction:          defaultJudgeFailAction,
			FailActionEffective: defaultJudgeFailAction,
			AskTimeoutSeconds:   judgeAskTimeoutFloorSecs,
			AskTimeoutAction:    defaultJudgeAskTimeoutAction,
		}
	}
	return cfg
}

// SetJudgeConfig persists the judge configuration. An empty Prompt clears the
// override (the built-in template is used again).
//
// Audit #42（0.15.74）：把 fail_action 写成 allow 必须显式带 ConfirmFailOpen，
// 否则拒绝写入；确认写入时落确认标记，离开 allow 时清掉标记。
func (i *Interceptor) SetJudgeConfig(c JudgeConfig) error {
	if c.FailAction == "allow" && !c.ConfirmFailOpen {
		return ErrFailOpenConfirmRequired
	}
	if c.FailAction == "allow" {
		if err := i.db.SetSetting(settingJudgeFailOpenConfirmed, "1"); err != nil {
			return err
		}
	} else if _, ok, _ := i.db.GetSetting(settingJudgeFailOpenConfirmed); ok {
		if err := i.db.SetSetting(settingJudgeFailOpenConfirmed, ""); err != nil {
			return err
		}
	}
	if err := i.db.SetBool(settingJudgeEnabled, c.Enabled); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeProfileID, strconv.FormatInt(c.ProfileID, 10)); err != nil {
		return err
	}
	// Store the prompt only when it differs from the built-in template, so version
	// updates to DefaultJudgePrompt flow through for users who never customized it.
	promptToStore := ""
	if strings.TrimSpace(c.Prompt) != "" && strings.TrimSpace(c.Prompt) != strings.TrimSpace(DefaultJudgePrompt) {
		promptToStore = c.Prompt
	}
	if err := i.db.SetSetting(settingJudgePrompt, promptToStore); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeTimeoutSecs, strconv.Itoa(c.TimeoutSeconds)); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeFailAction, c.FailAction); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeAskTimeoutSecs, strconv.Itoa(c.AskTimeoutSeconds)); err != nil {
		return err
	}
	if err := i.db.SetSetting(settingJudgeAskTimeoutAction, c.AskTimeoutAction); err != nil {
		return err
	}
	return nil
}

// Judge runs the LLM fallback judge for a tool call that matched no rule. It
// returns (Decision, true) when the judge produced a terminal verdict, or
// (Decision{}, false) when the fallback is disabled or not wired (caller then
// keeps the current behavior: allow). On model error or an unparseable reply it
// falls back to the configured FailAction. Ask verdicts carry the human-approval
// timeout so the existing HandleAsk consumes them unchanged.
func (i *Interceptor) Judge(ctx context.Context, tool string, arguments json.RawMessage) (Decision, bool) {
	cfg, err := i.judgeConfig()
	if err != nil {
		// P1-9：配置读错不得当成「判官未启用」放行，直接给 guard 一个 deny 裁决
		// 走既有阻断链（错误详情只进服务端日志，不回给 agent）。
		log.Printf("[intercept][error] 判官配置读取失败，按 fail-closed 拒绝 %s: %v", tool, err)
		return Decision{
			Action:        "deny",
			ModelFallback: true,
			Message:       "判官配置读取失败（数据库不可用），按 fail-closed 拦截；请稍后重试。",
		}, true
	}
	i.mu.RLock()
	rv := i.reviewer
	i.mu.RUnlock()
	if !cfg.Enabled || rv == nil {
		return Decision{}, false
	}

	cctx := ctx
	if cfg.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	input, contextErr := BuildReviewInput(cctx, tool, arguments)
	cfg.Prompt = EffectiveJudgePrompt(cfg.Prompt)
	var out Decision
	var modelInput []byte
	if contextErr != nil {
		// Invalid current arguments cannot be reviewed faithfully, regardless of
		// the configured model-failure strategy. A human must resolve the input.
		out = Decision{Action: "ask", ModelFallback: true, Message: "审查上下文不完整，需要人工确认：" + contextErr.Error()}
	} else {
		modelInput, _ = json.Marshal(input)
		out, err = rv(cctx, cfg.ProfileID, cfg.Prompt, input)
	}
	if err != nil {
		out = Decision{ProfileID: out.ProfileID, ModelFallback: true, Action: cfg.FailAction, Message: "模型审批失败,按失败策略处理: " + err.Error()}
	}
	switch out.Action {
	case "allow", "ask", "deny":
		// valid verdict
	default:
		out = Decision{ProfileID: out.ProfileID, ModelFallback: true, Action: cfg.FailAction, Message: "模型输出无法解析,按失败策略处理"}
	}
	// A model verdict never carries a rule; keep RuleID 0 (→ NULL) for history.
	out.RuleID = 0
	if len(modelInput) > 0 {
		out.ModelInput = modelInput
		out.ModelInputDigest = digestInput(modelInput)
	}
	if out.ProfileID != 0 {
		cfg.ProfileID = out.ProfileID
	}
	out.ProfileID = cfg.ProfileID
	configJSON, _ := json.Marshal(cfg)
	out.ConfigDigest = digestInput(configJSON)
	if out.Message == "" {
		out.Message = "[模型] " + judgeActionLabel(out.Action)
	} else if !strings.HasPrefix(out.Message, "[模型]") {
		out.Message = "[模型] " + out.Message
	}
	if out.Action == "ask" {
		out.TimeoutEnabled = true
		out.TimeoutSeconds = cfg.AskTimeoutSeconds
		out.TimeoutAction = cfg.AskTimeoutAction
	}
	return out, true
}

func judgeActionLabel(action string) string {
	switch action {
	case "allow":
		return "放行"
	case "deny":
		return "拦截"
	case "ask":
		return "转人工审批"
	default:
		return action
	}
}

// 审批防疲劳（可用性参数，故可热改；安全边界不在这里）。
const (
	settingAskBurstThreshold  = "intercept_ask_burst_threshold"
	settingAskBurstWindowSecs = "intercept_ask_burst_window_seconds"
)

const (
	// defaultAskBurstThreshold 是窗口内「允许进入人工审批」的最大次数。
	// 第 N+1 次起直接拒绝（不再打扰人），治「疲劳点 allow」的无限循环。
	defaultAskBurstThreshold = 5
	// defaultAskBurstWindowSecs 是计数窗口（秒）。
	defaultAskBurstWindowSecs = 600
)

// AskBurstExceeded 判断该 agent 在时间窗内对某工具的审批请求是否已达阈值。
//
// 只对【有 agent 归属】的请求计数：会话侧没有 agent 归属，计了会误伤人。
// 计数失败时返回 false（不升级）：这个计数是防疲劳措施、不是安全边界，
// 误拒的代价（正常任务被卡死）高于漏拒的代价（人多点一次 allow）。
//
// A-08（0.15.75）：这是短路表单来源口径（guard 短路 ask 分支沿用）；三档统一
// 口径见 AskBurstExceededFor。
func (i *Interceptor) AskBurstExceeded(ctx context.Context, toolName string) bool {
	return i.AskBurstExceededFor(ctx, toolName, AskSourceShortCircuit)
}

// AskBurstExceededFor 是 A-08 的三档统一口径：按来源分档计数（短路表 ask /
// DB 规则 ask / 判官 ask），同一 agent 在窗口内对同一工具的【同档】审批请求达
// 阈值即拒绝。不同档互不挤占——判官 ask 的反复不该把短路表的预算吃掉。
func (i *Interceptor) AskBurstExceededFor(ctx context.Context, toolName, source string) bool {
	_, agentName, _ := taskInfoFromCtx(ctx)
	if agentName == "" {
		return false
	}
	threshold := i.getSettingInt(settingAskBurstThreshold, defaultAskBurstThreshold)
	if threshold <= 0 {
		return false
	}
	window := i.getSettingInt(settingAskBurstWindowSecs, defaultAskBurstWindowSecs)
	if window <= 0 {
		window = defaultAskBurstWindowSecs
	}
	since := time.Now().Add(-time.Duration(window) * time.Second)
	n, err := i.db.CountRecentInterceptAsksBySource(agentName, toolName, source, since)
	if err != nil {
		return false
	}
	return n >= threshold
}

// 审批 ask 的三档来源：取值与 intercept_pending.decision_source 的既有产出
// （db.interceptSource）一致，不新增魔法值。
const (
	AskSourceShortCircuit = "shortcircuit" // 代码常量短路表发起
	AskSourceRule         = "rule"         // DB 规则发起
	AskSourceModel        = "model"        // LLM 兜底判官发起
)

// decisionSourceOf 从 Decision 推导它落库后会带的 decision_source——与
// db.interceptSource 的推导口径一致（ruleID → rule；[模型] 前缀/ModelFallback →
// model；其余按短路表）。防疲劳按这个来源分档计数，保证计数与落库同口径。
func decisionSourceOf(dec Decision) string {
	if dec.RuleID != 0 {
		return AskSourceRule
	}
	if dec.ModelFallback || strings.HasPrefix(dec.Message, "[模型]") {
		return AskSourceModel
	}
	return AskSourceShortCircuit
}

// toolInScope 判定工具名是否落在规则的 tool_scope 内（A-10）。
//
// 两种条目形态：精确工具名（"Bash"）与组前缀（"shell:*" 命中 "shell_exec"、
// "mcp:*" 命中 "mcp__foo"——同前缀且后随分隔符 _ - .）。边界检查防误伤：
// "shellx" 不命中 "shell:*"。
func toolInScope(tool string, scope []string) bool {
	for _, s := range scope {
		if s == tool {
			return true
		}
		if strings.HasSuffix(s, ":*") {
			prefix := strings.TrimSuffix(s, ":*")
			if len(tool) > len(prefix) && strings.HasPrefix(tool, prefix) {
				switch tool[len(prefix)] {
				case '_', '-', '.':
					return true
				}
			}
		}
	}
	return false
}

// defaultAskTimeoutSecs 是 DB 规则 ask 类的默认审批超时。
//
// 种子规则照抄了 timeout_enabled=false，照抄即「审批无限等待」——审批挂着
// 不回来，人不在的时候这条面就永远卡住。默认给 60s 且超时即拒：超时放行
// 等于「人不在就通过」。
const defaultAskTimeoutSecs = 60

// matchRule 把一条命中的 DB 规则变成 Decision。
//
// 抽成纯函数是为了能在没有数据库的环境里确定性地测「ask 类规则是否带默认
// 超时」——那是一条安全默认值，只能靠纯函数测（走 DB 的路径要库就绪）。
func matchRule(r db.InterceptRule) Decision {
	msg := r.Message
	if msg == "" {
		msg = defaultMessage(r.Action, r.Name)
	}
	configJSON, _ := json.Marshal(r)
	dec := Decision{
		RuleName: r.Name, ConfigDigest: digestInput(configJSON),
		Action:         r.Action,
		Message:        msg,
		RuleID:         r.ID,
		TimeoutEnabled: r.TimeoutEnabled,
		TimeoutSeconds: r.TimeoutSeconds,
		TimeoutAction:  r.TimeoutAction,
	}
	if dec.Action == "ask" && !dec.TimeoutEnabled {
		dec.TimeoutEnabled = true
		dec.TimeoutSeconds = defaultAskTimeoutSecs
		dec.TimeoutAction = "deny"
	}
	return dec
}

// Match 按优先级（DESC）求值规则表：命中第一条 enabled 规则返回
// (Decision, true, nil)，无规则命中返回 (Decision{}, false, nil)。
//
// 0.18.5（A6）：读库失败上抛。旧实现把 err 当「未命中」返回 (Decision{}, false)，
// guard 随后问判官、判官不可用就放行——读库失败等于规则面不存在（fail-open）。
func (i *Interceptor) Match(toolName string, input []byte) (Decision, bool, error) {
	rules, err := i.rules()
	if err != nil {
		return Decision{}, false, err
	}
	if len(rules) == 0 {
		return Decision{}, false, nil
	}
	normalized := NormalizeToolInput(input)
	for _, r := range rules {
		if ruleMatches(r, toolName, input, normalized) {
			return matchRule(r.InterceptRule), true, nil
		}
	}
	return Decision{}, false, nil
}

// commandTool 报告工具名是否属于 shell 命令面（与 SoD 分类器的 commandBearer 同口径的最小集）。
// A-P1-3：shell_send 刻意不在只读豁免面内——norma NewShellSend 实际消费
// text/paste/hex/keys/submit，完全忽略 command；若把它列作命令类工具，
// {"command":"echo hi","text":"rm -rf /","submit":true} 会被取 echo hi
// 判只读并跳过内置破坏性命令规则。它应走完整的 tool_input 规则扫描。
func commandTool(toolName string) bool {
	switch strings.ToLower(toolName) {
	case "bash", "shell_open", "shell_write", "shell_read":
		return true
	}
	return false
}

// shellSendExecutionFieldsPresent 报告载荷里是否出现 shell_send 的实际执行字段
// （text/paste/hex/keys/submit，大小写折叠等价键同样识别）。作为只读豁免的
// 附加 fail-closed 守门：凡执行字段未被覆盖一律不豁免，防止伪装 command 字段。
func shellSendExecutionFieldsPresent(input []byte) bool {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(input, &obj); err != nil || obj == nil {
		return false // 解析失败由 decodedCommandField 为空 → 不豁免
	}
	for k := range obj {
		for _, field := range []string{"text", "paste", "hex", "keys", "submit"} {
			if strings.EqualFold(k, field) {
				return true
			}
		}
	}
	return false
}

// decodedCommandField 从入参 JSON 里取解码后的 command 字段，仅用于只读判定；
// 解码失败返回空串（此时不做豁免，规则照常匹配）。
//
// A6-P0-1：执行侧（third_party/norma/tool/bash.go、shell_tools.go）按
// strings.EqualFold 归一 struct 字段名且后值覆盖，而旧版这里精确取
// "command"/"cmd"/"script"，导致 {"command":"echo ok","COMMAND":"rm -rf /"}
// 取到只读值跳过内置破坏性规则。改为复用 pathguard.FoldedInputMap 对顶层键
// 按 EqualFold 折叠统计（json.Decoder.Token 同时解码 \uXXXX 转义等价键）：
// 任一折叠重复键（dup=true）或解析失败一律返回空串 fail-closed 不豁免；
// 且仅当唯一 command 折叠键存在、不与 cmd/script 别名共存时才可确认与执行侧
// 口径一致，其余交完整规则扫描，不新增任何放行。
func decodedCommandField(input []byte) string {
	// 先做整段 JSON 合法性校验（FoldedInputMap 消费完对象即返回，不检查尾随垃圾），
	// 确保畸形入参不会因只解析前缀而意外获得只读豁免。
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err != nil || obj == nil {
		return ""
	}
	in, dup := pathguard.FoldedInputMap(input)
	if dup || in == nil {
		return ""
	}
	if _, hasCmd := in["cmd"]; hasCmd {
		return ""
	}
	if _, hasScript := in["script"]; hasScript {
		return ""
	}
	cmd, _ := in["command"].(string)
	return cmd
}

// ruleMatches 先判 tool_scope（A-10），再做既有匹配。
//
// scope 判定在 MatchTarget 之前：scope 不含当前工具的规则【整体跳过】——不論
// 匹配面是工具名还是入参，作用域之外的调用与这条规则无关。空 scope = 全局
// （存量规则语义不变）。
func ruleMatches(r compiledRule, toolName string, input []byte, normalized string) bool {
	if len(r.ToolScope) > 0 && !toolInScope(toolName, r.ToolScope) {
		return false
	}
	// C-IC-1（0.18.116）：内置的入参正则规则对「全只读命令」豁免（mention ≠ use）。
	// 只限 [内置] + tool_input + regex + 命令类工具：自定义规则、非命令工具、
	// 工具名规则全部不变。命令取 JSON 解码后的字段（防双重转义绕过）。
	if strings.HasPrefix(r.Name, "[内置]") && r.MatchTarget == "tool_input" &&
		r.MatchType == "regex" && commandTool(toolName) &&
		!shellSendExecutionFieldsPresent(input) {
		if cmd := decodedCommandField(input); cmd != "" {
			if ok, _ := shellcmd.ReadOnly(cmd); ok {
				return false
			}
		}
	}
	var subjects []string
	switch r.MatchTarget {
	case "tool_name":
		subjects = []string{toolName}
	case "tool_input":
		subjects = []string{string(input)}
		if normalized != "" {
			subjects = append(subjects, normalized)
		}
	default:
		return false
	}
	if r.MatchType == "regex" {
		if r.re == nil {
			return false
		}
		for _, s := range subjects {
			if r.re.MatchString(s) {
				return true
			}
		}
		return false
	}
	for _, s := range subjects {
		if strings.Contains(s, r.Pattern) {
			return true
		}
	}
	return false
}

// NormalizeToolInput 对入参做 JSON 深解码（跨包可见：guard 短路表的凭据正则
// 同样需要在解码后的文本上匹配，一层转义形态不再漏）。norma 流式路径原样透传入参、
// 不解码不重序列化，故 {"command":"\u0072m -rf /tmp"} 的字节里不存在字符
// 'r'，词表正则永不命中。返回空串表示非 JSON 对象，调用方应只匹配 raw。
//
// Audit #42（0.15.74）：收集面从 9 个已知顶层字段改为全量递归 walk（decode.go）——
// 未知键名下的字符串、键名本身、字符串内再嵌的 JSON 文本全部进匹配面；解码失败
// 回落原文匹配，存量规则语义只加宽不收窄。
func NormalizeToolInput(input []byte) string {
	if len(input) == 0 || input[0] != '{' {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(input, &m); err != nil {
		return ""
	}
	var strs []string
	decodeStringsRecursive(m, 0, &strs)
	return strings.Join(strs, "\n")
}

// maxDecodeLayers 是字符串递归解码的层数上限。真实 payload 的嵌套转义两三层
// 就到头；上限只为防恶意深嵌套在匹配热路径上兜圈，到顶即停（残余形态仍有
// raw 原文兜底匹配，只影响拦截面不产生误放行——解不开的部分保持原样参与匹配）。
const maxDecodeLayers = 4

// decodeEscapedString 把仍含 JSON 转义的字符串按层解开。一层 json.Unmarshal
// 解掉的是【传输层】转义；payload 自身再带一层（`\u0072m` 的双重转义形态）时
// 解出的仍是字面 `\u0072m`，词表正则依旧不命中——循环解到不再变化为止。
// 包引号 Unmarshal 解不开（字面换行、悬空反斜杠等非法形态）就保持原样：
// fail-safe 方向是「少解」，raw 原文始终参与匹配，不会因此放行。
func decodeEscapedString(s string) string {
	for i := 0; i < maxDecodeLayers; i++ {
		if !strings.Contains(s, `\`) {
			return s
		}
		var unquoted string
		if err := json.Unmarshal([]byte(`"`+s+`"`), &unquoted); err != nil {
			return s
		}
		if unquoted == s {
			return s
		}
		s = unquoted
	}
	return s
}

// decodeValue 递归解码复合值（数组/对象）里的字符串，再由调用方 Marshal 供
// 词表匹配——args 这类结构化字段里嵌套的命令串同样带转义形态。
func decodeValue(v any) any {
	switch t := v.(type) {
	case string:
		return decodeEscapedString(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = decodeValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = decodeValue(e)
		}
		return out
	default:
		return v
	}
}

func defaultMessage(action, name string) string {
	switch action {
	case "deny":
		return "拦截规则 [" + name + "] 禁止执行此工具"
	case "ask":
		return "拦截规则 [" + name + "] 要求用户审批，请等待"
	default:
		return ""
	}
}

// ---------- 审批写库失败的可观测面（SD-4，0.18.34）----------
//
// 为什么要这三件套：写库失败时 pending 行、审批卡、审计行（appendAuditEvent 在
// INSERT 成功之后才执行）会**同时消失**，HandleAsk 只回一个 false —— 调用方看到
// 的是「审批未通过」，现场没有任何线索。SD-3 修的是「载荷非法导致写不进」这条
// 链路，本卡补的是「写不进时人能不能看见」：计数 + error 日志 + 审计事件。

// askPersistFailures 计进程启动以来「审批 pending 行写库失败」的次数。
// 与 auditAppendFailures（A-05）同形态：失败不改判决，但必须可数。
var askPersistFailures atomic.Int64

// decidedPersistFailures 计「已裁决记录（Log）写库失败」的次数。
var decidedPersistFailures atomic.Int64

// AskPersistFailures 返回进程启动以来审批 pending 写库失败的次数（诊断/测试读取）。
func AskPersistFailures() int64 { return askPersistFailures.Load() }

// DecidedPersistFailures 返回进程启动以来已裁决记录写库失败的次数（诊断/测试读取）。
func DecidedPersistFailures() int64 { return decidedPersistFailures.Load() }

// safePersistErrText 把写库错误压成**单行、限长**的日志文本。
//
// 只取首行并截断是有意的：PostgreSQL 的 DETAIL/HINT 行会把出问题的列值原样回显
// （唯一冲突的 Key (...)=(...)、22P02 的 offending token 等），而那些值可能就是
// 工具入参的一部分 —— 原始入参不得进日志，错误文本是它唯一可能漏出来的地方。
// 主消息（含 SQLSTATE）保留，定位够用。
func safePersistErrText(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if i := strings.IndexByte(msg, '\x0a'); i >= 0 {
		msg = msg[:i]
	}
	const maxPersistErrLen = 200
	if len(msg) > maxPersistErrLen {
		cut := maxPersistErrLen
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "…"
	}
	return msg
}

// Log records an allow/deny rule or model decision into intercept_pending as an ALREADY-decided
// row (status = "allowed" | "denied"), for observability. Unlike HandleAsk it does NOT
// block and needs no user action — it makes explicit review decisions visible on the history
// page (GET /api/intercept/history) and the task's intercept list. Best-effort: a DB
// error is swallowed so logging never changes the tool call's outcome. The pending list
// (status='pending') is unaffected, so it still shows only asks awaiting a decision.
func (i *Interceptor) Log(ctx context.Context, convID int64, dec Decision, toolName string, input []byte, status string) {
	taskID, agentName, _ := taskInfoFromCtx(ctx) // 观测记录用展示名；SoD 键只进 pending 行
	audit := auditFor(ctx, dec, input, status)
	id, err := i.db.CreateDecidedIntercept(dec.RuleID, convID, taskID, agentName, toolName, input, status, dec.Message, audit)
	if err != nil {
		// SD-4：判定记录写不进库同样不再静默。Log 仍是 best-effort（不改工具调用的
		// 结果），但 history 页会凭空少这一行 —— 事后必须能从日志 + 计数反查根因。
		// denied 的审计链在下面无条件追加，所以这条失败不会同时缺审计行（allow 不进
		// 链是既有口径，本卡不改，否则等于给 allow 面平白加一条链噪音）。
		decidedPersistFailures.Add(1)
		log.Printf("[intercept][error] 判定记录写库失败（history 页缺这一行，判定结果不受影响）: tool=%s rule_id=%d rule=%q status=%s input_digest=%s err=%s",
			toolName, dec.RuleID, dec.RuleName, status, digestInput(input), safePersistErrText(err))
	} else {
		i.bindResult(ctx, id, audit)
	}
	// 被拦下的判定进审计链：intercept_pending 的行可以直接被改，链能报出断在第几条。
	if status == "denied" {
		i.appendAuditEvent(ctx, dec, toolName, input, "denied")
	}
}

// timeoutActionLabel 把 ask 规则的超时动作翻成人话（F1 等待/结果活动共用）。
func timeoutActionLabel(action string) string {
	if action == "allow" {
		return "放行"
	}
	return "拒绝"
}

// emitAskResultActivity 把审批的结果（人工决定/超时/取消）补写进等待发生时
// 的同一条流（F1：挂起必须有下文）。会话与任务两路取其一，best-effort。
func (i *Interceptor) emitAskResultActivity(convID int64, taskEmit func(db.Activity), pendingID int64, toolName, summary string, isError bool) {
	activity := db.Activity{Kind: "intercept_result", Summary: summary, IsError: isError}
	if convID != 0 {
		_, _ = i.db.AppendConvActivity(convID, activity)
		return
	}
	if taskEmit != nil {
		taskEmit(activity)
	}
}

// HandleAsk creates a pending approval record and blocks until the user decides
// (via /api/intercept/pending/{id}/decide) or the per-rule timeout elapses.
// Returns true if the user approved.
//
// convID == 0 means no active conversation (background pentest task). The
// pending record is still created (conversation_id = NULL) so the approvals
// page shows it and the sidebar badge lights up. The worker thread blocks just
// like in a chat session — the user must visit the approvals page to unblock it.
func (i *Interceptor) HandleAsk(ctx context.Context, convID int64, dec Decision, toolName string, input []byte) bool {
	ruleID := dec.RuleID
	taskID, agentName, sodKey := taskInfoFromCtx(ctx)
	taskEmit := taskEmitFromCtx(ctx)

	// A-08 审批防疲劳三档（0.15.75）：DB 规则 ask 与判官 ask 共用本入口，落
	// pending 前按来源分档检查。短路表 ask 不在这里重复拦——guard 的短路 ask
	// 分支已按同档口径检查过（两处都拦会写出两条 denied 行）。防疲劳拒绝在
	// CreateInterceptPending 之前返回：不产生新的 pending 行、不进入等待分支。
	src := decisionSourceOf(dec)
	if src != AskSourceShortCircuit && i.AskBurstExceededFor(ctx, toolName, src) {
		esc := dec
		esc.Action = "deny"
		esc.Message = "同一 agent 在时间窗内对本工具的审批请求已超阈值，按防疲劳策略直接拒绝。"
		i.Log(ctx, convID, esc, toolName, input, "denied")
		emit := db.Activity{Kind: "intercept_result", Summary: "工具 " + toolName + " 的审批请求触发防疲劳拒绝（来源 " + src + "）", IsError: true}
		if convID != 0 {
			_, _ = i.db.AppendConvActivity(convID, emit)
		} else if taskEmit != nil {
			taskEmit(emit)
		}
		return false
	}

	audit := auditFor(ctx, dec, input, "pending")
	pendingID, err := i.db.CreateInterceptPending(ruleID, convID, taskID, pendingAgentName(agentName, sodKey), toolName, input, dec.Message, audit)
	if err != nil {
		// SD-4：写库失败不再静默。旧实现直接 return false —— 待审行、审批卡、审计行
		// 同时消失，调用方只看到「审批未通过」，事后若不翻 PG 日志对齐就查不出根因。
		// 判决不变：写不进库 ⇒ 没有批准 ⇒ false（fail-closed，绝不放行、绝不重试）。
		askPersistFailures.Add(1)
		log.Printf("[intercept][error] 审批写库失败（pending 行未落库，按未批准处理）: tool=%s rule_id=%d rule=%q source=%s model_fallback=%v agent=%s input_digest=%s err=%s",
			toolName, ruleID, dec.RuleName, src, dec.ModelFallback, pendingAgentName(agentName, sodKey), digestInput(input), safePersistErrText(err))
		// 审计单独落：成功路径的 appendAuditEvent 在 INSERT **之后**才走，失败时不补这
		// 一条，审计链对这次 ask 就完全无痕。事件名 ask_persist_failed 与 deny/ask/
		// timeout 并列，可被 /api/metrics 之外的既有审计面（history/链校验）读到。
		// appendAuditEvent 自己吞错（A-05 计数 + 日志），不会 panic，也不改变返回值。
		i.appendAuditEvent(ctx, dec, toolName, input, "ask_persist_failed")
		return false
	}
	// 外部通道广播挂点（0.15.19 飞书桥）：pending 行已落库即推，异步 best-effort
	// ——回调兜底不阻塞主链（等待人工裁决的 goroutine 自己会等，广播晚到无害）。
	// D-P2-12：SetAskListener 在 i.mu.Lock() 下写，此处须在 RLock 下读，
	// 与 reviewer 的读取口径一致，避免与 SetAskListener 并发时的数据竞争。
	i.mu.RLock()
	listener := i.askListener
	i.mu.RUnlock()
	if listener != nil {
		agentName := pendingAgentName(agentName, sodKey)
		go listener(pendingID, convID, taskID, agentName, toolName, input, dec.Message)
	}
	// 人工审批也是判定动作，进审计链（放行/拒绝/超时都在这张 pending 行上）。
	i.appendAuditEvent(ctx, dec, toolName, input, "ask")

	i.bindResult(ctx, pendingID, audit)
	ch := i.pending.add(pendingID)
	defer i.pending.remove(pendingID)
	// Polling clients can decide after INSERT commits but before the channel is
	// registered. Re-read after registration so that decision cannot be lost;
	// later decisions will be delivered through ch.
	if saved, err := i.db.GetInterceptDetail(pendingID); err == nil && saved != nil && saved.Status != "pending" {
		return saved.Status == "allowed" || (saved.Audit != nil && saved.Audit.EffectiveAction == "allow")
	}

	detail, _ := json.Marshal(map[string]any{
		"pending_id": pendingID,
		"tool":       toolName,
		"input":      json.RawMessage(input),
	})
	// F1：等待窗口显性化——活动里写明剩余秒数与到点策略，人不用翻规则就知道
	// 不理会会发生什么。
	timeoutNote := ""
	if dec.TimeoutEnabled {
		timeoutNote = fmt.Sprintf("，%d 秒内未处理将按「%s」处理", dec.TimeoutSeconds, timeoutActionLabel(dec.TimeoutAction))
	}
	activity := db.Activity{
		Kind:    "intercept_request",
		Summary: fmt.Sprintf("工具 %s 请求审批 (#%d)%s", toolName, pendingID, timeoutNote),
		Detail:  string(detail),
	}

	if convID != 0 {
		// Chat session: write inline card to the conversation stream.
		_, _ = i.db.AppendConvActivity(convID, activity)
	} else if taskEmit != nil {
		// Task worker: emit to the exploration activity stream so it appears
		// inline in the session transcript (the emit fn stamps NodeID + Worker).
		taskEmit(activity)
	}

	if !dec.TimeoutEnabled {
		// No timeout: wait indefinitely until user decides or worker stops.
		select {
		case allowed := <-ch:
			return allowed
		case <-ctx.Done():
			_, _ = i.db.ResolveIntercept(pendingID, "denied", "deny", "工作已取消")
			if err := i.db.CompleteIntercept(pendingID, audit.RunID, audit.ToolUseID, "not_executed", "执行前工作已取消", false); err != nil {
				logCompleteInterceptErr(pendingID, err)
			}
			return false
		}
	}

	secs := dec.TimeoutSeconds
	if secs <= 0 {
		secs = 60
	}
	timer := time.NewTimer(time.Duration(secs) * time.Second)
	defer timer.Stop()
	select {
	case allowed := <-ch:
		return allowed
	case <-timer.C:
		allowed := dec.TimeoutAction == "allow"
		action := "deny"
		if allowed {
			action = "allow"
		}
		resolved, err := i.db.ResolveIntercept(pendingID, "timeout", action, "审批超时，按超时策略处理")
		if err != nil {
			return false
		}
		if !resolved {
			detail, err := i.db.GetInterceptDetail(pendingID)
			return err == nil && detail != nil && (detail.Status == "allowed" || (detail.Audit != nil && detail.Audit.EffectiveAction == "allow"))
		}
		// F1：到点补一条结果活动——挂起的 intercept_request 不能没有下文。
		i.emitAskResultActivity(convID, taskEmit, pendingID, toolName,
			fmt.Sprintf("审批超时：已按「%s」处理 (#%d)", timeoutActionLabel(dec.TimeoutAction), pendingID), false)
		return allowed
	case <-ctx.Done():
		_, _ = i.db.ResolveIntercept(pendingID, "denied", "deny", "工作已取消")
		if err := i.db.CompleteIntercept(pendingID, audit.RunID, audit.ToolUseID, "not_executed", "执行前工作已取消", false); err != nil {
			logCompleteInterceptErr(pendingID, err)
		}
		return false
	}
}

var ErrAlreadyDecided = errors.New("审批已处理或不存在，请刷新记录")

// Decide resolves a pending request. Called by the HTTP decide endpoint.
func (i *Interceptor) Decide(pendingID int64, allowed bool) error {
	status := "denied"
	if allowed {
		status = "allowed"
	}
	action, reason := "deny", "人工拒绝执行"
	if allowed {
		action, reason = "allow", "人工允许执行"
	}
	resolved, err := i.db.ResolveIntercept(pendingID, status, action, reason)
	if err != nil {
		return err
	}
	if !resolved {
		return ErrAlreadyDecided
	}
	i.pending.resolve(pendingID, allowed)
	// F1：人工决定也补结果活动（会话绑定的 ask 才有落点；任务路径的结果由
	// HandleAsk 的超时分支/任务活动流自己兜）。best-effort。
	if detail, err := i.db.GetInterceptDetail(pendingID); err == nil && detail != nil && detail.ConversationID != nil {
		who := "人工"
		verb := "拒绝"
		if allowed {
			verb = "允许"
		}
		i.emitAskResultActivity(*detail.ConversationID, nil, pendingID, detail.ToolName,
			fmt.Sprintf("审批结果：%s执行 %s (#%d)", verb, detail.ToolName, pendingID), !allowed)
		_ = who
	}
	return nil
}
