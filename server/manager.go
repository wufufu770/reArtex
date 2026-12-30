package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enrich"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/playwrightguard"
	"github.com/Autumn-27/artex/traffic"
	actool "github.com/Autumn-27/norma/tool"
)

// Task is one engagement: a description + goal + its own exploration store,
// sharing the process-wide asset store. ID is the PG task id as a string; ExpID
// is the exploration the task owns.
type Task struct {
	ID           string `json:"id"`
	ExpID        int64  `json:"exploration_id"`
	Name         string `json:"name"` // 可选任务名称;空=未命名
	CategoryID   *int64 `json:"category_id,omitempty"`
	CategoryName string `json:"category_name,omitempty"`
	PinnedAt     int64  `json:"pinned_at,omitempty"`
	Description  string `json:"description"`
	Goal         string `json:"goal"`
	CreatedAt    int64  `json:"created_at"`
	CompletedAt  int64  `json:"completed_at,omitempty"` // 进入终态的 unix 秒;0=未完成
	Paused       bool   `json:"paused"`
	Queued       bool   `json:"queued"` // 因并发上限被挂起、等待空位自动启动;true=尚未开跑
	// QueuedAt is an internal Unix-nanosecond ordering key. It is deliberately
	// finer than CreatedAt so several tasks enqueued in the same second retain
	// their real FIFO order.
	QueuedAt           int64   `json:"queued_at,omitempty"`
	QueueMode          string  `json:"queue_mode,omitempty"`
	ParentRef          string  `json:"parent_ref,omitempty"`     // 父任务 id(编排 spawn 记录)
	LLMProfileID       *int64  `json:"llm_profile_id,omitempty"` // 指定运行本任务 planner/worker 的 LLM 配置;nil=用全局激活配置
	LLMProfileIDs      []int64 `json:"llm_profile_ids,omitempty"`
	ActiveLLMProfileID *int64  `json:"active_llm_profile_id,omitempty"`
	LLMChainRevision   int64   `json:"-"`
	LLMFailoverState   string  `json:"llm_failover_state,omitempty"`
	LLMFailoverReason  string  `json:"llm_failover_reason,omitempty"`
	SourceTaskIDs      []int64 `json:"source_task_ids,omitempty"`
	CompanyIDs         []int64 `json:"company_ids,omitempty"`
	Status             string  `json:"status"` // persisted lifecycle status (done/failed/timeout 为终态；空/其它则由运行态推导)
	// 任务级超时(见 docs/任务级超时与收尾设计.md)。DeadlineAt/FirstRunAt 为 unix 秒,0=未设/未运行。
	TimeoutSeconds       int                    `json:"timeout_seconds"`
	PlanHeartbeatSeconds int                    `json:"plan_heartbeat_seconds"` // planner 心跳触发间隔(秒)
	CoverageEnabled      bool                   `json:"coverage_enabled"`       // 资产覆盖度功能开关(创建时定,默认开)
	ScopeConfigured      bool                   `json:"scope_configured"`       // seed 是否配好 scope;false=详情页「scope 未配置」横幅（H1）
	FirstRunAt           int64                  `json:"first_run_at,omitempty"`
	DeadlineAt           int64                  `json:"deadline_at,omitempty"`
	Store                *pgdb.ExplorationStore `json:"-"`
	Guard                *guard.Guard           `json:"-"`
	notify               chan struct{}
	// workerWake 是空闲 worker 的广播唤醒面（D-06，0.15.132）：close 即全员唤醒，
	// 随后换新 channel——广播语义没有单令牌的消费者竞争/合并丢失问题，与 notify
	// （planner 专用唤醒）正交，planner 的既有语义零改动。
	workerWakeMu sync.Mutex
	workerWake   chan struct{}
	lifecycleMu  sync.RWMutex
	llmMu        sync.RWMutex

	// pendingTriggers accumulates the concrete changes (worker done / finding) that
	// fired planning rounds since the last one consumed them. The debounce coalesces
	// a burst into one round, so several may pile up before drainTriggers() clears them.
	trigMu          sync.Mutex
	pendingTriggers []agent.TriggerEvent
}

// taskLifecycleState is an internally consistent view of the mutable task
// lifecycle and inherited-scope context. Callers must use lifecycleSnapshot and
// updateLifecycle instead of reading or writing the corresponding Task fields
// directly after the task has been published by Manager.
type taskLifecycleState struct {
	Name          string
	PinnedAt      int64
	Status        string
	Paused        bool
	Queued        bool
	QueuedAt      int64
	QueueMode     string
	CompletedAt   int64
	FirstRunAt    int64
	DeadlineAt    int64
	SourceTaskIDs []int64
	CompanyIDs    []int64
	CategoryID    *int64
	CategoryName  string
}

func (t *Task) lifecycleSnapshot() taskLifecycleState {
	if t == nil {
		return taskLifecycleState{}
	}
	t.lifecycleMu.RLock()
	defer t.lifecycleMu.RUnlock()
	return t.lifecycleSnapshotLocked()
}

func (t *Task) lifecycleSnapshotLocked() taskLifecycleState {
	return taskLifecycleState{
		Name:          t.Name,
		PinnedAt:      t.PinnedAt,
		Status:        t.Status,
		Paused:        t.Paused,
		Queued:        t.Queued,
		QueuedAt:      t.QueuedAt,
		QueueMode:     t.QueueMode,
		CompletedAt:   t.CompletedAt,
		FirstRunAt:    t.FirstRunAt,
		DeadlineAt:    t.DeadlineAt,
		SourceTaskIDs: append([]int64(nil), t.SourceTaskIDs...),
		CompanyIDs:    append([]int64(nil), t.CompanyIDs...),
		CategoryID:    cloneInt64Ptr(t.CategoryID),
		CategoryName:  t.CategoryName,
	}
}

func (t *Task) updateLifecycle(update func(*taskLifecycleState)) {
	if t == nil || update == nil {
		return
	}
	t.lifecycleMu.Lock()
	state := t.lifecycleSnapshotLocked()
	update(&state)
	t.Name = state.Name
	t.PinnedAt = state.PinnedAt
	t.Status = state.Status
	t.Paused = state.Paused
	t.Queued = state.Queued
	t.QueuedAt = state.QueuedAt
	t.QueueMode = state.QueueMode
	t.CompletedAt = state.CompletedAt
	t.FirstRunAt = state.FirstRunAt
	t.DeadlineAt = state.DeadlineAt
	t.SourceTaskIDs = append(t.SourceTaskIDs[:0], state.SourceTaskIDs...)
	t.CompanyIDs = append(t.CompanyIDs[:0], state.CompanyIDs...)
	t.CategoryID = cloneInt64Ptr(state.CategoryID)
	t.CategoryName = state.CategoryName
	t.lifecycleMu.Unlock()
}

type taskLLMState struct {
	ProfileID      *int64
	ProfileIDs     []int64
	ActiveID       *int64
	ChainRevision  int64
	FailoverState  string
	FailoverReason string
}

func cloneInt64Ptr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (t *Task) llmStateSnapshot() taskLLMState {
	t.llmMu.RLock()
	defer t.llmMu.RUnlock()
	return taskLLMState{
		ProfileID:      cloneInt64Ptr(t.LLMProfileID),
		ProfileIDs:     append(make([]int64, 0, len(t.LLMProfileIDs)), t.LLMProfileIDs...),
		ActiveID:       cloneInt64Ptr(t.ActiveLLMProfileID),
		ChainRevision:  t.LLMChainRevision,
		FailoverState:  t.LLMFailoverState,
		FailoverReason: t.LLMFailoverReason,
	}
}

func (t *Task) setLLMState(profileID, activeID *int64, profileIDs []int64, revision int64, state, reason string) bool {
	t.llmMu.Lock()
	defer t.llmMu.Unlock()
	if revision < t.LLMChainRevision {
		return false
	}
	t.LLMProfileID = cloneInt64Ptr(profileID)
	t.ActiveLLMProfileID = cloneInt64Ptr(activeID)
	t.LLMProfileIDs = append(t.LLMProfileIDs[:0], profileIDs...)
	t.LLMChainRevision = revision
	t.LLMFailoverState = state
	t.LLMFailoverReason = reason
	return true
}

// DeleteTaskOptions controls cleanup of data stored outside the task's own
// exploration graph. All options default to false for backward compatibility.
type DeleteTaskOptions struct {
	DeleteAssets     bool `json:"delete_assets"`
	DeleteTraffic    bool `json:"delete_traffic"`
	DeleteFiles      bool `json:"delete_files"`
	DeleteFindings   bool `json:"delete_findings"`
	DeleteLLMRecords bool `json:"delete_llm_records"`
}

// DeleteTaskResult makes destructive cleanup auditable to API callers.
type DeleteTaskResult struct {
	Deleted           string `json:"deleted"`
	AssetsDeleted     int64  `json:"assets_deleted"`
	AssetsDetached    int64  `json:"assets_detached"`
	TrafficDeleted    int64  `json:"traffic_deleted"`
	FilesDeleted      bool   `json:"files_deleted"`
	FindingsDeleted   int64  `json:"findings_deleted"`
	LLMRecordsDeleted int64  `json:"llm_records_deleted"`
	CleanupWarning    string `json:"cleanup_warning,omitempty"`
}

// Manager owns the PostgreSQL data source (asset graph + every task's exploration
// graph + config) and the in-memory set of task handles.
type Manager struct {
	dir         string
	pg          *pgdb.DB
	assets      *pgdb.AssetStore
	traffic     *traffic.Traffic       // process-wide recording proxy (may be nil)
	enrich      *enrich.Engine         // engine-side asset auto-completion (DNS/HTTP)
	interceptor *intercept.Interceptor // user-configured tool-call interception rules
	chainHop    *ChainHopper           // 攻击链续跳确定性派发器（D-08-W2；nil=未装配）

	companyMu sync.Mutex // serializes task/company-scope commits with live handle registration
	// taskStateMu preserves commit order between PostgreSQL lifecycle writes and
	// their in-memory mirrors. lifecycleMu makes snapshots race-free, but without
	// this outer write lock an older request could commit first and publish last.
	taskStateMu sync.Mutex
	mu          sync.RWMutex
	tasks       map[string]*Task
	active      string
	trafficOn   bool // 流量捕获开关（默认关；settings.traffic_capture）
	llmRecOn    bool // LLM 录制开关（默认关；settings.llm_record）
	// 联网搜索开关与来源（默认关；settings.web_search_*）。brave-free 需要 braveKey；tavily 需要 tavilyKey。
	// webSearchProxy 是独立出口代理(http/https/socks5)，与记录流量的 MITM 代理无关。
	webSearchOn      bool
	webSearchBackend string
	braveKey         string
	tavilyKey        string
	webSearchProxy   string
	// globalProxy is the egress proxy all target traffic routes through
	// (http/https/socks5, optional user:pass). Empty = direct. When traffic
	// capture is on it becomes the MITM's upstream; when capture is off it is
	// injected into agent bash env / WebFetch directly. See ProxyAddr.
	globalProxy string

	// sup 是任务监督器（D-01）。懒装配（Supervisor() 首次调用时），事件面是否
	// 被消费由 supervisorEnabled 决定——装配与开关是两件事：监督器先就位，
	// 开关打开前任何事件发出点都不得消费它（D-01A 起的批次边界）。
	sup     *Supervisor
	supOnce sync.Once

	// TaskHeadlineGen 是终态总结一句话的生成器（J-05，0.15.223）。Server 装配期
	// 注入（激活 profile 的一次性 Complete）；nil = 无模型形态，模板兜底。签名见
	// server/task_summary.go 的 HeadlineGen。
	TaskHeadlineGen HeadlineGen

	// OnTerminalCommitted 在终态（done/failed/timeout）成功落库后回调
	//（TIMEOUT-ENFORCE-1）：宿主据此取消仍在运行的 Planner/Worker 执行。
	// 只在真正提交终态（won=true 或 SetStatus 成功）时调用；不得做 DB 工作
	//（调用方持有 taskStateMu）。
	OnTerminalCommitted func(taskID int64, status string)

	// mitmRuns 是按项目的 MITM 代理注册表（L-04，0.15.242）：projectID → 运行中
	// 实例。同项目不并存；生命周期（启动/停止/收尾）都在 server/mitm_api.go。
	mitmMu   sync.Mutex
	mitmRuns map[int64]*mitmRun
}

// Settings keys the UI toggles at runtime.
const (
	settingTrafficCapture      = "traffic_capture"
	settingAgentTrafficBinding = "agent_traffic_binding"
	settingSodReviewTtlHours   = "sod_review_ttl_hours" // needs_review 过期闸 TTL（小时，默认 24）
	// settingCacheMessages（0.15.12）：消息尾 cache_control 断点开关（Anthropic 格式
	// 专属，默认关）。放 settings 而非 profile 列——免迁移，三条装配路径一处生效。
	settingCacheMessages = "cache_messages"
	// settingCrossTaskReference（0.15.12）：同目标参考段开关（默认开）。注入的是
	// 兄弟任务的既往探索摘要（仅供参照、不做主线）；0 = 整体关闭。
	settingCrossTaskReference = "cross_task_reference"
	// settingLegacyAutoAccept（0.15.12，默认关）：蒸馏产物中 fingerprint_summary
	// （事实性目标画像）直接 accepted 入池，缓解 /legacy 人工评审瓶颈。
	settingLegacyAutoAccept = "legacy_auto_accept"
	// settingAutoScaling（0.15.17，默认关）：执行档位自动升降缩放（planner 轮界
	// 评估：高危发现/连续失败升档，熔断预算 70% 降档；3 轮冷却滞回）。
	settingAutoScaling      = "auto_scaling"
	settingWebSearchOn      = "web_search_enabled"
	settingWebSearchBackend = "web_search_backend"
	settingBraveKey         = "brave_search_api_key"
	settingTavilyKey        = "tavily_search_api_key"
	settingWebSearchProxy   = "web_search_proxy"
	// settingGlobalProxy is the global egress proxy for all target traffic
	// (http/https/socks5). Empty = direct. Distinct from web_search_proxy (which
	// only routes the search backend) and the per-profile LLM proxy.
	settingGlobalProxy = "global_proxy"
	settingWorkers     = "workers"
	settingLLMRecord   = "llm_record"
	// LLM 轮询(故障转移)。默认关闭——开启后走「全局激活配置」的 agent 在当前配置
	// 不可用(余额不足/key 失效/限流/服务异常)时自动切到下一个配置。
	// settingLLMPoolBindFallback 仅在轮询开启时有意义:默认关闭,即 agent/任务显式
	// 绑定了某个配置就只用它、失败即失败;开启后绑定的配置失败也会回落到轮询链。
	settingLLMPoolOn           = "llm_pool_enabled"
	settingLLMPoolBindFallback = "llm_pool_bind_fallback"
	// 任务并发上限:开关 + 上限数。默认关闭;开启后默认上限 5(见 defaultConcurrencyLimit)。
	settingConcurrencyOn    = "task_concurrency_enabled"
	settingConcurrencyLimit = "task_concurrency_limit"
	// 实验功能:noa 模型驱动上下文压缩(norma v0.4.0)。默认关闭——开启后平台接入的四类
	// agent(planner/worker/主 agent/对话)由 noa 接管上下文压缩,取代内置 compaction。
	// 每 run 读一次,切换只影响之后启动的 run。
	settingNoaCompaction = "noa_compaction"
	// defaultWebSearchBackend is used when web search is on but no backend was picked.
	defaultWebSearchBackend = "ddgs"
	// deepSeekWebSearchBackend borrows the active LLM profile instead of its own
	// key, so it only works on an anthropic-format profile pointed at DeepSeek.
	deepSeekWebSearchBackend = "deepseek"
	// defaultWorkers is the concurrent work-agent count when the setting is unset.
	defaultWorkers = 3
	// defaultConcurrencyLimit is the simultaneous-running-task cap when the feature
	// is enabled but no explicit limit was saved.
	defaultConcurrencyLimit = 5
)

// ConcurrencyLimit returns whether the simultaneous-running-task cap is enabled and
// its limit (default 5 when enabled but unset). limit is always >=1 when enabled.
func (m *Manager) ConcurrencyLimit() (enabled bool, limit int) {
	on, _, _ := m.pg.GetSetting(settingConcurrencyOn)
	if strings.TrimSpace(on) != "true" {
		return false, 0
	}
	limit = defaultConcurrencyLimit
	if v, ok, _ := m.pg.GetSetting(settingConcurrencyLimit); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 {
			limit = n
		}
	}
	return true, limit
}

// SetConcurrency persists the running-task concurrency cap. limit<1 is clamped to 1.
func (m *Manager) SetConcurrency(enabled bool, limit int) error {
	if limit < 1 {
		limit = defaultConcurrencyLimit
	}
	if err := m.pg.SetSetting(settingConcurrencyLimit, strconv.Itoa(limit)); err != nil {
		return err
	}
	return m.pg.SetSetting(settingConcurrencyOn, strconv.FormatBool(enabled))
}

// ---------- 运行档位人工通道（D-03-W2，0.15.143）----------

// SetTaskRunProfile 是人工改档通道（D-03-W3 API 的服务端入口）：读旧档（无记录
// 按默认 L1 计）→ Upsert（乐观锁，ErrRunProfileVersionConflict 原样上抛）→
// 变更审计恰一条（action=run_profile.changed，Actor 与 payload.updated_by 同为
// 人工账号——Upsert 通道拒绝空 operator，两层同源）。
//
// 审计写失败不掩盖变更事实：档位已生效，错误原样上抛给调用方（W3 决定 HTTP
// 语义），同时日志报警——特权变更的审计缺口必须可见，不得静默。
func (m *Manager) SetTaskRunProfile(taskID int64, level string, expectedVersion int, operator string) (string, error) {
	if m == nil || m.pg == nil {
		return "", fmt.Errorf("run profile: manager 未就绪")
	}
	old, err := m.pg.GetOrDefaultRunProfile(taskID)
	if err != nil {
		return "", err
	}
	if err := m.pg.UpsertRunProfile(&pgdb.RunProfile{TaskID: taskID, Level: level}, expectedVersion, operator); err != nil {
		return old.Level, err
	}
	payload, _ := json.Marshal(map[string]any{
		"task_id": taskID, "old_level": old.Level, "new_level": level, "updated_by": operator,
	})
	if _, err := m.pg.AppendAuditEvent(pgdb.AuditEvent{
		Actor: operator, ToolName: "run_profile", Action: "run_profile.changed",
		Reason:  fmt.Sprintf("运行档位 %s → %s", old.Level, level),
		Payload: payload,
	}); err != nil {
		log.Printf("[run-profile] task %d 档位变更审计写入失败（变更已生效，请人工核对审计链）: %v", taskID, err)
		return old.Level, fmt.Errorf("档位已变更但审计写入失败: %w", err)
	}
	return old.Level, nil
}

// Workers returns the configured concurrent work-agent count (default 3). Read
// per-task at engine.Run, so a change applies to tasks started afterwards.
func (m *Manager) Workers() int {
	v, ok, err := m.pg.GetSetting(settingWorkers)
	if err != nil || !ok {
		return defaultWorkers
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return defaultWorkers
	}
	return n
}

// SetWorkers persists the concurrent work-agent count. Values <=0 are rejected.
func (m *Manager) SetWorkers(n int) error {
	if n <= 0 {
		return fmt.Errorf("workers 必须 >0")
	}
	return m.pg.SetSetting(settingWorkers, strconv.Itoa(n))
}

// Enrich returns the asset auto-completion engine (may be nil if init failed).
func (m *Manager) Enrich() *enrich.Engine { return m.enrich }

// NewManager connects to PostgreSQL and, if proxyAddr is non-empty, starts the
// traffic-recording proxy. PostgreSQL is required (it is the single data source).
func NewManager(dir, proxyAddr string) (*Manager, error) {
	// Resolve the data dir to an ABSOLUTE path up front. Every data path derives
	// from it — notably the MITM CA cert, whose path is injected into worker shells
	// (SSL_CERT_FILE/CURL_CA_BUNDLE) and read by WebFetch. A relative path (the
	// default is "./data" under `go run`) only resolves when the current working
	// directory happens to match, so curl/WebFetch in a different CWD fail to load
	// the CA → TLS to the proxy breaks (curl 000 / EOF). Absolute makes it CWD-proof.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	dsn, source, err := pgdb.DSN()
	if err != nil {
		return nil, err
	}
	log.Printf("[pg] 数据库配置来源: %s", source)
	pg, err := pgdb.Open(dsn)
	if err != nil {
		return nil, err
	}
	if err := pg.RecoverFindingRetests(); err != nil {
		pg.Close()
		return nil, fmt.Errorf("recover finding retests: %w", err)
	}
	if err := pg.EnsureLLMRecordsTable(); err != nil {
		log.Printf("[llmrec] create table: %v", err)
	}
	if err := pg.EnsureLLMUsageTable(); err != nil {
		log.Printf("[llmusage] create table: %v", err)
	}
	if err := pg.EnsureMetricsSchema(); err != nil {
		log.Printf("[metrics] create schema: %v", err)
	}
	// 主密钥不得落在数据目录里：那是 agent 的工作区根，agent 读得到就等于
	// 没加密。位置不对就拒绝启动 —— 静默继续只会让人以为加密生效了。
	if err := config.MasterKeyOutsideDir(dir); err != nil {
		pg.Close()
		return nil, err
	}
	// 历史明文 LLM key 行迁移成密文（未配主密钥时是 no-op，既有部署照旧工作）。
	if n, err := pg.MigrateLLMProfileKeys(); err != nil {
		log.Printf("[security] LLM key 迁移失败: %v", err)
	} else if n > 0 {
		log.Printf("[security] 已把 %d 行 LLM key 迁移为密文", n)
	}
	// A-05：审计链 HMAC——密钥=主密钥的审计域派生值（DeriveAuditKey），构造后
	// 注入一次：只进进程内存，不落库、不进 settings、不进日志。未配主密钥是合法
	// 过渡态（与 LLM key 加密同口径）：新写入暂用旧无密钥 SHA-256 并告警——无密钥
	// 链挡得住改行、挡不住持写权限者整条重算，HMAC 才是本项的目的。
	if mk, err := config.MasterKey(); err != nil {
		log.Printf("[audit] 主密钥读取失败，审计链暂用无密钥 SHA-256: %v", err)
	} else if len(mk) == 0 {
		log.Printf("[audit] 未配置 %s：审计链暂用无密钥 SHA-256（可被持 DB 写权限者重算）；配置主密钥后重启即升级为 HMAC", config.MasterKeyFileEnv)
	} else {
		pg.WithAuditKey(pgdb.DeriveAuditKey(mk))
		if err := pg.MigrateAuditChainToHMAC(); err != nil {
			// 旧链已断等迁移失败：不阻塞启动（追加照常），但必须显眼——这是要人工看的结论。
			log.Printf("[audit][error] 审计链 HMAC 迁移未完成，请人工核查: %v", err)
		} else {
			log.Printf("[audit] 审计链已启用 HMAC-SHA256（密钥来源：%s；存量链已验证并写创世锚点）", config.MasterKeyFileEnv)
		}
	}
	m := &Manager{dir: dir, pg: pg, assets: pg.Assets(), tasks: map[string]*Task{},
		interceptor: intercept.New(pg), mitmRuns: map[int64]*mitmRun{}}
	wireToolDenialRecorder(m.interceptor)
	// D-08-W2（0.15.138）：攻击链续跳派发器装配 + validate_finding confirmed 的
	// db 回调注入（一处覆盖三条 agent lane 的 verifier 工具）。人工分诊触发点
	// 在分诊处理器单独接线（server.go）。回调只发信号，派发决策全在 ChainHopper。
	m.chainHop = &ChainHopper{m: m}
	pgdb.SetChainHopNotify(func(findingNodeID int64) {
		m.chainHop.OnFindingConfirmedByNode(findingNodeID)
	})
	if proxyAddr != "" {
		tr, err := traffic.Open(filepath.Join(dir, "traffic"), proxyAddr)
		if err != nil {
			log.Printf("[traffic] disabled: %v", err)
		} else {
			// 卡3：反向保护——traffic 与 blobstore 共用 <dataDir>/traffic/_blobs，
			// traffic GC 删前只读询问 PG blobstore_refs，读错 fail-closed 不删。
			tr.SetBlobProtected(func(hash string) (bool, error) {
				return blobstoreRefsProtected(pg, hash)
			})
			// 注入出网范围判定：带任务身份的请求按「该任务已收录资产的 host」放行，
			// 范围查不到就拒（fail-closed）。
			//
			// 为什么现在才接：SetEgressScope 此前只在 traffic 包的测试里被调用过，
			// 生产路径上 egressScope() 恒为 nil ⇒ egressHostAllowed 直接返回
			// 「出网范围判定未接线」⇒ 【所有带任务身份的出网都被拒绝】。也就是说
			// 范围校验从未真正生效，worker 的出网反而是全拒的。
			//
			// 接线只放宽不收紧：未接线的语义是「带身份 ⇒ 全拒」，接上后变成
			// 「带身份 ⇒ 范围内放行、范围外拒绝」，且范围判定不可用时仍拒绝。
			tr.SetEgressScope(traffic.DBEgressScope{PG: pg})
			// 任务 2.2：allowlist/非静态过滤命中的流量纯 Go 提取入资产图并锚定
			// 探索图（写侧仍走同一 egressScope/TrafficScopeHosts 单一 allowlist 源）。
			tr.SetExchangeAssetIngestor(traffic.DBAssetIngestor{PG: pg})
			// T6（方案 v10 §6 三期）②：CONNECT 端口白名单的追加端口来源——settings
			// egress_allowed_ports（逗号分隔端口号；空 = 只默认 443）。带 10s TTL
			// 缓存：CONNECT 高频，逐条打库会拖垮代理；读失败沿用上次结果（首次
			// 失败按空表，即只默认白名单——fail-closed 不因配置故障而放宽）。
			tr.SetEgressPortsSource(egressAllowedPortsSource(pg))
			// A-01：平台通道白名单——「未归属」出网翻转为默认拒绝后的唯一例外面。
			// 启动期从 ARTEX_PLATFORM_CHANNELS 指向的 JSON 文件装载（operator 配置，
			// 不进热改面：绕过范围校验的口子不能靠点鼠标开）；文件不存在或解析失败
			// 都按空白名单处理 ⇒ 未归属出网全部拒绝（fail-closed：坏配置只会更严，
			// 不会更松）。
			chSet, chErr := traffic.LoadPlatformChannels(os.Getenv(traffic.EnvPlatformChannels))
			tr.SetPlatformChannels(chSet)
			if chErr != nil {
				log.Printf("[traffic] 平台通道白名单装载失败，按空白名单处理（未归属出网将全部拒绝）: %v", chErr)
			}
			log.Printf("[traffic] 平台通道白名单：%d 条在册通道（%s 指向 JSON 文件；空白名单=未归属出网全拒）",
				chSet.Count(), traffic.EnvPlatformChannels)

			err = tr.RecoverHostDeleteStages(func(_ int64, taskID int64) (bool, error) {
				if taskID <= 0 {
					return false, errors.New("归档流量暂存日志缺少任务 ID")
				}
				task, taskErr := pg.GetTask(taskID)
				if taskErr != nil {
					return false, taskErr
				}
				// Archived/permanently deleted tasks are hidden from GetTask. A
				// restored task is visible and needs the staged traffic put back.
				return task == nil, nil
			})
			if err != nil {
				_ = tr.Close()
				_ = pg.Close()
				return nil, fmt.Errorf("recover traffic delete staging: %w", err)
			}
		}
		if tr != nil {
			m.traffic = tr
			go func() {
		defer serverRecover("manager")()
				log.Printf("[traffic] recording proxy on %s (set HTTP_PROXY=%s + trust _ca CA)", proxyAddr, tr.ProxyAddr())
				if err := tr.Start(); err != nil {
					log.Printf("[traffic] proxy stopped: %v", err)
				}
			}()
		}
	}
	// Asset auto-completion engine (§5): HTTP probes routed through the recording
	// proxy (via m.ProxyAddr, which honors the traffic-capture toggle).
	m.trafficOn = pg.GetBool(settingTrafficCapture, false)
	// LLM 录制开关（默认关）。录制器每次调用时读取此标志。
	m.llmRecOn = pg.GetBool(settingLLMRecord, false)
	// Load persisted web-search config (default: off, ddgs).
	m.webSearchOn = pg.GetBool(settingWebSearchOn, false)
	if v, ok, _ := pg.GetSetting(settingWebSearchBackend); ok && v != "" {
		m.webSearchBackend = v
	} else {
		m.webSearchBackend = defaultWebSearchBackend
	}
	if v, ok, _ := pg.GetSetting(settingBraveKey); ok {
		m.braveKey = v
	}
	if v, ok, _ := pg.GetSetting(settingTavilyKey); ok {
		m.tavilyKey = v
	}
	if v, ok, _ := pg.GetSetting(settingWebSearchProxy); ok {
		m.webSearchProxy = v
	}
	// Global egress proxy (default: direct). When capture is on, feed it to the
	// MITM as its upstream so recorded traffic exits through it; when capture is
	// off, ProxyAddr hands it to agents directly (bash env / WebFetch).
	if v, ok, _ := pg.GetSetting(settingGlobalProxy); ok {
		m.globalProxy = strings.TrimSpace(v)
	}
	if m.traffic != nil {
		if err := m.traffic.SetUpstreamProxy(m.globalProxy); err != nil {
			log.Printf("[proxy] 全局代理 %q 无效，已忽略: %v", m.globalProxy, err)
		}
	}
	m.enrich = enrich.New(m.assets, m.ProxyAddr, 4)
	// Reconcile the seeded browser MCP with the persisted capture state, so a
	// restart with capture already on keeps Playwright routed through the proxy.
	m.syncBrowserMCPProxy()
	return m, nil
}

// TrafficEnabled reports whether traffic capture is on (default off). When off,
// no proxy/traffic tools/prompt are injected into agents (nothing is recorded).
func (m *Manager) TrafficEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.trafficOn
}

// SetTrafficEnabled persists and applies the traffic-capture toggle. Callers must
// rebuild the agents (applyLLM) afterwards so the new proxy/tools/prompt take hold.
func (m *Manager) SetTrafficEnabled(on bool) error {
	if err := m.pg.SetBool(settingTrafficCapture, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.trafficOn = on
	m.mu.Unlock()
	// Inject (on) or strip (off) the recording proxy + CA on the browser MCP so
	// Playwright routes through the MITM. Must run after the flag flip above, since
	// ProxyAddr/ProxyCACert honor it. putSettings rebuilds agents next (applyLLM),
	// which re-spawns the MCP with the new args/env.
	m.syncBrowserMCPProxy()
	return nil
}

// LLMRecordEnabled reports whether LLM request/response recording is on
// (默认关；settings.llm_record). The recorder consults this per call, so the
// toggle takes effect immediately without rebuilding agents.
func (m *Manager) LLMRecordEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.llmRecOn
}

// SetLLMRecordEnabled persists and applies the LLM-record toggle. Effective at
// once — no applyLLM needed, since the recorder reads the flag on every call.
func (m *Manager) SetLLMRecordEnabled(on bool) error {
	if err := m.pg.SetBool(settingLLMRecord, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.llmRecOn = on
	m.mu.Unlock()
	return nil
}

// NoaCompactionEnabled reports whether the experimental noa context-compression
// mechanism is on (默认关；settings.noa_compaction). Read per agent run via the
// injected resolver, so a toggle takes effect on the next run without rebuild.
func (m *Manager) NoaCompactionEnabled() bool {
	return m.pg.GetBool(settingNoaCompaction, false)
}

// SetNoaCompaction persists the noa toggle. Effective on the next agent run —
// the resolver reads it per run, so no rebuild is needed.
func (m *Manager) SetNoaCompaction(on bool) error {
	return m.pg.SetBool(settingNoaCompaction, on)
}

// LLMPoolEnabled reports whether LLM failover ("轮询") is on (默认开：
// 单 profile 时链长 1 与直连等价；多 profile 时故障/额度耗尽自动落到链上下一档，
// 这正是额度耗尽任务停摆事故的解药，不该等人在设置里翻开关。绑定回退
// （llm_pool_bind_fallback）仍默认关——绑定即独占的语义不变。
// settings.llm_pool_enabled。Read when the provider chain is built (applyLLM),
// so a change requires a rebuild — putSettings does that.
func (m *Manager) LLMPoolEnabled() bool {
	if m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingLLMPoolOn, true)
}

// SetLLMPoolEnabled persists the failover toggle. Callers rebuild agents
// (applyLLM) afterwards so it takes effect.
func (m *Manager) SetLLMPoolEnabled(on bool) error { return m.pg.SetBool(settingLLMPoolOn, on) }

// LLMPoolBindFallback reports whether an agent/task that is BOUND to a specific
// profile still falls back to the chain when that profile fails (默认关：绑定即
// 独占，失败即失败). Only meaningful while LLMPoolEnabled.
func (m *Manager) LLMPoolBindFallback() bool {
	if m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingLLMPoolBindFallback, false)
}

// SetLLMPoolBindFallback persists the bound-profile fallback toggle. Callers
// rebuild agents (applyLLM) afterwards.
func (m *Manager) SetLLMPoolBindFallback(on bool) error {
	return m.pg.SetBool(settingLLMPoolBindFallback, on)
}

// WebSearch returns the current web-search config: whether it is enabled, the
// backend ("ddgs" | "brave-free" | "tavily"), the Brave API key, the Tavily API
// key (each empty unless set), and the dedicated egress proxy (empty = direct).
func (m *Manager) WebSearch() (on bool, backend, braveKey, tavilyKey, proxy string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	backend = m.webSearchBackend
	if backend == "" {
		backend = defaultWebSearchBackend
	}
	return m.webSearchOn, backend, m.braveKey, m.tavilyKey, m.webSearchProxy
}

// WebSearchOpts returns the config as the agent-package struct the server pushes
// into each agent. Disabled when off, or when a keyed backend is selected without
// its key (so a half-configured backend never silently drops the tool at session build).
func (m *Manager) WebSearchOpts() agent.WebSearchOpts {
	on, backend, braveKey, tavilyKey, proxy := m.WebSearch()
	if on && backend == "brave-free" && strings.TrimSpace(braveKey) == "" {
		on = false
	}
	if on && backend == "tavily" && strings.TrimSpace(tavilyKey) == "" {
		on = false
	}
	o := agent.WebSearchOpts{Enabled: on, Backend: backend, BraveKey: braveKey, TavilyKey: tavilyKey, Proxy: proxy}
	if backend == deepSeekWebSearchBackend {
		o.DeepSeekBaseURL, o.DeepSeekAPIKey, o.DeepSeekModel = m.deepSeekSearchCreds()
	}
	return o
}

// deepSeekSearchCreds resolves the credentials the "deepseek" search backend
// borrows from the active LLM profile (it has no key of its own). Whether that
// profile can actually drive server-side search — DeepSeek exposes it only on
// the Anthropic-format endpoint — is deliberately NOT validated here: the UI
// states the requirement and the user decides. A profile that can't serve it
// simply fails at search time (or at the settings page's 测试 button), which is
// the same feedback every other backend gives for a bad key.
func (m *Manager) deepSeekSearchCreds() (baseURL, apiKey, model string) {
	p, err := m.pg.ActiveProfile()
	if err != nil || p == nil {
		return "", "", ""
	}
	return p.BaseURL, p.APIKey, p.Model
}

// SetWebSearch persists and applies the web-search settings. braveKey, tavilyKey, and
// proxy are each left untouched when nil (so toggling the switch doesn't wipe a saved
// key/proxy; pass a pointer to "" to clear). Callers must rebuild agents (applyLLM)
// afterwards so the settings take effect.
func (m *Manager) SetWebSearch(on bool, backend string, braveKey, tavilyKey, proxy *string) error {
	backend = strings.TrimSpace(backend)
	if backend == "" {
		backend = defaultWebSearchBackend
	}
	if err := m.pg.SetBool(settingWebSearchOn, on); err != nil {
		return err
	}
	if err := m.pg.SetSetting(settingWebSearchBackend, backend); err != nil {
		return err
	}
	m.mu.Lock()
	m.webSearchOn = on
	m.webSearchBackend = backend
	m.mu.Unlock()
	if braveKey != nil {
		if err := m.pg.SetSetting(settingBraveKey, *braveKey); err != nil {
			return err
		}
		m.mu.Lock()
		m.braveKey = *braveKey
		m.mu.Unlock()
	}
	if tavilyKey != nil {
		if err := m.pg.SetSetting(settingTavilyKey, *tavilyKey); err != nil {
			return err
		}
		m.mu.Lock()
		m.tavilyKey = *tavilyKey
		m.mu.Unlock()
	}
	if proxy != nil {
		p := strings.TrimSpace(*proxy)
		if err := m.pg.SetSetting(settingWebSearchProxy, p); err != nil {
			return err
		}
		m.mu.Lock()
		m.webSearchProxy = p
		m.mu.Unlock()
	}
	return nil
}

// browserMCPName is the seeded Playwright MCP whose proxy args + CA env are kept
// in sync with the traffic-capture toggle.
//
// BROWSER-1（0.18.96）：值从历史的 "browser" 改为真正启用且全 agent 可见的
// "playwright-cli"。旧 "browser" 行用 npx 启动，在 stdio 命令守卫下即使启用也连不上；
// 标识符名保留（既有测试引用它），只改值。
const browserMCPName = "playwright-cli"

// mcpLogRedactRaw 用统一的 MCP 脱敏器把可能含凭据的路径/地址打码后再记日志。
// target 的 EnvFile 路径会被整段抹掉；URL 形态走 redactExternalTransportError
// 剥 userinfo/query/fragment，裸路径则借 target.EnvFile 精确替换兜底。
func mcpLogRedactRaw(raw string, target *pgdb.MCPServer) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return mcpRedactDiscoverError(errors.New(raw), target)
}

// syncBrowserMCPProxy reconciles the seeded browser MCP's proxy args + CA env with
// the current traffic-capture state: capture on → route Playwright through the
// recording proxy (--proxy-server) and trust its MITM CA (NODE_EXTRA_CA_CERTS);
// capture off → strip both. Idempotent, and a no-op if the user deleted/renamed the
// MCP. Must be called WITHOUT m.mu held (ProxyAddr/ProxyCACert take the lock).
func (m *Manager) syncBrowserMCPProxy() {
	servers, err := m.pg.ListMCP()
	if err != nil {
		log.Printf("[mcp] browser 代理同步: 读取 MCP 列表失败: %s", mcpRedactDiscoverError(err, nil))
		return
	}
	var srv *pgdb.MCPServer
	for _, s := range servers {
		if s.Name == browserMCPName {
			srv = s
			break
		}
	}
	if srv == nil {
		return // user removed/renamed it — leave it alone
	}

	proxy := m.ProxyAddr()  // "" when capture off
	cert := m.ProxyCACert() // "" when capture off

	// 架构交付 2.1：浏览器 MCP 会话隔离参数必须在启动命令装配处钉住
	// （--isolated；剔除与它互斥的 --user-data-dir），与 --headless/代理/CA 兼容。
	origArgs := stripProxyArgs(decodeStrSlice(srv.Args))
	args := playwrightguard.EnsureMCPIsolation(origArgs, "")
	if len(args) < len(origArgs) {
		log.Printf("[mcp] %s 已剔除持久化 --user-data-dir 并强制 --isolated（每会话独立内存 profile，cookie/localStorage 不跨任务共享）", srv.Name)
	}
	if proxy != "" {
		args = append(args, "--proxy-server", proxy)
	}
	srv.Args = encodeJSON(args)
	// env_file 模式（0.17.4 迁移口径）下本函数的 env 列回写不生效——连接期整个
	// env 以文件为准，写进 env 列的 NODE_EXTRA_CA_CERTS 会被文件覆盖。此处不静默
	// 乱写：args 照常同步（--proxy-server 与 env 无关），env 面跳过并留痕，提示
	// 把 NODE_EXTRA_CA_CERTS 并入 env_file（fail-visible，不伪装成同步成功）。
	if srv.EnvFile != "" {
		if cert != "" {
			log.Printf("[mcp] browser MCP 的 env 走 %s：捕获代理 CA 无法写 env 列——请把 NODE_EXTRA_CA_CERTS 指向 %s 并入该文件，否则浏览器不信任捕获代理证书",
				mcpLogRedactRaw(srv.EnvFile, srv),
				mcpLogRedactRaw(cert, &pgdb.MCPServer{EnvFile: cert}))
		}
	} else {
		env := decodeStrMap(srv.Env)
		delete(env, "NODE_EXTRA_CA_CERTS")
		if proxy != "" && cert != "" {
			env["NODE_EXTRA_CA_CERTS"] = cert
		}
		srv.Env = encodeJSON(env)
	}
	if _, err := m.pg.SaveMCP(srv); err != nil {
		log.Printf("[mcp] browser 代理同步失败: %s", mcpRedactDiscoverError(err, srv))
		return
	}
	if proxy != "" {
		log.Printf("[mcp] browser MCP 已挂捕获代理 %s (CA %s)",
			mcpLogRedactRaw(proxy, srv), mcpLogRedactRaw(cert, &pgdb.MCPServer{EnvFile: cert}))
	} else {
		log.Printf("[mcp] browser MCP 已移除捕获代理配置")
	}
}

// stripProxyArgs removes any --proxy-server/--proxy-bypass flags (both "--flag val"
// and "--flag=val" forms) so they can be re-added cleanly from current state,
// without mutating the input slice.
func stripProxyArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--proxy-server" || a == "--proxy-bypass" {
			i++ // skip the following value too
			continue
		}
		if strings.HasPrefix(a, "--proxy-server=") || strings.HasPrefix(a, "--proxy-bypass=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func decodeStrSlice(raw json.RawMessage) []string {
	var out []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func decodeStrMap(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func encodeJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// HostTools are runtime host-provided tools added to EVERY agent's base list (via
// ToolAugment); the tools table then filters them per-agent binding. Currently the
// traffic tools, gated by the global capture switch: empty when capture is off, so
// no agent gets traffic_search/traffic_get regardless of binding.
func (m *Manager) HostTools() []actool.CoreTool {
	if m.traffic == nil || !m.TrafficEnabled() {
		return nil
	}
	// 流量库全局共享，读它必须先过范围门。HostTools 是流量工具唯一的出口，
	// 范围门在这里注入（判定本身复用平台共享的 scope 层，不在这里另写一套）。
	m.traffic.SetScopeGate(trafficScopeGate{pg: m.pg})
	return m.traffic.Tools()
}

func (m *Manager) Assets() *pgdb.AssetStore  { return m.assets }
func (m *Manager) PG() *pgdb.DB              { return m.pg }
func (m *Manager) Traffic() *traffic.Traffic { return m.traffic }

// ProxyAddr returns the egress proxy address agents route target traffic through:
//   - capture ON  → the recording MITM proxy (which itself exits via the global
//     proxy when one is set); agents also get its CA (see ProxyCACert).
//   - capture OFF → the global egress proxy directly (empty CA — real target
//     certs), or "" when no global proxy is set (direct, no recording).
//
// So the global proxy takes effect in both modes: at the MITM's upstream when
// capturing, in the agent's own bash env / WebFetch when not.
func (m *Manager) ProxyAddr() string {
	if m.traffic != nil && m.TrafficEnabled() {
		return m.traffic.ProxyAddr()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.globalProxy
}

// ProxyCACert returns the CA cert path agents must trust to verify HTTPS through
// the egress proxy. Non-empty ONLY when traffic capture is on (the MITM re-signs
// certs): the global proxy used directly (capture off) is a plain forwarder that
// preserves real target certs, so no custom CA is needed there. Its emptiness is
// also the worker's "recording off" signal (see workerSystem).
func (m *Manager) ProxyCACert() string {
	if m.traffic == nil || !m.TrafficEnabled() {
		return ""
	}
	return m.traffic.CACertPath()
}

// GlobalProxy returns the configured global egress proxy URL (empty = direct).
func (m *Manager) GlobalProxy() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.globalProxy
}

// SetGlobalProxy validates, persists and applies the global egress proxy
// (http/https/socks5, optional user:pass; empty = direct). It updates the MITM's
// upstream immediately; callers must rebuild agents (applyLLM) afterwards so the
// capture-off path (bash env / WebFetch) picks up the change too.
func (m *Manager) SetGlobalProxy(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if _, err := traffic.ValidateProxyURL(raw); err != nil {
			return err
		}
	}
	if err := m.pg.SetSetting(settingGlobalProxy, raw); err != nil {
		return err
	}
	m.mu.Lock()
	m.globalProxy = raw
	m.mu.Unlock()
	if m.traffic != nil {
		if err := m.traffic.SetUpstreamProxy(raw); err != nil {
			return err
		}
	}
	// Keep the browser MCP's egress in sync with the new global proxy too.
	m.syncBrowserMCPProxy()
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// D-P2-1：先停 enrich 的 4 个 worker（Engine.Close 幂等且 nil 安全）——
	// 本轮新增的 finalizer 不保证在进程退出前执行，必须在 pg.Close 之前显式
	// 收掉，避免 worker 在池已关闭后继续写库。
	if m.enrich != nil {
		m.enrich.Close()
	}
	// L-04（0.15.242）：先停所有项目 MITM 代理——它们的录制索引还开着，必须
	// 在 pg.Close 之前收掉（与全局 traffic 同一收尾顺序）。
	m.closeMitmRuns()
	if m.traffic != nil {
		m.traffic.Close()
	}
	return m.pg.Close()
}

// isTerminalStatus reports whether a task status is terminal (done/failed/timeout).
// Package-local shim over db.IsTerminal so all server files share one definition.
func isTerminalStatus(status string) bool { return pgdb.IsTerminal(status) }

// unixOrZero returns t's unix seconds, or 0 when the time is nil.
func unixOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.Unix()
}

func unixNanoOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixNano()
}

func taskFromPG(pt *pgdb.Task, store *pgdb.ExplorationStore, ic *intercept.Interceptor) *Task {
	return &Task{
		ID: strconv.FormatInt(pt.ID, 10), ExpID: pt.ExplorationID,
		Name:       pt.Name,
		CategoryID: cloneInt64Ptr(pt.CategoryID), CategoryName: pt.CategoryName,
		PinnedAt:    unixOrZero(pt.PinnedAt),
		Description: pt.Description, Goal: pt.Goal, CreatedAt: pt.CreatedAt.Unix(), Paused: pt.Paused, Queued: pt.Queued,
		QueuedAt: unixNanoOrZero(pt.QueuedAt), QueueMode: pt.QueueMode,
		CompletedAt: unixOrZero(pt.CompletedAt), Status: pt.Status, ParentRef: pt.ParentRef,
		LLMProfileID:  pt.LLMProfileID,
		LLMProfileIDs: append([]int64(nil), pt.LLMProfileIDs...), ActiveLLMProfileID: pt.ActiveLLMProfileID,
		LLMChainRevision: pt.LLMChainRevision,
		LLMFailoverState: pt.LLMFailoverState, LLMFailoverReason: pt.LLMFailoverReason,
		SourceTaskIDs:  append([]int64(nil), pt.SourceTaskIDs...),
		CompanyIDs:     append([]int64(nil), pt.CompanyIDs...),
		TimeoutSeconds: pt.TimeoutSeconds, PlanHeartbeatSeconds: pt.PlanHeartbeatSeconds,
		CoverageEnabled: pt.CoverageEnabled, ScopeConfigured: pt.ScopeConfigured,
		FirstRunAt: unixOrZero(pt.FirstRunAt), DeadlineAt: unixOrZero(pt.DeadlineAt),
		Store: store, Guard: guard.NewWithInterceptor(ic), notify: make(chan struct{}, 1),
	}
}

// UpdateTaskMetadata changes list-only task metadata without interrupting any
// planner, main-agent, or worker call.
func (m *Manager) UpdateTaskMetadata(taskID string, patch pgdb.TaskPatch) (*Task, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil, nil
	}
	updated, err := m.pg.UpdateTask(id, patch)
	if err != nil || updated == nil {
		return nil, err
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task == nil {
		return nil, nil
	}
	task.updateLifecycle(func(state *taskLifecycleState) {
		state.Name = updated.Name
		state.PinnedAt = unixOrZero(updated.PinnedAt)
	})
	return task, nil
}

// CreateTask creates a task + its exploration and makes it active.
// timeoutSeconds is the task-level wall-clock budget (0 = 不限时).
func (m *Manager) CreateTask(description, goal string, llmProfileID *int64, timeoutSeconds, planHeartbeatSeconds int) (*Task, error) {
	var ids []int64
	if llmProfileID != nil {
		ids = []int64{*llmProfileID}
	}
	return m.CreateTaskWithOptions(description, goal, pgdb.TaskCreateOptions{
		LLMProfileIDs: ids, TimeoutSeconds: timeoutSeconds, PlanHeartbeatSeconds: planHeartbeatSeconds,
	})
}

func (m *Manager) CreateTaskWithOptions(description, goal string, opts pgdb.TaskCreateOptions) (*Task, error) {
	if len(opts.CompanyIDs) > 0 {
		m.companyMu.Lock()
		defer m.companyMu.Unlock()
	}
	pt, err := m.pg.CreateTaskWithOptions(description, goal, opts)
	if err != nil {
		return nil, err
	}
	t := taskFromPG(pt, m.pg.Exploration(pt.ExplorationID), m.interceptor)
	m.mu.Lock()
	m.tasks[t.ID] = t
	m.active = t.ID
	m.mu.Unlock()
	return t, nil
}

// RenameTaskCategory persists a category name and refreshes every live task DTO
// that references it. taskStateMu keeps this ordered with task reassignment.
func (m *Manager) RenameTaskCategory(id int64, name string) (*pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	category, err := m.pg.RenameTaskCategory(id, name)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			if state.CategoryID != nil && *state.CategoryID == id {
				state.CategoryName = category.Name
			}
		})
	}
	return category, nil
}

// DeleteTaskCategory moves all affected live tasks to the uncategorized bucket.
func (m *Manager) DeleteTaskCategory(id int64) (bool, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	deleted, err := m.pg.DeleteTaskCategory(id)
	if err != nil || !deleted {
		return deleted, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			if state.CategoryID != nil && *state.CategoryID == id {
				state.CategoryID = nil
				state.CategoryName = ""
			}
		})
	}
	return true, nil
}

// SetTaskCategory updates one live task without interrupting its runtime.
func (m *Manager) SetTaskCategory(taskID string, categoryID *int64) (*pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil, pgdb.ErrTaskCategoryTaskNotFound
	}
	category, err := m.pg.SetTaskCategory(id, categoryID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task != nil {
		task.updateLifecycle(func(state *taskLifecycleState) {
			state.CategoryID = cloneInt64Ptr(categoryID)
			state.CategoryName = ""
			if category != nil {
				state.CategoryName = category.Name
			}
		})
	}
	return category, nil
}

// SetTasksCategory applies one category change to several tasks at once. The
// database write and the in-memory refresh share taskStateMu, so a concurrent
// single-task update cannot interleave and leave a live DTO stale. The returned
// set holds the ids that were actually moved; callers report the rest as gone.
func (m *Manager) SetTasksCategory(taskIDs []string, categoryID *int64) (map[string]bool, *pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	numeric := make([]int64, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		id, err := strconv.ParseInt(taskID, 10, 64)
		if err != nil || id <= 0 {
			return nil, nil, pgdb.ErrTaskCategoryTaskNotFound
		}
		numeric = append(numeric, id)
	}
	updatedIDs, category, err := m.pg.SetTasksCategory(numeric, categoryID)
	if err != nil {
		return nil, nil, err
	}
	categoryName := ""
	if category != nil {
		categoryName = category.Name
	}
	updated := make(map[string]bool, len(updatedIDs))
	m.mu.RLock()
	tasks := make([]*Task, 0, len(updatedIDs))
	for _, id := range updatedIDs {
		taskID := strconv.FormatInt(id, 10)
		updated[taskID] = true
		if task := m.tasks[taskID]; task != nil {
			tasks = append(tasks, task)
		}
	}
	m.mu.RUnlock()
	for _, task := range tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			state.CategoryID = cloneInt64Ptr(categoryID)
			state.CategoryName = categoryName
		})
	}
	return updated, category, nil
}

// DeleteCompanyWithAssets keeps the database cascade and live task handles in
// one manager-level critical section. This closes the gap where a task could
// commit its company scope immediately before registration and miss the
// post-delete in-memory sweep.
func (m *Manager) DeleteCompanyWithAssets(id int64, deleteAssets bool) (int64, error) {
	m.companyMu.Lock()
	defer m.companyMu.Unlock()
	assetsDeleted, err := m.pg.Companies().DeleteCompanyWithAssets(id, deleteAssets)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			companyIDs := make([]int64, 0, len(state.CompanyIDs))
			for _, companyID := range state.CompanyIDs {
				if companyID != id {
					companyIDs = append(companyIDs, companyID)
				}
			}
			state.CompanyIDs = companyIDs
		})
	}
	m.mu.Unlock()
	return assetsDeleted, nil
}

// ReplaceTaskLLMProfiles resets a task's ordered provider chain and mirrors the
// committed state onto the live task handle. Terminal tasks are editable too —
// their 主 Agent 对话 keeps running on the chain after the task finishes.
func (m *Manager) ReplaceTaskLLMProfiles(id string, profileIDs []int64, activeProfileID int64) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, err
	}
	if err := m.pg.ReplaceTaskLLMProfiles(n, profileIDs, activeProfileID); err != nil {
		return 0, err
	}
	pt, err := m.pg.GetTask(n)
	if err != nil || pt == nil {
		return 0, err
	}
	m.mu.Lock()
	if task := m.tasks[id]; task != nil {
		task.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision, pt.LLMFailoverState, pt.LLMFailoverReason)
	}
	m.mu.Unlock()
	// 终态任务不重开额度阻塞意图:任务已经没有 worker 在跑,重开只会把它们从
	// blocked 挪到 open——那里既没人执行,也不再满足「重跑意图」的可重跑条件,
	// 反而变成死状态。终态任务想接着跑,走重跑意图/新增目标,那条路会把任务重新
	// admit 回运行态。
	if pgdb.IsTerminal(pt.Status) {
		return 0, nil
	}
	if task, ok := m.Task(id); ok {
		reopened, reopenErr := task.Store.ReopenIntentsByBlockedReason(pgdb.IntentBlockedLLMQuota)
		if reopenErr != nil {
			return reopened, reopenErr
		}
		return reopened, nil
	}
	return 0, nil
}

// LoadExisting rebuilds in-memory task handles from the PG task registry.
func (m *Manager) LoadExisting() []*Task {
	pts, err := m.pg.ListTasks()
	if err != nil {
		log.Printf("[manager] reload: %v", err)
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var loaded []*Task
	for _, pt := range pts {
		id := strconv.FormatInt(pt.ID, 10)
		if _, ok := m.tasks[id]; ok {
			continue
		}
		t := taskFromPG(pt, m.pg.Exploration(pt.ExplorationID), m.interceptor)
		m.tasks[id] = t
		loaded = append(loaded, t)
	}
	if m.active == "" {
		var newest *Task
		for _, t := range m.tasks {
			if newest == nil || t.CreatedAt > newest.CreatedAt {
				newest = t
			}
		}
		if newest != nil {
			m.active = newest.ID
		}
	}
	if len(loaded) > 0 {
		log.Printf("[manager] reloaded %d task(s) from PG", len(loaded))
	}
	return loaded
}

// SetTaskPaused persists a task's paused state.
func (m *Manager) SetTaskPaused(id string, paused bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if err := m.pg.SetPaused(n, paused); err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Paused = paused
		})
	}
	m.mu.Unlock()
	return nil
}

// ErrLifecycleChangedBeforeAdmission 标记准入 CAS 落空：内存快照的 status 与数据库
// 权威值不一致（REVIVE-RACE-1）。调用方据此同步内存句柄，避免每轮 revive 反复
// 用过期 expected status 撞 CAS。
var ErrLifecycleChangedBeforeAdmission = errors.New("lifecycle changed before admission")

// RefreshLifecycle 从数据库权威值重新同步进程内任务句柄的状态字段。
//
// REVIVE-RACE-1：内存 handle 的 Status 可能被另一条写路径改过（或落后于 DB），
// admitTask 拿着过期 expected status 做 CAS 会每 10 分钟重复失败。本函数在
// taskStateMu 下读取权威行并刷新内存，绝不改数据库，也不放松 CAS。
func (m *Manager) RefreshLifecycle(id string) (taskLifecycleState, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return taskLifecycleState{}, err
	}
	var st taskLifecycleState
	var queuedAt, completedAt, firstRunAt, deadlineAt sql.NullTime
	err = m.pg.QueryRow(`SELECT status, paused, queued, COALESCE(queue_mode,''),
		queued_at, completed_at, first_run_at, deadline_at
		FROM tasks WHERE id=$1 AND deleted_at IS NULL`, n).
		Scan(&st.Status, &st.Paused, &st.Queued, &st.QueueMode, &queuedAt, &completedAt, &firstRunAt, &deadlineAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil // 行已删除：不动内存句柄
	}
	if err != nil {
		return st, err
	}
	if queuedAt.Valid {
		st.QueuedAt = queuedAt.Time.UnixNano()
	}
	if completedAt.Valid {
		st.CompletedAt = completedAt.Time.Unix()
	}
	if firstRunAt.Valid {
		st.FirstRunAt = firstRunAt.Time.Unix()
	}
	if deadlineAt.Valid {
		st.DeadlineAt = deadlineAt.Time.Unix()
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(cur *taskLifecycleState) {
			cur.Status = st.Status
			cur.Paused = st.Paused
			cur.Queued = st.Queued
			cur.QueueMode = st.QueueMode
			cur.QueuedAt = st.QueuedAt
			cur.CompletedAt = st.CompletedAt
			cur.FirstRunAt = st.FirstRunAt
			cur.DeadlineAt = st.DeadlineAt
		})
	}
	m.mu.Unlock()
	return st, nil
}

// ApplyTaskAdmission atomically commits the lifecycle fields controlled by the
// concurrency scheduler. Keeping status, paused and queue metadata in one UPDATE
// prevents a failed resume from leaving a task half-revived (for example running
// but still user-paused, or dequeued without an Engine start).
//
// preservePosition applies only when the row is already queued. A repeated
// admission keeps its FIFO timestamp; a task that was explicitly paused and is
// now re-queued receives a fresh tail position.
func (m *Manager) ApplyTaskAdmission(id, expectedStatus, status string, queued bool, mode string, preservePosition bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if queued {
		if mode != "bootstrap" && mode != "resume" {
			return fmt.Errorf("invalid queue mode %q", mode)
		}
	} else {
		mode = ""
	}

	var queuedAt, completedAt, firstRunAt, deadlineAt sql.NullTime
	var committedMode string
	err = m.pg.QueryRow(`UPDATE tasks
	SET status=$2,
	    completed_at=CASE
	        WHEN $2 IN ('done','failed','timeout') THEN COALESCE(completed_at, now())
	        ELSE NULL
	    END,
	    paused=false,
	    queued=$3,
	    queued_at=CASE
	        WHEN NOT $3 THEN NULL
	        WHEN $5 AND queued THEN COALESCE(queued_at, now())
	        ELSE now()
	    END,
	    queue_mode=CASE
	        WHEN NOT $3 THEN ''
	        WHEN ($5 AND queued AND queue_mode='bootstrap') OR $4='bootstrap' THEN 'bootstrap'
	        ELSE 'resume'
	    END,
	    first_run_at=CASE
	        WHEN $6='timeout' AND $2 NOT IN ('done','failed','timeout') THEN NULL
	        ELSE first_run_at
	    END,
	    deadline_at=CASE
	        WHEN $6='timeout' AND $2 NOT IN ('done','failed','timeout') THEN NULL
	        ELSE deadline_at
	    END
	WHERE id=$1 AND deleted_at IS NULL AND status=$6
	RETURNING queued_at, queue_mode, completed_at, first_run_at, deadline_at`, n, status, queued, mode, preservePosition, expectedStatus).
		Scan(&queuedAt, &committedMode, &completedAt, &firstRunAt, &deadlineAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s lifecycle changed before admission (expected status %q): %w", id, expectedStatus, ErrLifecycleChangedBeforeAdmission)
	}
	if err != nil {
		return err
	}

	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			state.Paused = false
			state.Queued = queued
			state.QueueMode = committedMode
			state.QueuedAt = 0
			if queuedAt.Valid {
				state.QueuedAt = queuedAt.Time.UnixNano()
			}
			state.CompletedAt = 0
			if completedAt.Valid {
				state.CompletedAt = completedAt.Time.Unix()
			}
			state.FirstRunAt = 0
			if firstRunAt.Valid {
				state.FirstRunAt = firstRunAt.Time.Unix()
			}
			state.DeadlineAt = 0
			if deadlineAt.Valid {
				state.DeadlineAt = deadlineAt.Time.Unix()
			}
		})
	}
	m.mu.Unlock()
	// 超时任务被重新准入时状态回到 running，上一轮评级要清掉。
	noteTaskGrade(m.pg, n, status)
	return nil
}

// ApplyTaskPause atomically removes a task from the admission queue and records
// the user pause. queue_mode is intentionally retained so resuming a never-run
// bootstrap task still performs goal decomposition, but the next enqueue receives
// a new queued_at timestamp and therefore moves to the FIFO tail.
func (m *Manager) ApplyTaskPause(id string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	var mode string
	err = m.pg.QueryRow(`UPDATE tasks
		SET paused=true, queued=false, queued_at=NULL
		WHERE id=$1 AND deleted_at IS NULL AND paused=false
		  AND status NOT IN ('done','failed','timeout')
		RETURNING COALESCE(queue_mode,'')`, n).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s is unavailable for pause", id)
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Paused = true
			state.Queued = false
			state.QueuedAt = 0
			state.QueueMode = mode
		})
	}
	m.mu.Unlock()
	return nil
}

// EnqueueTask persists the concurrency hold and syncs the in-memory handle.
func (m *Manager) EnqueueTask(id, mode string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if mode != "bootstrap" && mode != "resume" {
		return fmt.Errorf("invalid queue mode %q", mode)
	}
	var queuedAt time.Time
	var committedMode string
	err = m.pg.QueryRow(`UPDATE tasks
		SET queued=true,
		    queued_at=CASE WHEN queued THEN COALESCE(queued_at, now()) ELSE now() END,
		    queue_mode=CASE
		        WHEN queue_mode='bootstrap' OR $2='bootstrap' THEN 'bootstrap'
		        ELSE 'resume'
		    END
		WHERE id=$1 AND deleted_at IS NULL
		RETURNING queued_at, queue_mode`, n, mode).Scan(&queuedAt, &committedMode)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s is unavailable for enqueue", id)
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.QueuedAt = queuedAt.UnixNano()
			state.Queued = true
			state.QueueMode = committedMode
		})
	}
	m.mu.Unlock()
	return nil
}

// TaskStatus returns a task's current in-memory status (empty if unknown).
func (m *Manager) TaskStatus(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if t := m.tasks[id]; t != nil {
		return t.lifecycleSnapshot().Status
	}
	return ""
}

// taskIsTerminal reports whether the task has reached a terminal status, judged
// from PG (the persisted truth, not the in-memory handle).
//
// 这是「被终止的意图能不能重开」的判据，与额度阻塞重开那条路径
// （ReplaceTaskLLMProfiles → pgdb.IsTerminal(pt.Status)）同源：读不到任务行时
// 按【已终态】处理，那条路径读不到任务也是直接返回、不重开。
func (m *Manager) taskIsTerminal(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return true
	}
	pt, err := m.pg.GetTask(n)
	if err != nil || pt == nil {
		return true
	}
	return pgdb.IsTerminal(pt.Status)
}

// StampTaskFirstRun stamps first_run_at + deadline_at on the first real run (idempotent
// in DB) and mirrors deadline_at on the live handle. Returns the deadline unix (0 = 不限).
func (m *Manager) StampTaskFirstRun(id string) (int64, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, err
	}
	m.mu.RLock()
	timeout := 0
	if t := m.tasks[id]; t != nil {
		timeout = t.TimeoutSeconds
	}
	m.mu.RUnlock()
	dl, err := m.pg.StampFirstRun(n, timeout)
	if err != nil {
		return 0, err
	}
	var dlUnix int64
	if dl != nil {
		dlUnix = dl.Unix()
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			if state.FirstRunAt == 0 {
				state.FirstRunAt = time.Now().Unix()
			}
			state.DeadlineAt = dlUnix
		})
	}
	m.mu.Unlock()
	return dlUnix, nil
}

// SetTaskStatusGuarded sets a TERMINAL status only if the task isn't already terminal
// (resolves the completed↔timeout race — first terminal writer wins). Reflects the
// won status on the live handle. won=false means another terminal already stuck.
func (m *Manager) SetTaskStatusGuarded(id, status string) (won bool, err error) {
	// P1-1：taskStateMu 只护「DB 终态 CAS + 内存镜像 + 快速取消」，落库后立即
	// 放锁；评级与终态总结（含最长 30s 的 LLM 一句话生成）移到锁外做 best-effort，
	// 避免模型卡顿把全站准入/暂停/恢复/状态同步串行冻结。外层 concMu 不扩大。
	var n int64
	var effective string
	func() {
		m.taskStateMu.Lock()
		defer m.taskStateMu.Unlock()
		n, err = strconv.ParseInt(id, 10, 64)
		if err != nil {
			return
		}
		effective, err = m.rewriteDoneIfUnmet(n, status)
		if err != nil {
			return
		}
		won, err = m.pg.SetTerminalStatusGuarded(n, effective)
		if err != nil || !won {
			return
		}
		m.mu.Lock()
		if t := m.tasks[id]; t != nil {
			t.updateLifecycle(func(state *taskLifecycleState) {
				state.Status = effective
				// Mirror the DB's completed_at rule (same as SetStatus): stamp once for a
				// terminal incoming status, clear for a non-terminal one — the zero-output
				// guard calls this with "paused", which must not show a finish time.
				if pgdb.IsTerminal(effective) {
					if state.CompletedAt == 0 {
						state.CompletedAt = time.Now().Unix()
					}
				} else {
					state.CompletedAt = 0
				}
			})
		}
		m.mu.Unlock()
		// TIMEOUT-ENFORCE-1：终态已提交 ⇒ 取消仍在运行的执行（只做快速取消，不做 DB 工作）。
		if pgdb.IsTerminal(effective) && m.OnTerminalCommitted != nil {
			m.OnTerminalCommitted(n, effective)
		}
	}()
	if err != nil || !won {
		return won, err
	}
	// 终态已经落库。评级失败不回滚状态。没抢到终态的写入不评级。
	// 以下两项均为 best-effort（失败只记日志），且 taskStateMu 已释放；
	// effective 是 rewriteDoneIfUnmet 改写后的实际落库状态。
	noteTaskGrade(m.pg, n, effective)
	// J-05（0.15.223）：终态总结同点生成一次（与评级同守卫语义——只有抢到
	// 终态的写入才生成；失败只记日志，不回滚状态）。人工编辑过的行在 db 层
	// 被拒覆盖。
	m.noteTaskSummary(n, effective)
	return true, nil
}

// ── Supervisor（D-01-W1，0.15.130）───────────────────────────────────────────
//
// 装配纪律：Manager 懒装配一个监督器（pg 就绪 → 落库版 NewDatabaseSupervisor，
// 重启状态不丢；无库形态回退内存版）。事件面（engine/scheduler 的发出点）全部
// 经 supervisorEnabled 守卫，**默认关闭**——监督器装配了但无人消费 = 行为零变化
// （D-01A 起声明的批次边界，0.15.124 卡面明示「监督器默认不参与运行」）。
// OnTerminal 是监督器终态 → 任务行的唯一同步通道，走 SetTaskStatusGuarded
// （won=false 是其他写入方抢先的正常竞争路径）。

// SupervisorEnabledSettingKey 是监督器事件开关的 settings 键（D-01-W1）。
// 仅 "true"（去空白、大小写不敏感）视为开；空/未设置/其他值一律关——fail-closed
// 到默认关闭。settings 而非 config.json：监督器事件是运行期行为，热改可关，
// 与 dispatch_kind_caps/backlog_watermark 同一机制先例。
const SupervisorEnabledSettingKey = "supervisor_enabled"

// supervisorEnabled 读监督器事件开关。每次消费现读（不缓存）——开关热改立即生效，
// 读失败按关闭处理（fail-open 到默认态的代价是多等一轮规划，不是放权）。
func (m *Manager) supervisorEnabled() bool {
	if m == nil || m.pg == nil {
		return false
	}
	v, ok, err := m.pg.GetSetting(SupervisorEnabledSettingKey)
	if err != nil || !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(v), "true")
}

// Supervisor 返回 Manager 的监督器（懒装配，连接池就绪后一次装配终身复用）。
// GoalsMet/OnTerminal 在装配期接线：GoalsMet 用 C-05 的未达成口径（同
// UnmetGoalsByTask 谓词——零目标不拦 done，与引擎 goalless 分支一致）；OnTerminal
// 是终态 → 任务行的唯一同步通道。开关与装配无关：开关只管事件是否被消费。
func (m *Manager) Supervisor() *Supervisor {
	if m == nil {
		return nil
	}
	m.supOnce.Do(func() {
		if m.pg == nil {
			m.sup = NewMemorySupervisor()
			return
		}
		sup := NewDatabaseSupervisor(m.pg)
		sup.GoalsMet = m.supervisorGoalsMet
		sup.OnTerminal = m.supervisorOnTerminal
		m.sup = sup
	})
	return m.sup
}

// supervisorGoalsMet 是 DONE 迁移的目标闸门输入：无未达成目标（unmet==0，
// state NOT IN ('met','abandoned')）即达成。读失败按未达成处理（fail-closed，
// 与 supervisor.goals 的兜底一致）。零目标任务不拦 done（引擎 goalless 分支
// 同口径）。
func (m *Manager) supervisorGoalsMet(_ context.Context, taskID string) (bool, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(taskID), 10, 64)
	if err != nil || id <= 0 {
		return false, nil
	}
	unmet, err := m.pg.UnmetGoalsByTask(id)
	if err != nil {
		log.Printf("[supervisor] task %s 目标闸门读取失败，按未达成处理: %v", taskID, err)
		return false, nil
	}
	return len(unmet) == 0, nil
}

// supervisorOnTerminal 是监督器终态 → 任务行的唯一同步通道：
// DONE→SetTaskStatusGuarded("done")、FAILED→"failed"（won=false = 终态已被
// 引擎/人工抢先落定，正常竞争路径记日志不算错）；ABORTED 不同步任务行——
// 人工中止有自己的 UI/引擎路径，监督器二次落状态只会制造第二个写入方
// （人工决策 #3-B）。
func (m *Manager) supervisorOnTerminal(_ context.Context, taskID string, to SupervisorState) error {
	var status string
	switch to {
	case SupDone:
		status = "done"
	case SupFailed:
		status = "failed"
	default:
		return nil
	}
	won, err := m.SetTaskStatusGuarded(taskID, status)
	if err != nil {
		return err
	}
	if !won {
		log.Printf("[supervisor] task %s 终态 %s 已被其他写入方落定，跳过同步", taskID, to)
	}
	return nil
}

// SetTaskStatus persists a task's lifecycle status (e.g. "done") and reflects it
// on the in-memory handle so the derived DTO status shows it without a reload.
func (m *Manager) SetTaskStatus(id, status string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	status, err = m.rewriteDoneIfUnmet(n, status)
	if err != nil {
		return err
	}
	if err := m.pg.SetStatus(n, status); err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			// Mirror the DB's completed_at stamp on the live handle so the DTO shows
			// the finish time without a reload (terminal -> stamp once; else clear).
			if pgdb.IsTerminal(status) {
				if state.CompletedAt == 0 {
					state.CompletedAt = time.Now().Unix()
				}
			} else {
				state.CompletedAt = 0
			}
		})
	}
	m.mu.Unlock()
	// TIMEOUT-ENFORCE-1：终态提交后取消仍在运行的执行。
	if pgdb.IsTerminal(status) && m.OnTerminalCommitted != nil {
		m.OnTerminalCommitted(n, status)
	}
	// 进入终态算一次；离开终态清掉，避免重开后还挂着上一轮的等级。
	noteTaskGrade(m.pg, n, status)
	return nil
}

// rewriteDoneIfUnmet 在写入前改终态。想记 done 但还有未达成目标时改成 timeout。
// 查询失败则不写 done（调用方看到错误，状态保持原样，也不会评级）。
// 任务行不存在时不拦：后面的 UPDATE 本来也不会改到行。
// 已经是 done 的历史任务不会被扫描；只有这一次新的「要记 done」会经过这里。
// noteTaskGrade 只看到改写之后的状态，所以评级只算一次。
func (m *Manager) rewriteDoneIfUnmet(taskID int64, status string) (string, error) {
	if status != "done" || m == nil || m.pg == nil {
		return status, nil
	}
	unmet, err := m.pg.UnmetGoalsByTask(taskID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return status, nil
		}
		return "", err
	}
	rewritten, _ := agent.GateTaskCompletion(unmet, status)
	if rewritten != status {
		log.Printf("[goal-gate] task %d 还有 %d 个目标未达成，拒绝记 done，改记 %s", taskID, len(unmet), rewritten)
	}
	return rewritten, nil
}

// DeleteTask removes a task and optionally its related global data. Traffic has
// no task-id column, so related exchanges are resolved by exact hosts from the
// task's asset rows. Files are staged before the database operation; traffic is
// staged while PostgreSQL excludes asset/anchor writers. Both are restored on a
// database failure and purged only after its commit.
func (m *Manager) DeleteTask(id string, opts DeleteTaskOptions) (DeleteTaskResult, error) {
	result := DeleteTaskResult{Deleted: id}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return result, err
	}
	registered, err := m.pg.GetTask(n)
	if err != nil {
		return result, err
	}
	if registered == nil {
		m.forgetTask(id, n)
		return result, nil
	}

	var fileStage *taskFileDeleteStage
	if opts.DeleteFiles {
		fileStage, err = stageTaskFiles(m.dir, id, registered.ExplorationID)
		if err != nil {
			return result, err
		}
		result.FilesDeleted = fileStage.deleted
	}

	var trafficStage *traffic.HostDeleteStage
	var prepare func(pgdb.TaskDeletePreparation) error
	if opts.DeleteTraffic && m.traffic != nil {
		prepare = func(p pgdb.TaskDeletePreparation) error {
			if len(p.TrafficHosts) == 0 {
				return nil
			}
			trafficStage, err = m.traffic.StageDeleteHostsExact(p.TrafficHosts)
			if err != nil {
				return err
			}
			result.TrafficDeleted = trafficStage.Deleted()
			return nil
		}
	}

	dbResult, err := m.pg.DeleteTaskCascadePrepared(
		n, opts.DeleteAssets, opts.DeleteFindings, opts.DeleteLLMRecords, prepare,
	)
	if err != nil {
		return result, rollbackTaskDelete(err, trafficStage, fileStage)
	}
	result.AssetsDeleted = dbResult.AssetsDeleted
	result.AssetsDetached = dbResult.AssetsDetached
	result.FindingsDeleted = dbResult.FindingsDeleted
	result.LLMRecordsDeleted = dbResult.LLMRecordsDeleted

	// PostgreSQL is now authoritative: finalize the staged external deletion and
	// forget the live task even if a final purge reports an error. Such errors are
	// typed so the HTTP layer can still tear down the task runtime instead of
	// incorrectly reviving a task whose database row is already gone.
	var finalizeErrs []error
	if trafficStage != nil {
		if err := trafficStage.Commit(); err != nil {
			finalizeErrs = append(finalizeErrs, fmt.Errorf("finalize traffic deletion: %w", err))
		}
	}
	if fileStage != nil {
		if err := fileStage.commit(); err != nil {
			finalizeErrs = append(finalizeErrs, fmt.Errorf("finalize task file deletion: %w", err))
		}
	}
	m.forgetTask(id, n)
	if err := errors.Join(finalizeErrs...); err != nil {
		return result, &taskDeleteCommittedError{err: err}
	}
	return result, nil
}

// taskDeleteCommittedError means PostgreSQL deletion succeeded but purging one
// of the recoverable staging directories failed. The task must stay deleted.
type taskDeleteCommittedError struct{ err error }

func (e *taskDeleteCommittedError) Error() string {
	return "task deletion committed; external cleanup incomplete: " + e.err.Error()
}

func (e *taskDeleteCommittedError) Unwrap() error { return e.err }

func rollbackTaskDelete(cause error, trafficStage *traffic.HostDeleteStage, fileStage *taskFileDeleteStage) error {
	errs := []error{cause}
	// Reverse the preparation order. Both restorations are attempted even if the
	// first one fails, and errors.Join preserves the original PostgreSQL error.
	if trafficStage != nil {
		if err := trafficStage.Rollback(); err != nil {
			errs = append(errs, fmt.Errorf("restore traffic after task delete failure: %w", err))
		}
	}
	if fileStage != nil {
		if err := fileStage.rollback(); err != nil {
			errs = append(errs, fmt.Errorf("restore task files after task delete failure: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) forgetTask(id string, numericID int64) {
	m.mu.Lock()
	delete(m.tasks, id)
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			kept := make([]int64, 0, len(state.SourceTaskIDs))
			for _, sourceID := range state.SourceTaskIDs {
				if sourceID != numericID {
					kept = append(kept, sourceID)
				}
			}
			state.SourceTaskIDs = kept
		})
	}
	if m.active == id {
		m.active = ""
		for _, t := range m.tasks {
			m.active = t.ID
			break
		}
	}
	m.mu.Unlock()
}

type stagedTaskPath struct {
	source string
	staged string
}

type taskFileDeleteStage struct {
	stageDir string
	moves    []stagedTaskPath
	deleted  bool
	done     bool
}

// stageTaskFiles atomically renames the task workspace and owned transcripts to
// a same-filesystem staging directory. The trailing dash in the transcript
// prefix is significant: exploration 12 must not match exploration 123.
func stageTaskFiles(dataDir, taskID string, explorationID int64) (*taskFileDeleteStage, error) {
	stage := &taskFileDeleteStage{}
	var targets []string
	taskDir := filepath.Join(dataDir, "tasks", taskID)
	if _, err := os.Lstat(taskDir); err == nil {
		targets = append(targets, taskDir)
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	transcriptDir := filepath.Join(dataDir, "transcripts")
	entries, err := os.ReadDir(transcriptDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		entries = nil
	}
	prefix := fmt.Sprintf("exp%d-", explorationID)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || (!entry.IsDir() && !strings.HasSuffix(name, ".jsonl")) {
			continue
		}
		targets = append(targets, filepath.Join(transcriptDir, name))
	}
	if len(targets) == 0 {
		stage.done = true
		return stage, nil
	}

	parent := filepath.Join(dataDir, ".delete-staging")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	stage.stageDir, err = os.MkdirTemp(parent, "task-"+taskID+"-")
	if err != nil {
		return nil, err
	}
	for _, source := range targets {
		staged := filepath.Join(stage.stageDir, fmt.Sprintf("%d-%s", len(stage.moves), filepath.Base(source)))
		if err := os.Rename(source, staged); err != nil {
			cause := fmt.Errorf("stage task file %s: %w", source, err)
			if restoreErr := stage.rollback(); restoreErr != nil {
				return nil, errors.Join(cause, fmt.Errorf("restore partially staged task files: %w", restoreErr))
			}
			return nil, cause
		}
		stage.moves = append(stage.moves, stagedTaskPath{source: source, staged: staged})
	}
	stage.deleted = true
	return stage, nil
}

func (s *taskFileDeleteStage) commit() error {
	if s == nil || s.done {
		return nil
	}
	err := os.RemoveAll(s.stageDir)
	s.done = true
	return err
}

func (s *taskFileDeleteStage) rollback() error {
	if s == nil || s.done {
		return nil
	}
	var errs []error
	for i := len(s.moves) - 1; i >= 0; i-- {
		move := s.moves[i]
		if _, err := os.Lstat(move.source); err == nil {
			errs = append(errs, fmt.Errorf("restore destination already exists: %s", move.source))
			continue
		} else if !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("inspect restore destination %s: %w", move.source, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(move.source), 0o755); err != nil {
			errs = append(errs, fmt.Errorf("create restore parent for %s: %w", move.source, err))
			continue
		}
		if err := os.Rename(move.staged, move.source); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", move.source, err))
		}
	}
	if len(errs) == 0 && s.stageDir != "" {
		if err := os.RemoveAll(s.stageDir); err != nil {
			errs = append(errs, fmt.Errorf("remove task file stage: %w", err))
		}
	}
	s.done = true
	return errors.Join(errs...)
}

// deleteTaskFiles retains the standalone helper contract used by focused tests.
func deleteTaskFiles(dataDir, taskID string, explorationID int64) (bool, error) {
	stage, err := stageTaskFiles(dataDir, taskID, explorationID)
	if err != nil {
		return false, err
	}
	deleted := stage.deleted
	if err := stage.commit(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

func (m *Manager) Task(id string) (*Task, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	return t, ok
}

// ActiveTask returns the currently active task (or nil).
func (m *Manager) ActiveTask() *Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.active == "" {
		return nil
	}
	return m.tasks[m.active]
}

// SetActive switches the active task. Returns false if the id is unknown.
func (m *Manager) SetActive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[id]; !ok {
		return false
	}
	m.active = id
	return true
}

func (m *Manager) ResolveTask(id string) *Task {
	if id == "" || id == "active" {
		return m.ActiveTask()
	}
	t, _ := m.Task(id)
	return t
}

func (m *Manager) List() []*Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, t)
	}
	// 置顶任务优先，组内按置顶时间倒序；普通任务按 id 倒序。m.tasks 是 map，
	// 每次轮询都必须重排，id 则为同刻创建任务提供稳定且唯一的兜底顺序。
	sort.Slice(out, func(i, j int) bool {
		iState := out[i].lifecycleSnapshot()
		jState := out[j].lifecycleSnapshot()
		if (iState.PinnedAt > 0) != (jState.PinnedAt > 0) {
			return iState.PinnedAt > 0
		}
		if iState.PinnedAt != jState.PinnedAt {
			return iState.PinnedAt > jState.PinnedAt
		}
		ai, _ := strconv.ParseInt(out[i].ID, 10, 64)
		aj, _ := strconv.ParseInt(out[j].ID, 10, 64)
		return ai > aj
	})
	return out
}

// Notify signals that the asset/exploration graph changed (debounced consumer
// wakes the planner). Non-blocking.
func (t *Task) Notify() {
	select {
	case t.notify <- struct{}{}:
	default:
	}
}

// NotifyWorkers 广播唤醒本任务所有空闲 worker（D-06，0.15.132）：frontier 变化
// （新意图入列/意图结算释放并发位/租约回收/任务恢复）时调用。close 即全员唤醒，
// 随后换新 channel——连续多次调用合并为一次广播，无令牌竞争、无丢失；醒来后
// worker 自己读 Frontier 权威状态（信号不携带荷载）。与 Notify 正交。
func (t *Task) NotifyWorkers() {
	t.workerWakeMu.Lock()
	defer t.workerWakeMu.Unlock()
	if t.workerWake != nil {
		close(t.workerWake)
	}
	t.workerWake = make(chan struct{})
}

// WorkerWakeCh 返回当前广播 channel 快照（close 即唤醒）。worker 在挂起前取
// 快照、select 上等它——广播与其间发生的 close 竞争安全（close 过的 channel
// 的接收立即返回）。
func (t *Task) WorkerWakeCh() <-chan struct{} {
	t.workerWakeMu.Lock()
	defer t.workerWakeMu.Unlock()
	if t.workerWake == nil {
		t.workerWake = make(chan struct{})
	}
	return t.workerWake
}

// NotifyDone is Notify plus a hint: a worker just finished intentID and that is
// what triggered this wake-up. The planner reads the accumulated triggers next
// round so it can spell out which intent finished (+ its output). Events pile up
// (debounce) until the round drains them via drainTriggers.
func (t *Task) NotifyDone(intentID int64) {
	if intentID > 0 {
		t.trigMu.Lock()
		t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "done", IntentID: intentID})
		t.trigMu.Unlock()
	}
	t.Notify()
}

// NotifyFinding records that a worker reported a finding on intentID (summary),
// then wakes the planner — so the round spells out which intent found what.
func (t *Task) NotifyFinding(intentID int64, summary string) {
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "finding", IntentID: intentID, Detail: summary})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoal records that one OR MORE goals were added in a single set_goals call —
// by the human via the main agent — then wakes the planner, so the next round spells
// out "人新增了 N 个目标：…" instead of the planner having to spot new open goals in
// the overview. One call → one trigger event (set_goals 的一次批量算一条，不逐条刷屏).
// The event survives an early-returning terminal round (drain happens after the gate),
// so a set_goals that revives a done task still surfaces it once the task is running.
func (t *Task) NotifyGoal(texts []string) {
	if len(texts) == 0 {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal", Goals: texts})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyHint records that one OR MORE hints were added in a single add_hint call —
// by the human via the main agent, or by cross-task orchestration — then wakes the
// planner, so the next round is told "人新增了 N 条战略提示：…" and looks at them
// directly instead of having to spot the new hint folded into the graph overview.
// One call → one trigger event (a batched add_hint counts as one, not one per hint).
func (t *Task) NotifyHint(texts []string) {
	if len(texts) == 0 {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "hint", Hints: texts})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoalDeleted records that the human deleted a goal (via 总览的目标管理), then
// wakes the planner so the next round spells out which goal was removed. The event
// survives an early-returning terminal round (drain happens after the gate).
func (t *Task) NotifyGoalDeleted(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal_deleted", Detail: text})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoalEdited records that the human edited a goal (via 总览的目标管理), then wakes
// the planner so the next round spells out the old→new change. The event survives an
// early-returning terminal round (drain happens after the gate).
func (t *Task) NotifyGoalEdited(oldText, newText string) {
	oldText, newText = strings.TrimSpace(oldText), strings.TrimSpace(newText)
	if newText == "" {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal_edited", OldGoal: oldText, NewGoal: newText})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyCancelled records that the human deleted intentID (reason = 删除原因), then
// wakes the planner so the next round spells out which intent was removed and why.
// summary is the intent's text captured before deletion — needed for hard delete,
// where the node is gone by the time the planner reads the trigger. Applies to both
// soft (state='deleted') and hard (physical cascade) delete.
func (t *Task) NotifyCancelled(intentID int64, summary, reason string) {
	if intentID > 0 {
		t.trigMu.Lock()
		t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "cancelled", IntentID: intentID, Summary: summary, Detail: reason})
		t.trigMu.Unlock()
	}
	t.Notify()
}

// drainTriggers returns and clears the trigger events accumulated since the last round.
func (t *Task) drainTriggers() []agent.TriggerEvent {
	t.trigMu.Lock()
	defer t.trigMu.Unlock()
	ev := t.pendingTriggers
	t.pendingTriggers = nil
	return ev
}

// ---------- 群组并发闸门与 auto 兜底（任务大厅） ----------
//
// 两级并发，各自的判定层不同：
//   - 全局 M（同时跑几个任务 = 几个群组）：在**任务准入**那层判定
//     （reconcileConcurrency / task_concurrency_limit）。没拿到槽位的任务根本不会
//     跑到认领这一步 ⇒ 认领点不需要再判一次 M。
//   - 组内 N（一个群同时最多几个 intent 在执行）：在**认领点**判定
//     （engine.claimNext → claimIntentWithinGroupCap）。
//
// 仲裁顺序：组内并发 N → 全局任务槽位 M → 额度状态（active/draining/parked）。
// 任一不满足就不认领。
//
// 群组表在 db 包（别的单元的文件域），因此这里的 SQL 只能落在 server 侧；口径与
// db 层的访问器保持一致（同一个 group_quotas.state、同一个 exploration_nodes.state）。

// groupDispatcherKey 是分发者（auto）的 agent key：它既派工，也在组里没人时兜底执行。
const groupDispatcherKey = "auto"

// groupDispatcherRole 是分发者在群成员表里的分工标记（db/chat_group.go 的枚举）。
const groupDispatcherRole = "dispatcher"

// rowQuerier 让同一段 SQL 既能跑在连接池上、也能跑在事务里。
//
// *sql.DB 与 *sql.Tx 都实现它 ⇒ 组内上限的计数在事务内外是同一份口径，不会出现
// "外面数一个数、里面数另一个数"的两套真相。
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// GroupConcurrencyLimit 报某个 task 所属群组的并发上限；ok=false 表示没有群组。
//
// 为什么放在 manager 侧：群组是 server 侧的数据，engine 不该知道群组表长什么样。
func (m *Manager) GroupConcurrencyLimit(taskID int64) (int, bool) {
	if m == nil || m.pg == nil || taskID <= 0 {
		return 0, false
	}
	g, err := m.pg.GroupByTask(taskID)
	if err != nil || g == nil {
		return 0, false
	}
	return g.ConcurrencyLimit, true
}

// GroupRunningIntents 报某个 task 当前有多少个 intent 在执行（state='running'）。
//
// 它是组内并发上限的**分母**：一个群 = 一个 task = 一张探索图，所以"这张图上在跑的
// intent 数"就是"这个群同时在跑的执行者数"。
func (m *Manager) GroupRunningIntents(taskID int64) (int, error) {
	if m == nil || m.pg == nil || taskID <= 0 {
		return 0, nil
	}
	var expID int64
	if err := m.pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, taskID).Scan(&expID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("查任务探索图失败: %w", err)
	}
	return groupRunningIntents(m.pg, expID)
}

// groupRunningIntents 数一张探索图上当前在跑（state='running'）的 intent 数。
func groupRunningIntents(q rowQuerier, explorationID int64) (int, error) {
	var n int
	err := q.QueryRow(`SELECT count(*) FROM exploration_nodes
WHERE exploration_id=$1 AND kind='intent' AND state='running'`, explorationID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("统计在跑意图失败: %w", err)
	}
	return n, nil
}

// claimIntentWithinGroupCap 在群组并发上限内认领一个意图。
//
// ── 原子性（为什么两个并发认领不会都越过上限）──
//
// 一个事务里做四件事：
//  1. SELECT ... FOR UPDATE 锁住这个 task 的群组行（串行化点）；
//  2. 读群组额度状态（draining/parked ⇒ 不开新活）；
//  3. 数这张探索图上在跑（state='running'）的 intent 数；
//  4. 条件更新 open→running。
//
// PostgreSQL 的行锁让并发事务排队：后到的那个在拿到锁之后，下一条语句会**取新快照**
// （READ COMMITTED 下每条语句一个快照）⇒ 它数到的是先到那个**已提交**的 running 行 ⇒
// 上限判定自动失效。"数"与"认领"之间没有可被插队的窗口。
//
// 为什么不写成"先 SELECT 再 UPDATE"（计划书里的写法）：那是经典的读-改写竞争，两个
// 并发认领都能读到同一份旧计数并各自通过检查 ⇒ 上限形同虚设。
//
// **调低上限不杀在途**：这里只影响**新的**认领；在途 intent 的状态与生命周期完全
// 不受影响（没有一条 UPDATE 碰它们），只是新认领会被拒，直到在跑的降到上限之下。
func (m *Manager) claimIntentWithinGroupCap(taskID, explorationID, intentID int64, owner string) (bool, error) {
	if m == nil || m.pg == nil {
		return false, errors.New("数据库未连接")
	}
	tx, err := m.pg.Begin()
	if err != nil {
		return false, fmt.Errorf("开启认领事务失败: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var groupID int64
	var limit int
	err = tx.QueryRow(`SELECT id, concurrency_limit FROM chat_groups WHERE task_id=$1 FOR UPDATE`, taskID).
		Scan(&groupID, &limit)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("锁定群组失败: %w", err)
		}
		// 没有群组 ⇒ 没有组内上限（平台的绝大多数任务都没有大厅）。
		return claimIntentInTx(tx, explorationID, intentID, owner)
	}
	denied, err := groupQuotaDeniesNewWork(tx, groupID)
	if err != nil {
		return false, err
	}
	if denied {
		return false, nil
	}
	running, err := groupRunningIntents(tx, explorationID)
	if err != nil {
		return false, err
	}
	// 与快路径同一口径：有群组时，组内上限和画像并发取较小值。读不到画像就不额外收紧。
	var difficulty, executionMode string
	if qerr := tx.QueryRow(`SELECT COALESCE(difficulty,'medium'), COALESCE(execution_mode,'') FROM tasks WHERE id=$1`, taskID).Scan(&difficulty, &executionMode); qerr == nil {
		if capN := agent.ResolveProfile(difficulty, executionMode).WorkerConcurrency; capN > 0 && capN < limit {
			limit = capN
		}
	}
	if running >= limit {
		return false, nil
	}
	return claimIntentInTx(tx, explorationID, intentID, owner)
}

// claimIntentInTx 在事务里做 open→running 的条件更新（CAS）。
//
// 条件与 db.ExplorationStore.ClaimIntent 完全一致：同一张图、同一种节点、只有 open
// 能被领走 —— 认领权仍然只属于 exploration_nodes.state 这一个权威。
// D-05（0.15.128）：SET 列也对齐 ClaimIntent（claimed_by/claimed_at/attempts/
// lease_expires_at）——此前本路径只写 owner，claimed_by 是观测数据时无碍；
// 租约把 claimed_by 升级为调度依据（心跳按它续租）后，两条认领路径必须一致，
// 否则群组模式认领的意图没有租约归属，心跳第一次续租就会停手。
func claimIntentInTx(tx *sql.Tx, explorationID, intentID int64, owner string) (bool, error) {
	res, err := tx.Exec(`UPDATE exploration_nodes SET state='running', owner=$1, attempts=attempts+1,
claimed_by=$1, claimed_at=now(), lease_expires_at = now() + make_interval(secs => $4)
WHERE id=$2 AND exploration_id=$3 AND kind='intent' AND state='open'`,
		owner, intentID, explorationID, int(pgdb.IntentLeaseTTL.Seconds()))
	if err != nil {
		return false, fmt.Errorf("认领意图失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("读取认领意图影响行数失败: %w", err)
	}
	if n != 1 {
		return false, nil // 已被别人领走（或已经不是 open）
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("提交认领事务失败: %w", err)
	}
	return true, nil
}

// groupQuotaDeniesNewWork 读群组额度状态，判断它是否拒绝**新**工作。
//
// 口径与 db.GroupQuotaState 的契约一致：
//   - 没有额度行（状态未设）⇒ 不拒绝：额度闸门管的是"能不能发起模型调用"，不是
//     "能不能认领新意图"（db/quota.go 明确写了这条区别）；
//   - draining / parked ⇒ 拒绝（收尾中/冻结：不再开新活，在途的照常跑完）；
//   - 状态解析不出来 / 读失败 ⇒ 拒绝（fail closed：查不出来不等于没有限制）。
func groupQuotaDeniesNewWork(q rowQuerier, groupID int64) (bool, error) {
	var state string
	err := q.QueryRow(`SELECT state FROM group_quotas WHERE group_id=$1`, groupID).Scan(&state)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return true, fmt.Errorf("查群组额度状态失败: %w", err)
	}
	switch pgdb.QuotaState(state) {
	case pgdb.QuotaStateActive, pgdb.QuotaStateUnset:
		return false, nil
	case pgdb.QuotaStateDraining, pgdb.QuotaStateParked:
		return true, nil
	default:
		return true, fmt.Errorf("群组额度状态无法解析: %q", state)
	}
}

// GroupHasUsableMember 报这个群组现在有没有"能干活"的成员（不含分发者 auto）。
//
// 判据（三条都要满足）：
//  1. 成员不是分发者 —— auto 是派工的，不是干活的；把它算成可用成员会让"有没有
//     人可用"永远为真，auto 就永远不会兜底；
//  2. 对应的 agent 存在且 enabled —— 被禁用的 agent 不能干活；
//  3. 群组没被冻住 —— 额度状态不是 draining/parked，群组状态是 active/resuming。
//
// auto 兜底顶替执行正是靠这条判定：它为 false 时，auto 才被放进认领路径。
func (s *Server) GroupHasUsableMember(groupID int64) (bool, error) {
	if s == nil || s.m == nil {
		return false, errors.New("管理器未就绪")
	}
	return s.m.groupHasUsableMember(groupID)
}

// groupHasUsableMember 是 GroupHasUsableMember 的 manager 侧实现。
func (m *Manager) groupHasUsableMember(groupID int64) (bool, error) {
	usable, _, err := m.groupUsableMemberDecision(groupID, "")
	return usable, err
}

// groupUsableMemberDecision 读群成员，算出两件事：
//   - usable：组里有没有"现在能干活"的成员；
//   - member：worker 是不是本组成员。
func (m *Manager) groupUsableMemberDecision(groupID int64, worker string) (usable bool, member bool, err error) {
	if m == nil || m.pg == nil || groupID <= 0 {
		return false, false, nil
	}
	group, err := m.pg.GetChatGroup(groupID)
	if err != nil {
		return false, false, fmt.Errorf("读群组失败: %w", err)
	}
	if group == nil {
		return false, false, nil
	}
	members, err := m.pg.ChatGroupMembers(groupID)
	if err != nil {
		return false, false, fmt.Errorf("读群成员失败: %w", err)
	}
	for _, mem := range members {
		if mem.AgentKey == worker {
			member = true
		}
		if mem.Role == groupDispatcherRole {
			continue // 分发者不是执行者
		}
		a, err := m.pg.GetAgentByKey(mem.AgentKey)
		if err != nil {
			return false, member, fmt.Errorf("查 agent 失败: %w", err)
		}
		if a == nil || !a.Enabled {
			continue // agent 不存在或被禁用 ⇒ 不能干活
		}
		usable = true
	}
	// 额度状态：draining/parked ⇒ 整组不再开新活 ⇒ 没有"可用成员"。
	denied, err := groupQuotaDeniesNewWork(m.pg, groupID)
	if err != nil {
		return false, member, err
	}
	if denied {
		return false, member, nil
	}
	// 群组状态：只有 active/resuming 的群还有活可派。
	if group.Status != "active" && group.Status != "resuming" {
		return false, member, nil
	}
	return usable, member, nil
}

// groupDispatcherYields 判定当前 worker 是否应把这次认领让给 auto。
//
// 语义（true = 让位，本次不认领）：
//   - 组里有可用成员 ⇒ auto 让位（它是分发者，成员干活），其它 worker 正常参与；
//   - 组里没有可用成员 ⇒ 放行 auto（它是唯一的兜底执行者），组里的其它成员让位；
//     池里的通用 worker（work#N）不是群成员 —— 它跑的是任务自己的 agent，把它
//     挡住会让没有 auto worker 的池子彻底停摆，因此不对非成员生效。
func (m *Manager) groupDispatcherYields(taskID int64, worker string) bool {
	if m == nil || m.pg == nil || taskID <= 0 {
		return false
	}
	g, err := m.pg.GroupByTask(taskID)
	if err != nil || g == nil {
		return false // 没有大厅 ⇒ 不设闸门
	}
	usable, member, err := m.groupUsableMemberDecision(g.ID, worker)
	if err != nil {
		return false // 判不出来 ⇒ 不额外收紧（认领本身仍受组内上限与额度闸门约束）
	}
	if usable {
		return worker == groupDispatcherKey
	}
	return member && worker != groupDispatcherKey
}
