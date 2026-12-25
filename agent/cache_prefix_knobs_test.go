package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// 1B+1C 定向单测（零 DB/零 LLM，不影响并行 agent 的派生测试库）：
//   - 断点稳定：段级稳定/动态标注 + 段级 hash，证明断点后无逐请求易变内容；
//   - 失效原因码：4 类白名单 + unobserved 基线 + 未知值回落；
//   - 三层旋钮：按 lane/任务类别、边界夹取、一键回滚、既有压缩不回归。

func TestCachePrefixStabilitySegmentsAndHashes(t *testing.T) {
	static := []string{"稳定系统主体\n\n中间产物输出规约", "全局 MCP 块"}
	dynA := []string{"本次意图的专属工作目录 `/data/tasks/42/i7`", "\n\n当前时间：2026-01-01 00:00:00 CST"}
	dynB := []string{"本次意图的专属工作目录 `/data/tasks/42/i8`", "\n\n当前时间：2026-01-02 01:02:03 CST"}

	repA := cachePrefixStability(static, dynA)
	repB := cachePrefixStability(static, dynB)
	if !repA.Stable || !repB.Stable {
		t.Fatalf("纯稳定前缀应判 stable: leaksA=%v leaksB=%v", repA.Leaks, repB.Leaks)
	}
	if repA.Boundary != len(static) || len(repA.Segments) != len(static)+len(dynA) {
		t.Fatalf("断点/段数不符: boundary=%d segments=%d", repA.Boundary, len(repA.Segments))
	}
	for i := range static {
		if repA.Segments[i].Class != prefixClassStable || repB.Segments[i].Class != prefixClassStable {
			t.Fatalf("第 %d 段应为 stable", i)
		}
		if repA.Segments[i].Hash != repB.Segments[i].Hash {
			t.Fatalf("第 %d 段稳定 hash 随动态内容变化", i)
		}
	}
	for i := range dynA {
		idx := len(static) + i
		if repA.Segments[idx].Class != prefixClassDynamic {
			t.Fatalf("第 %d 段应为 dynamic", idx)
		}
		if repA.DynamicHashes[i] == repB.DynamicHashes[i] {
			t.Fatalf("动态段 hash 应随逐请求内容变化（第 %d 段）", i)
		}
	}
	if repA.PrefixHash != repB.PrefixHash || repA.LayoutHash != repB.LayoutHash {
		t.Fatal("稳定前缀指纹/布局指纹必须跨逐请求变化恒定")
	}
	if repA.PrefixHash == "" || repA.LayoutHash == repA.PrefixHash {
		t.Fatal("前缀指纹与布局指纹应为确定性 sha256 且彼此独立")
	}
	// 确定性：相同输入重复调用结果完全一致。
	if again := cachePrefixStability(static, dynA); again.PrefixHash != repA.PrefixHash ||
		again.LayoutHash != repA.LayoutHash || again.Stable != repA.Stable {
		t.Fatal("cachePrefixStability 必须是纯函数")
	}
}

func TestCachePrefixStabilityDetectsVolatileLeak(t *testing.T) {
	for _, leak := range prefixVolatileMarkers {
		rep := cachePrefixStability([]string{"稳定段" + leak}, []string{"动态尾"})
		if rep.Stable || len(rep.Leaks) == 0 {
			t.Fatalf("稳定段泄漏 %q 未被检出: %+v", leak, rep)
		}
	}
	rep := cachePrefixStability([]string{"稳定段\n当前时间：2026-01-01 00:00:00 CST"}, nil)
	if rep.Stable || len(rep.Leaks) == 0 {
		t.Fatal("稳定段内嵌时间戳未被检出")
	}
}

func TestSystemWithCachePrefixDiagnosedPreservesBaseline(t *testing.T) {
	const (
		runDir     = "/data/tasks/42/i7"
		intentName = "probe"
	)
	stable, _ := workerSystem("", "", "/data", runDir)
	const dynamic = "\n\n当前时间：2026-01-01 00:00:00 CST"
	baseSys, baseBoundary := workerSystemSegments(stable, runDir, "意图："+intentName, "\n\n本意图 asset_ids 对应的目标资产：[]", DeferredInfo{}, dynamic)
	diagSys, diagBoundary, rep := workerSystemSegmentsDiagnosed(stable, runDir, "意图："+intentName, "\n\n本意图 asset_ids 对应的目标资产：[]", DeferredInfo{}, dynamic)
	if diagBoundary != baseBoundary || strings.Join(diagSys, "\n\n") != strings.Join(baseSys, "\n\n") {
		t.Fatal("诊断包装不得改变 system 字节或 boundary")
	}
	if !rep.Stable {
		t.Fatalf("worker 稳定前缀不应检出易变内容: %v", rep.Leaks)
	}
	if rep.Boundary != baseBoundary {
		t.Fatalf("诊断断点=%d，基线=%d", rep.Boundary, baseBoundary)
	}
	for i, seg := range rep.Segments {
		want := prefixClassStable
		if i >= rep.Boundary {
			want = prefixClassDynamic
		}
		if seg.Class != want {
			t.Fatalf("段 #%d 分类=%s，want %s", i, seg.Class, want)
		}
		if seg.Hash == "" {
			t.Fatalf("段 #%d 缺段级 hash", i)
		}
	}
	// 断点后承载全部逐请求易变内容，稳定前缀一字不漏都不含它们。
	prefix := joinedSegs(diagSys[:diagBoundary])
	tail := joinedSegs(diagSys[diagBoundary:])
	for _, volatile := range []string{runDir, "probe", "本意图 asset_ids", "当前时间："} {
		if strings.Contains(prefix, volatile) {
			t.Fatalf("断点前缀泄漏逐请求易变内容 %q", volatile)
		}
		if !strings.Contains(tail, volatile) {
			t.Fatalf("断点后尾段缺逐请求易变内容 %q", volatile)
		}
	}
	// 同一稳定段 + 另一意图的动态尾 ⇒ PrefixHash/LayoutHash 恒定，动态 hash 变化。
	_, _, rep2 := workerSystemSegmentsDiagnosed(stable, "/data/tasks/42/i8", "意图：other", "", DeferredInfo{}, dynamic)
	if rep2.PrefixHash != rep.PrefixHash || rep2.LayoutHash != rep.LayoutHash {
		t.Fatal("跨意图复用时缓存前缀指纹必须保持不变")
	}
}

func TestPrefixInvalidationReasonWhitelist(t *testing.T) {
	prev := prefixSignature{
		PrefixHash: "h1", LayoutHash: "l1",
		Thinking: "", Effort: "", ToolsHash: "tools-A", ContextSlim: false,
	}
	if got := classifyPrefixInvalidation(false, prefixSignature{}, prev, ""); got != db.PrefixInvalidationUnobserved {
		t.Fatalf("首轮无基线应落 unobserved，得到 %q", got)
	}
	cases := []struct {
		name  string
		cur   prefixSignature
		extra string
		want  string
	}{
		{"thinking_effort", prefixSignature{PrefixHash: "h1", LayoutHash: "l1", Thinking: "enabled", Effort: "", ToolsHash: "tools-A"}, "", llmrec.PrefixInvalidationThinkingEffort},
		{"effort", prefixSignature{PrefixHash: "h1", LayoutHash: "l1", Thinking: "", Effort: "high", ToolsHash: "tools-A"}, "", llmrec.PrefixInvalidationEffort},
		{"toolset_change", prefixSignature{PrefixHash: "h1", LayoutHash: "l1", Thinking: "", Effort: "", ToolsHash: "tools-B"}, "", llmrec.PrefixInvalidationToolset},
		{"context_slim_transition", prefixSignature{PrefixHash: "h1", LayoutHash: "l1", Thinking: "", Effort: "", ToolsHash: "tools-A", ContextSlim: true}, "", llmrec.PrefixInvalidationContextSlim},
		{"context_slim_signal", prev, llmrec.PrefixInvalidationContextSlim, llmrec.PrefixInvalidationContextSlim},
		{"unknown_change_not_guessed", prefixSignature{PrefixHash: "h2", LayoutHash: "l2", Thinking: "", Effort: "", ToolsHash: "tools-A"}, "", db.PrefixInvalidationUnobserved},
		{"unknown_extra_not_guessed", prev, "model_name_guess", db.PrefixInvalidationUnobserved},
		{"no_change", prev, "", db.PrefixInvalidationUnobserved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPrefixInvalidation(true, prev, tc.cur, tc.extra)
			if got != tc.want {
				t.Fatalf("classifyPrefixInvalidation=%q, want %q", got, tc.want)
			}
			if normalized := llmrec.NormalizeInvalidationReason(got); normalized != got {
				t.Fatalf("原因码 %q 不在 llmrec 白名单内", got)
			}
		})
	}
	if got := llmrec.NormalizeInvalidationReason("speculative-model-switch"); got != db.PrefixInvalidationUnobserved {
		t.Fatalf("未知原因码必须回落 unobserved，得到 %q", got)
	}
}

func TestPrefixObservationContextPropagationAndAttribution(t *testing.T) {
	ctx := transcript.WithSessionID(context.Background(), "exp999-worker-i1")
	obs := llmrec.PrefixObservation{
		BreakpointHash: "bp-hash", PrefixFingerprint: "pf-hash",
		InvalidationReason: llmrec.PrefixInvalidationEffort,
		MicroClear:         2, Compaction: 1, Handoff: 3,
	}
	got := llmrec.PrefixObservationFrom(llmrec.WithPrefixObservation(ctx, obs))
	if got != obs {
		t.Fatalf("PrefixObservation 透传被改: %+v", got)
	}
	if empty := llmrec.PrefixObservationFrom(context.Background()); empty != (llmrec.PrefixObservation{}) {
		t.Fatalf("无观测时应为零值: %+v", empty)
	}

	// 同一会话键两次不同签名 ⇒ 确定性归因；同时三层事件计数并入观测。
	key := "test-prefix-obs-" + t.Name()
	sig1 := prefixSignature{Thinking: "enabled", Effort: "low", ToolsHash: "t1"}
	sig2 := prefixSignature{Thinking: "enabled", Effort: "high", ToolsHash: "t1"}
	r1 := observePrefixSignature(key, sig1, "")
	r2 := observePrefixSignature(key, sig2, "")
	if r1 != db.PrefixInvalidationUnobserved || r2 != llmrec.PrefixInvalidationEffort {
		t.Fatalf("会话内归因 r1=%q r2=%q，want unobserved/effort", r1, r2)
	}
	recordContextLayerEvent(key, contextLayerMicroClear)
	recordContextLayerEvent(key, contextLayerMicroClear)
	recordContextLayerEvent(key, contextLayerCompaction)
	recordContextLayerEvent(key, contextLayerHandoff)
	counts := contextLayerCountsOf(key)
	if counts.MicroClear != 2 || counts.Compaction != 1 || counts.Handoff != 1 {
		t.Fatalf("三层事件计数不符: %+v", counts)
	}
	rep := cachePrefixStability([]string{"稳定段"}, nil)
	opts := &agentcore.Options{Thinking: "enabled", ReasoningEffort: "high"}
	derived := prefixObservationFor(ctx, "worker", rep, opts, "")
	if derived.BreakpointHash != rep.LayoutHash || derived.PrefixFingerprint != rep.PrefixHash {
		t.Fatalf("观测 hash 与诊断报告不一致: %+v", derived)
	}
}

func TestContextKnobsDefaultOffAndOneKeyRollback(t *testing.T) {
	const env = contextKnobsEnableEnv
	prev, had := os.LookupEnv(env)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(env, prev)
		} else {
			_ = os.Unsetenv(env)
		}
	})
	_ = os.Unsetenv(env)
	scope := contextKnobScope{Lane: "worker", Category: "asset_collection"}
	if contextKnobsEnabled(scope) {
		t.Fatal("默认必须关闭，保证既有压缩零回归")
	}
	base := compactionConfig(200000)
	cfg := compactionConfigFor(200000, scope)
	if cfg.ContextWindow != base.ContextWindow || cfg.AutoCompactRatio != base.AutoCompactRatio {
		t.Fatalf("默认旋钮改变了压缩配置: %+v vs %+v", cfg, base)
	}
	// 一键回滚：即使 settings/常量档位存在，env=off 立即回基线。
	_ = os.Setenv(env, "on")
	if !contextKnobsEnabled(scope) {
		t.Fatal("env=on 应打开旋钮")
	}
	enabledCfg := compactionConfigFor(200000, scope)
	_ = os.Setenv(env, "off")
	rolled := compactionConfigFor(200000, scope)
	if rolled.ContextWindow != base.ContextWindow || rolled.AutoCompactRatio != base.AutoCompactRatio {
		t.Fatal("env=off 一键回滚未回到基线")
	}
	if enabledCfg.ContextWindow == base.ContextWindow {
		t.Fatal("开启旋钮后应能按 lane/类别调整有效窗口（micro 提前）")
	}
}

func TestContextKnobThresholdsBoundsAndLaneCategoryProfiles(t *testing.T) {
	profiles := []struct {
		lane, category string
	}{
		{"worker", "asset_collection"},
		{"worker", "edge_exploration"},
		{"worker", ""},
		{"planner", ""},
		{"mainagent", ""},
		{"chat", ""},
	}
	for _, p := range profiles {
		prof := defaultContextKnobProfile(p.lane, p.category)
		if prof.MicroRatio < contextMicroRatioFloor || prof.MicroRatio > contextMicroRatioCeil {
			t.Fatalf("lane=%s category=%s micro 越界: %v", p.lane, p.category, prof.MicroRatio)
		}
		if prof.AutoRatio < contextAutoRatioFloor || prof.AutoRatio > contextAutoRatioCeil {
			t.Fatalf("lane=%s category=%s auto 越界: %v", p.lane, p.category, prof.AutoRatio)
		}
		cw, ar := resolveContextKnobThresholds(200000, prof, compactTriggerRatio)
		cfg := &compaction.Config{ContextWindow: cw, AutoCompactRatio: ar}
		micro, auto := contextKnobThresholds(cfg)
		baseMicro, baseAuto := contextKnobThresholds(compactionConfig(200000))
		if micro <= 0 || auto <= 0 || micro > baseMicro || auto > baseAuto {
			t.Fatalf("lane=%s category=%s 触发水位不得晚于基线: micro=%d/%d auto=%d/%d",
				p.lane, p.category, micro, baseMicro, auto, baseAuto)
		}
	}
	// 极端旋钮值必须夹取，且永不推后显式 ARTEX_COMPACT_TRIGGER_RATIO。
	t.Setenv("ARTEX_COMPACT_TRIGGER_RATIO", "0.4")
	base := compactionConfig(200000)
	_, baseAuto := contextKnobThresholds(base)
	for _, prof := range []contextKnobProfile{
		{MicroRatio: 0.01, AutoRatio: 0.01},
		{MicroRatio: 0.99, AutoRatio: 0.99},
		{MicroRatio: 0.60, AutoRatio: 0.95},
	} {
		cw, ar := resolveContextKnobThresholds(200000, prof, base.AutoCompactRatio)
		if cw <= contextSummaryReserve || ar <= 0 || ar >= 1 {
			t.Fatalf("极端旋钮产生非法配置: cw=%d ar=%v", cw, ar)
		}
		_, auto := contextKnobThresholds(&compaction.Config{ContextWindow: cw, AutoCompactRatio: ar})
		if auto > baseAuto {
			t.Fatalf("显式 env 触发线被旋钮放宽: auto=%d > base=%d", auto, baseAuto)
		}
	}
	// 未知 lane 保持基线。
	unknown := defaultContextKnobProfile("unknown-lane", "")
	if unknown.MicroRatio != contextMicroRatioCeil || unknown.Scratchpad {
		t.Fatalf("未知 lane 不应擅自收紧: %+v", unknown)
	}
}

func TestContextLayerScratchpadAndCompactorAccounting(t *testing.T) {
	const env = contextKnobsEnableEnv
	prev, had := os.LookupEnv(env)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(env, prev)
		} else {
			_ = os.Unsetenv(env)
		}
	})
	dir := t.TempDir()
	scope := contextKnobScope{Lane: "worker", Category: "asset_collection", RunDir: dir}
	counts := contextLayerCounts{MicroClear: 3, Compaction: 2, Handoff: 1}

	_ = os.Unsetenv(env)
	writeContextScratchpad(scope, counts)
	if _, err := os.Stat(filepath.Join(dir, contextScratchpadFile)); !os.IsNotExist(err) {
		t.Fatal("旋钮关闭时不应写 scratchpad")
	}
	_ = os.Setenv(env, "on")
	writeContextScratchpad(scope, counts)
	raw, err := os.ReadFile(filepath.Join(dir, contextScratchpadFile))
	if err != nil {
		t.Fatalf("旋钮开启时应写 scratchpad: %v", err)
	}
	if len(raw) > contextScratchpadMaxBytes {
		t.Fatalf("scratchpad 超出有界上限: %d", len(raw))
	}
	for _, want := range []string{"record_progress", "micro_clear=3", "compaction=2", "handoff=1", "asset_collection"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("scratchpad 缺 %q: %s", want, raw)
		}
	}

	// 三层事件记账包裹：微压缩清除 + 新压缩边界 ⇒ 对应计数各 +1。
	key := "test-layer-compactor-" + t.Name()
	before := []llm.Message{{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.ToolResultText("t1", "old tool output", false),
			llm.ToolResultText("t2", "recent tool output", false),
		},
	}}
	after := []llm.Message{
		before[0],
		llm.BoundaryMessage(llm.BoundaryMeta{Trigger: "auto"}),
		llm.UserText("summary"),
	}
	after[0].Content = []llm.ContentBlock{
		llm.ToolResultText("t1", normaMicroClearedMessage, false),
		llm.ToolResultText("t2", "recent tool output", false),
	}
	inner := &recordingCompactor{preOut: after, reactiveOut: after}
	wrap := &contextLayerCompactor{inner: inner, sessionKey: key}
	got := wrap.Pre(context.Background(), before, 0)
	if len(got) != len(after) || inner.preCalls != 1 {
		t.Fatal("contextLayerCompactor.Pre 未原样委托")
	}
	c := contextLayerCountsOf(key)
	if c.MicroClear != 1 || c.Compaction != 1 {
		t.Fatalf("Pre 差分事件计数不符: %+v", c)
	}
	if _, ok := wrap.Reactive(context.Background(), before); !ok || inner.reactiveCalls != 1 {
		t.Fatal("contextLayerCompactor.Reactive 未原样委托")
	}
	c = contextLayerCountsOf(key)
	if c.Compaction != 2 {
		t.Fatalf("Reactive 应再记一次 compaction: %+v", c)
	}
	boom := errors.New("413 too long")
	if !wrap.IsOverflow(boom) || wrap.IsOverflow(nil) {
		t.Fatal("IsOverflow 委托失败")
	}
}

type recordingCompactor struct {
	preOut, reactiveOut     []llm.Message
	preCalls, reactiveCalls int
}

func (r *recordingCompactor) Pre(_ context.Context, _ []llm.Message, _ int) []llm.Message {
	r.preCalls++
	return r.preOut
}
func (r *recordingCompactor) Reactive(_ context.Context, _ []llm.Message) ([]llm.Message, bool) {
	r.reactiveCalls++
	return r.reactiveOut, true
}
func (r *recordingCompactor) IsOverflow(err error) bool { return compaction.IsOverflow(err) }

func TestContextKnobsNoRegressionOnExistingCompaction(t *testing.T) {
	// 既有压缩入口（compact_test.go 覆盖的策略与 wiring）保持原状。
	cfg := compactionConfig(200000)
	if cfg.AutoCompactRatio != compactTriggerRatio {
		t.Fatalf("既有 75%% 默认触发线回归: %v", cfg.AutoCompactRatio)
	}
	opts := &agentcore.Options{Compaction: cfg}
	enableParallelCompact(opts, nil, nil)
	if opts.Compactor != nil || opts.Compaction == nil {
		t.Fatal("nil provider 时既有 enableParallelCompact 行为回归")
	}
	// 真实 Compactor 接线时只包一层只读观测，Pre/Reactive 行为等价。
	key := "test-existing-compact-" + t.Name()
	opts2 := &agentcore.Options{Compaction: compactionConfig(200000), Provider: &cFakeProvider{}}
	attachContextLayerCompactor(opts2, key)
	if opts2.Compaction != nil {
		t.Fatal("attachContextLayerCompactor 应避免 Compactor/Compaction 并存告警")
	}
	if _, ok := opts2.Compactor.(*contextLayerCompactor); !ok {
		t.Fatal("应挂上只读观测 compactor")
	}
	if out := opts2.Compactor.Pre(context.Background(), []llm.Message{llm.UserText("hi")}, 0); len(out) != 1 {
		t.Fatalf("短历史不应被压缩: %d", len(out))
	}
}

func TestContextKnobToolSetHashDeterministicOrderIndependent(t *testing.T) {
	toolA := staticNameTool("A")
	toolB := staticNameTool("B")
	h1 := hashToolSet([]actool.CoreTool{toolA, toolB}, []string{"mcp__x__a", "mcp__x__b"})
	h2 := hashToolSet([]actool.CoreTool{toolB, toolA}, []string{"mcp__x__b", "mcp__x__a"})
	if h1 != h2 || h1 == "" {
		t.Fatal("工具集 hash 应与顺序无关且非空")
	}
	if h3 := hashToolSet([]actool.CoreTool{toolA, toolB}, []string{"mcp__x__a"}); h3 == h1 {
		t.Fatal("工具集变化必须反映到 hash")
	}
}

type staticNameTool string

func (s staticNameTool) Name() string                           { return string(s) }
func (s staticNameTool) Description() string                    { return "" }
func (s staticNameTool) Prompt() string                         { return "" }
func (s staticNameTool) InputSchema() map[string]any            { return nil }
func (s staticNameTool) IsReadOnly(json.RawMessage) bool        { return true }
func (s staticNameTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (s staticNameTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Decision{}
}
func (s staticNameTool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	return actool.Result{}, nil
}

// NOA 回归：实现了 harness.ContextView 的 compactor 不得被只读记账包装，
// 否则 harness/query.go 的 ContextView 断言失败会静默禁用 NOA 视图投影。
type contextViewFakeCompactor struct{}

func (contextViewFakeCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message {
	return msgs
}
func (contextViewFakeCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	return msgs, false
}
func (contextViewFakeCompactor) IsOverflow(error) bool { return false }
func (contextViewFakeCompactor) View(_ context.Context, msgs []llm.Message) []llm.Message {
	return msgs
}

func TestAttachContextLayerCompactorPreservesNOAContextView(t *testing.T) {
	noa := contextViewFakeCompactor{}
	opts := &agentcore.Options{Compactor: noa}
	attachContextLayerCompactor(opts, "session-noa")
	if _, ok := opts.Compactor.(harness.ContextView); !ok {
		t.Fatal("实现 ContextView 的 compactor 被包装/替换，NOA 投影将被静默禁用")
	}
}
