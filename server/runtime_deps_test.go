package server

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/credbreaker"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/internal/testdb"
	"github.com/Autumn-27/artex/mcphttp"
	"github.com/Autumn-27/artex/traffic"
)

// 本文件是 D 组 2A/2B 的定向单测：不碰共享测试库（纯内存 fake deps + 全局钩子
// 快照/还原），可单独用 -run 'TestRuntimeDeps|TestTier0Freeze' 运行。

// fakeRuntimeRecorder 记录 fake 依赖被谁调用了几回；两个容器各持一份，互不污染。
type fakeRuntimeRecorder struct {
	mu sync.Mutex

	egress   []string
	activity []string
	claim    []string
	denial   []string
	gap      []string
	quota    []string
	stall    []string
	prompt   []string
	warn     []string
	route    []string
	think    []string
	scrub    int
	store    int
}

func (r *fakeRuntimeRecorder) add(dst *[]string, v string) {
	r.mu.Lock()
	*dst = append(*dst, v)
	r.mu.Unlock()
}

func (r *fakeRuntimeRecorder) snapshot() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%d|%d",
		r.egress, r.activity, r.claim, r.denial, r.gap, r.quota, r.stall,
		r.prompt, r.warn, r.route, r.think, r.scrub, r.store)
}

// fakeSodReviewStore 是 agent.SodReviewStoreAPI 的纯内存替身。
type fakeSodReviewStore struct {
	tag string
	rec *fakeRuntimeRecorder
}

func (f fakeSodReviewStore) ListPending(int64, int) ([]*db.AdversarialReviewItem, error) {
	f.rec.mu.Lock()
	f.rec.store++
	f.rec.mu.Unlock()
	return nil, nil
}

func (f fakeSodReviewStore) Resolve(int64, string, string, string) error {
	f.rec.mu.Lock()
	f.rec.store++
	f.rec.mu.Unlock()
	return nil
}

// newFakeRuntimeDeps 造一份带 tag 的完整 RuntimeDeps（15 项全备），所有落点都
// 只写入自己的 recorder，不碰数据库、不发网络请求。
func newFakeRuntimeDeps(tag string, rec *fakeRuntimeRecorder) RuntimeDeps {
	return RuntimeDeps{
		CredBreaker:         credbreaker.New(nil, nil, nil),
		EgressDenialAuditor: func(target, detail string) { rec.add(&rec.egress, tag+":"+target) },
		ActivityMirror:      func(taskID string, _ db.Activity) { rec.add(&rec.activity, tag+":"+taskID) },
		ClaimMirror: func(taskID, workerKey string, intentID int64, summary string) {
			rec.add(&rec.claim, fmt.Sprintf("%s:%s/%s/%d", tag, taskID, workerKey, intentID))
		},
		DenialWatcher: func(taskID, toolName, denialMessage string, intentID int64) {
			rec.add(&rec.denial, fmt.Sprintf("%s:%s/%s/%d", tag, taskID, toolName, intentID))
		},
		GapOpener:           func(taskID int64, kind, _ string) { rec.add(&rec.gap, fmt.Sprintf("%s:%d/%s", tag, taskID, kind)) },
		OnLLMQuotaExhausted: func(taskID string) { rec.add(&rec.quota, tag+":"+taskID) },
		OnNoProgressStall:   func(taskID string) { rec.add(&rec.stall, tag+":"+taskID) },
		PromptOverride: func(key string) (string, bool) {
			rec.add(&rec.prompt, tag+":"+key)
			return tag + ":prompt", true
		},
		PromptSplitWarn: func(key, reason string) { rec.add(&rec.warn, tag+":"+key+"/"+reason) },
		RouteDecisionNotify: func(d agent.RouteDecision) {
			rec.add(&rec.route, tag+":"+d.Role)
		},
		ThinkingOverride: func(key string) (string, string) {
			rec.add(&rec.think, tag+":"+key)
			return "enabled", "low"
		},
		SodReviewStore: fakeSodReviewStore{tag: tag, rec: rec},
		ScrubSecretEnv: func() {
			rec.mu.Lock()
			rec.scrub++
			rec.mu.Unlock()
		},
		WebSearchScope: traffic.NewWebSearchScope(nil),
	}
}

// fireServerEngineHooks 触发某台 Server 自己的引擎回调（per-Server 状态）。
func fireServerEngineHooks(s *Server, rec *fakeRuntimeRecorder) {
	if s == nil || s.engine == nil {
		return
	}
	if s.engine.ActivityMirror != nil {
		s.engine.ActivityMirror("42", db.Activity{})
	}
	if s.engine.ClaimMirror != nil {
		s.engine.ClaimMirror("42", "work#1", 7, "claim")
	}
	if s.engine.DenialWatcher != nil {
		s.engine.DenialWatcher("42", "Bash", "denied", 7)
	}
	if s.engine.GapOpener != nil {
		s.engine.GapOpener(42, "authorization", "detail")
	}
	if s.engine.OnLLMQuotaExhausted != nil {
		s.engine.OnLLMQuotaExhausted("42")
	}
	if s.engine.OnNoProgressStall != nil {
		s.engine.OnNoProgressStall("42")
	}
}

// fireGlobalHooks 触发安装包级全局的 fake 回调，返回调用痕迹快照。
func fireGlobalHooks(rec *fakeRuntimeRecorder) string {
	if got, ok := agent.PromptOverride("planner"); ok {
		rec.add(&rec.prompt, "got:"+got)
	}
	agent.PromptSplitWarn("planner", "split")
	agent.RouteDecisionNotify(agent.RouteDecision{Role: "worker"})
	if agent.SodReviewStore != nil {
		_, _ = agent.SodReviewStore.ListPending(42, 1)
	}
	return rec.snapshot()
}

// fireFakeRuntimeDeps 同时触发 Server 本地与全局落点。
func fireFakeRuntimeDeps(s *Server, rec *fakeRuntimeRecorder) string {
	fireServerEngineHooks(s, rec)
	return fireGlobalHooks(rec)
}

// snapshotRuntimeGlobals 保存可读取的包级全局，并在测试结束后还原到测试前基线。
// mcphttp / traffic / agent.ThinkingOverride / pathguard 无导出读面，统一按测试
// 基线（nil / 未登记）复位；本文件的用例不依赖其它用例的全局状态。
func snapshotRuntimeGlobals(t *testing.T) {
	t.Helper()
	prevPrompt := agent.PromptOverride
	prevWarn := agent.PromptSplitWarn
	prevRoute := agent.RouteDecisionNotify
	prevStore := agent.SodReviewStore
	prevGate := agent.ActionGateInstalled()
	prevChain := func() *sod.Chain {
		sodChainSlot.mu.Lock()
		defer sodChainSlot.mu.Unlock()
		return sodChainSlot.chain
	}()
	prevTokens := sod.ExecutorTokens()
	prevContextReader := tier0ContextReaderInstalled()
	prevMode, hadMode := os.LookupEnv(envRuntimeDepsMode)

	t.Cleanup(func() {
		agent.PromptOverride = prevPrompt
		agent.PromptSplitWarn = prevWarn
		agent.RouteDecisionNotify = prevRoute
		agent.SodReviewStore = prevStore
		agent.SetThinkingOverride(nil)
		mcphttp.SetCredBreaker(nil)
		mcphttp.SetEgressDenialAuditor(nil)
		traffic.InstallWebSearchScope(nil)
		if prevContextReader {
			sod.SetContextReader((&Server{}).sodContextReader())
		} else {
			sod.SetContextReader(nil)
		}
		sodChainSlot.mu.Lock()
		sodChainSlot.chain = prevChain
		sodChainSlot.mu.Unlock()
		sod.ResetExecutorTokensForTest()
		if prevTokens != nil {
			sod.SetExecutorTokens(prevTokens)
		}
		if prevGate {
			agent.InstallActionGate(agent.ActionGateDeps{})
		} else {
			agent.ResetActionGateForTest()
		}
		if hadMode {
			_ = os.Setenv(envRuntimeDepsMode, prevMode)
		} else {
			_ = os.Unsetenv(envRuntimeDepsMode)
		}
	})
}

// TestRuntimeDepsExplicitContainerIsolated 钉住「显式容器可注入 fake deps，且
// 两份 RuntimeDeps / Server 的依赖集互不污染」。
func TestRuntimeDepsExplicitContainerIsolated(t *testing.T) {
	snapshotRuntimeGlobals(t)

	recA, recB := &fakeRuntimeRecorder{}, &fakeRuntimeRecorder{}
	depsA := newFakeRuntimeDeps("A", recA)
	depsB := newFakeRuntimeDeps("B", recB)
	// 构造纯数据容器不应产生任何副作用。
	empty := (&fakeRuntimeRecorder{}).snapshot()
	if recA.snapshot() != empty || recB.snapshot() != empty {
		t.Fatalf("构造 RuntimeDeps 不应触发任何依赖: A=%s B=%s", recA.snapshot(), recB.snapshot())
	}

	sA := &Server{engine: &Engine{}}
	sB := &Server{engine: &Engine{}}
	sA.installRuntimeDeps(depsA)
	sB.installRuntimeDeps(depsB)

	// 全局落点是进程级单份，指向最后装入的 B；但 A/B 两台 Server 各自的引擎回调
	// 与各自的 recorder 完全隔离，互不污染。
	fireServerEngineHooks(sA, recA)
	fireServerEngineHooks(sB, recB)
	stateA, stateB := recA.snapshot(), recB.snapshot()
	if !strings.Contains(stateA, "A:42") || strings.Contains(stateA, "B:") {
		t.Fatalf("Server A 的引擎依赖被污染: %s", stateA)
	}
	if !strings.Contains(stateB, "B:42") || strings.Contains(stateB, "A:") {
		t.Fatalf("Server B 的引擎依赖被污染: %s", stateB)
	}
	globalB := fireGlobalHooks(recB)
	if !strings.Contains(globalB, "B:prompt") || !strings.Contains(globalB, "got:B:prompt") {
		t.Fatalf("全局落点应为最后装入的 B: %s", globalB)
	}
	if strings.Contains(recA.snapshot(), "B:") {
		t.Fatalf("A 的 recorder 不应被 B 的全局回调写入: %s", recA.snapshot())
	}
	if recA.scrub != 1 || recB.scrub != 1 {
		t.Fatalf("ScrubSecretEnv 应各调用一次，实际 A=%d B=%d", recA.scrub, recB.scrub)
	}
}

// TestRuntimeDepsCompatAndExplicitModesEquivalent 验证默认 compat 双写与
// ARTEX_RUNTIME_DEPS_MODE=explicit 仅显式的最终装配行为完全一致，只有旧包级
// setter 的调用次数不同。
func TestRuntimeDepsCompatAndExplicitModesEquivalent(t *testing.T) {
	runOneMode := func(t *testing.T, mode string) (state string, legacyCalls int) {
		t.Helper()
		snapshotRuntimeGlobals(t)
		if mode == "" {
			_ = os.Unsetenv(envRuntimeDepsMode)
		} else {
			_ = os.Setenv(envRuntimeDepsMode, mode)
		}
		rec := &fakeRuntimeRecorder{}
		deps := RuntimeDeps{}
		// 按 New() 的同款形态构造：旧 setter 走 keepLegacyWiring，同一份依赖
		// 登记进 deps，最后统一 installRuntimeDeps。
		legacy := func(fn func()) {
			keepLegacyWiring(func() {
				legacyCalls++
				fn()
			})
		}
		egress := func(target, detail string) { rec.add(&rec.egress, target) }
		legacy(func() { mcphttp.SetEgressDenialAuditor(egress) })
		deps.EgressDenialAuditor = egress

		prompt := func(key string) (string, bool) { rec.add(&rec.prompt, key); return "ok", true }
		legacy(func() { agent.PromptOverride = prompt })
		deps.PromptOverride = prompt

		warn := func(key, reason string) { rec.add(&rec.warn, key+"/"+reason) }
		legacy(func() { agent.PromptSplitWarn = warn })
		deps.PromptSplitWarn = warn

		notify := func(d agent.RouteDecision) { rec.add(&rec.route, d.Role) }
		legacy(func() { agent.RouteDecisionNotify = notify })
		deps.RouteDecisionNotify = notify

		// 与 New() 一致：旧行在 compat 下调真实 agent.ScrubSecretEnv，
		// explicit 下由 installRuntimeDeps 调同一个真实函数（幂等）。
		legacy(func() { agent.ScrubSecretEnv() })
		deps.ScrubSecretEnv = agent.ScrubSecretEnv

		s := &Server{engine: &Engine{}}
		s.installRuntimeDeps(deps)
		return fireFakeRuntimeDeps(s, rec), legacyCalls
	}

	compatState, compatLegacy := runOneMode(t, "")
	compatExplicitState, compatExplicitLegacy := runOneMode(t, runtimeDepsModeCompat)
	explicitState, explicitLegacy := runOneMode(t, runtimeDepsModeExplicit)

	if compatState != explicitState || compatExplicitState != explicitState {
		t.Fatalf("compat 与 explicit 行为不一致:\ncompat=%s\ncompat2=%s\nexplicit=%s",
			compatState, compatExplicitState, explicitState)
	}
	if compatLegacy == 0 || compatExplicitLegacy == 0 {
		t.Fatalf("compat 模式应执行旧 setter forwarding，实际 %d/%d", compatLegacy, compatExplicitLegacy)
	}
	if explicitLegacy != 0 {
		t.Fatalf("explicit 模式不应执行旧 setter forwarding，实际 %d", explicitLegacy)
	}
}

// installFullTier0Assembly 搭出一份完整的 Tier-0 全局钩子现场（只登记不迁移）。
func installFullTier0Assembly(t *testing.T) {
	t.Helper()
	sod.SetContextReader((&Server{}).sodContextReader())
	// 同进程前面用例（如 SoD 装配回归）可能已安装链槽位；此时复用既有装配，
	// 保证本测试在全包套件中的顺序无关性（snapshotRuntimeGlobals 会恢复全局）。
	if err := RegisterSoDChain(sod.ChainDeps{
		AgentKeyOf: sod.AgentKeyFromContext,
		Tokens:     sod.NewTokenStore(),
	}); err != nil && !strings.Contains(err.Error(), "已安装") {
		t.Fatalf("装 SoD 链失败: %v", err)
	}
	agent.InstallActionGate(agent.ActionGateDeps{})
	installTier0SecretConfigPath()
}

// TestTier0FreezeSelfCheckAcceptsFullAssembly 钉住冻结清单覆盖全部 5 项 Tier-0
// 钩子，且完整装配时自检通过。
func TestTier0FreezeSelfCheckAcceptsFullAssembly(t *testing.T) {
	snapshotRuntimeGlobals(t)

	want := []string{
		"sod.SetContextReader",
		"sodChainSlot",
		"WrapHookRunner",
		"agent.InstallActionGate",
		"pathguard.SetSecretConfigPath",
	}
	if len(tier0FrozenHooks) != len(want) {
		t.Fatalf("冻结清单应有 %d 项，实际 %d 项", len(want), len(tier0FrozenHooks))
	}
	for i, name := range want {
		if tier0FrozenHooks[i].name != name {
			t.Fatalf("冻结清单第 %d 项=%q，期望 %q", i, tier0FrozenHooks[i].name, name)
		}
	}

	installFullTier0Assembly(t)
	if err := checkTier0HooksInstalled(); err != nil {
		t.Fatalf("完整装配下自检应通过: %v", err)
	}
}

// TestTier0FreezeSelfCheckRejectsMissingHooks 逐项摘掉必需钩子，断言自检返回
// 明确错误（fail-closed，不产生「无链运行」的假安全感）。
func TestTier0FreezeSelfCheckRejectsMissingHooks(t *testing.T) {
	for _, idx := range []string{
		"sod.SetContextReader",
		"sodChainSlot",
		"WrapHookRunner",
		"agent.InstallActionGate",
		"pathguard.SetSecretConfigPath",
	} {
		t.Run(idx, func(t *testing.T) {
			snapshotRuntimeGlobals(t)
			installFullTier0Assembly(t)
			// 逐项把探针置为缺失，验证清单一对一报错（含条件项）。
			found := false
			for i := range tier0FrozenHooks {
				if tier0FrozenHooks[i].name != idx {
					continue
				}
				found = true
				prev := tier0FrozenHooks[i].probe
				tier0FrozenHooks[i].probe = func() bool { return false }
				t.Cleanup(func() { tier0FrozenHooks[i].probe = prev })
			}
			if !found {
				t.Fatalf("冻结清单缺少 %q", idx)
			}
			err := checkTier0HooksInstalled()
			if err == nil {
				t.Fatalf("缺失 %q 时自检应失败", idx)
			}
			if !strings.Contains(err.Error(), idx) || !strings.Contains(err.Error(), "Tier-0 全局钩子自检失败") {
				t.Fatalf("错误信息应点名缺失钩子 %q，实际: %v", idx, err)
			}
		})
	}

	// 再验一次真实全局摘链：链槽位清空时自检必须拒绝启动，而不是放行「无链运行」。
	t.Run("real_detached_chain", func(t *testing.T) {
		snapshotRuntimeGlobals(t)
		installFullTier0Assembly(t)
		sodChainSlot.mu.Lock()
		sodChainSlot.chain = nil
		sodChainSlot.mu.Unlock()
		err := checkTier0HooksInstalled()
		if err == nil || !strings.Contains(err.Error(), "sodChainSlot") {
			t.Fatalf("摘链后自检应报 sodChainSlot 缺失，实际: %v", err)
		}
	})
}

// TestRuntimeDepsNewModesEndToEnd 用真实 New() 走完 compat / explicit 两档，
// 断言两档启动自检全过、装配出的落点集合等价（独立派生库 artex_test_runtimedeps_d2）。
func TestRuntimeDepsNewModesEndToEnd(t *testing.T) {
	dsn, release, err := testdb.Setup("runtimedeps_d2")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(release)
	prevDSN := os.Getenv("ARTEX_PG_DSN")
	t.Cleanup(func() { _ = os.Setenv("ARTEX_PG_DSN", prevDSN) })

	runNew := func(t *testing.T, mode string) {
		t.Helper()
		snapshotRuntimeGlobals(t)
		if err := os.Setenv("ARTEX_PG_DSN", dsn); err != nil {
			t.Fatalf("设置测试 DSN 失败: %v", err)
		}
		if mode == "" {
			_ = os.Unsetenv(envRuntimeDepsMode)
		} else {
			_ = os.Setenv(envRuntimeDepsMode, mode)
		}
		m, err := NewManager(t.TempDir(), "")
		if err != nil {
			t.Skipf("postgres unavailable (%v) — skipping", err)
		}
		t.Cleanup(func() { m.Close() })

		s := New(testServerCtx(t), m, t.TempDir(), t.TempDir(), t.TempDir())
		if err := checkTier0HooksInstalled(); err != nil {
			t.Fatalf("mode=%q 启动自检失败: %v", mode, err)
		}
		if !SoDChainInstalled() || !agent.ActionGateInstalled() {
			t.Fatalf("mode=%q Tier-0 钩子未就位", mode)
		}
		if s.engine.ActivityMirror == nil || s.engine.ClaimMirror == nil || s.engine.DenialWatcher == nil ||
			s.engine.GapOpener == nil || s.engine.OnLLMQuotaExhausted == nil || s.engine.OnNoProgressStall == nil {
			t.Fatalf("mode=%q 引擎非 Tier-0 依赖装配不全", mode)
		}
		if agent.PromptOverride == nil || agent.PromptSplitWarn == nil || agent.RouteDecisionNotify == nil ||
			agent.SodReviewStore == nil {
			t.Fatalf("mode=%q agent 非 Tier-0 依赖装配不全", mode)
		}
	}

	// 两档分别跑在独立子测试里，避免 db.DSN 缓存与派生库重建互相踩。
	t.Run("compat", func(t *testing.T) { runNew(t, runtimeDepsModeCompat) })
	t.Run("explicit", func(t *testing.T) { runNew(t, runtimeDepsModeExplicit) })
}

// TestRuntimeDepsInstalledBeforeBackgroundLoops 静态钉住 CARD-11 的启动顺序，
// 对 compat / explicit 两档同时生效：New() 中 deps 登记与 s.installRuntimeDeps(deps)
// 必须早于所有后台 goroutine 启动（显式模式不再有「循环已跑、依赖未装」的竞态窗口）；
// compat 档旧 inline 装配行按原相对顺序逐字保留；Tier-0 fail-closed 自检仍在末尾。
// 纯源码断言，不连 DB、不启动后台循环。
func TestRuntimeDepsInstalledBeforeBackgroundLoops(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("读取 server.go 失败: %v", err)
	}
	const newHeader = "func New(ctx context.Context, m *Manager, skillDir string, dataDir string, keyDir string) *Server {"
	code := string(src)
	start := strings.Index(code, newHeader)
	if start < 0 {
		t.Fatalf("server.go 缺少 New() 定义")
	}
	// 顶层右花括号（列 0）即 New() 结尾；函数体内部一律缩进。
	endRel := strings.Index(code[start:], "\n}\n")
	if endRel < 0 {
		t.Fatalf("无法确定 New() 函数结尾")
	}
	body := code[start : start+endRel+2]

	depsIdx := strings.Index(body, "deps := RuntimeDeps{")
	installCalls := strings.Count(body, "s.installRuntimeDeps(deps)")
	installIdx := strings.Index(body, "s.installRuntimeDeps(deps)")
	if depsIdx < 0 || installCalls != 1 {
		t.Fatalf("New() 应有且仅有一处 deps 登记与 installRuntimeDeps 调用: deps=%d calls=%d", depsIdx, installCalls)
	}
	if installIdx <= depsIdx {
		t.Fatalf("s.installRuntimeDeps(deps) 应在 deps 登记之后")
	}

	// 遍历 New() 内全部后台 goroutine 启动（含 !testing.Testing() 与 m.pg 分支）。
	goLocs := regexp.MustCompile(`(?m)^[ \t]*go[ \t]+`).FindAllStringIndex(body, -1)
	if len(goLocs) == 0 {
		t.Fatalf("New() 中未找到后台 goroutine 启动")
	}
	for _, loc := range goLocs {
		if loc[0] <= installIdx {
			rest := body[loc[0]:]
			if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
				rest = rest[:nl]
			}
			t.Fatalf("后台 goroutine 早于 s.installRuntimeDeps(deps) 启动: %q", strings.TrimSpace(rest))
		}
	}
	for _, want := range []string{
		"go s.RunSupervisionLoop(s.ctx)",
		"go s.RunPendingSweeper(s.ctx)",
		"go s.RunEscalationExpirySweeper(s.ctx)",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("New() 缺少预期后台循环 %q", want)
		}
	}

	// compat 档 inline 装配行按原相对顺序逐字保留（双写同值）。
	legacyOrder := []string{
		"keepLegacyWiring(func() { mcphttp.SetCredBreaker(s.credBreaker) })",
		"keepLegacyWiring(func() { mcphttp.SetEgressDenialAuditor(egressDenialAuditor) })",
		"keepLegacyWiring(func() { s.engine.ActivityMirror = s.onEngineTaskActivity })",
		"keepLegacyWiring(func() { s.engine.ClaimMirror = s.onEngineIntentClaim })",
		"keepLegacyWiring(func() { s.engine.DenialWatcher = denialWatcher })",
		"keepLegacyWiring(func() { s.engine.GapOpener = s.openGap })",
		"keepLegacyWiring(func() { s.engine.OnLLMQuotaExhausted = s.autoPauseTaskOnLLMQuota })",
		"keepLegacyWiring(func() { s.engine.OnNoProgressStall = s.autoPauseTaskOnNoProgress })",
		"keepLegacyWiring(func() { agent.PromptOverride = promptOverride })",
		"keepLegacyWiring(func() { agent.PromptSplitWarn = promptSplitWarn })",
		"keepLegacyWiring(func() { agent.RouteDecisionNotify = routeDecisionNotify })",
		"keepLegacyWiring(func() { agent.SetThinkingOverride(thinkingOverride) })",
		"keepLegacyWiring(func() { agent.SodReviewStore = reviewStore })",
		"keepLegacyWiring(func() { traffic.InstallWebSearchScope(webSearchScope) })",
		"keepLegacyWiring(func() { agent.ScrubSecretEnv() })",
	}
	prev := -1
	for _, line := range legacyOrder {
		idx := strings.Index(body, line)
		if idx < 0 {
			t.Fatalf("compat inline 装配行缺失: %s", line)
		}
		if idx <= prev {
			t.Fatalf("compat inline 装配顺序被改变: %s", line)
		}
		prev = idx
	}

	// Tier-0 fail-closed 自检仍在所有装配与后台启动之后。
	checkIdx := strings.Index(body, "if err := checkTier0HooksInstalled(); err != nil {")
	if checkIdx < 0 || checkIdx <= goLocs[len(goLocs)-1][0] || checkIdx <= prev {
		t.Fatalf("checkTier0HooksInstalled() 应保留在装配末尾")
	}
}
