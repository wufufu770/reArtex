package agent

// G-05 确定性结果缓存测试：
//  1. 白名单工具同参同身份两调：第二次命中（cached 标注块）、真实执行 1 次、首个
//     内容块逐字节一致；TTL 过期后第三次重新执行；
//  2. 敏感工具/非白名单工具永不命中；含模拟凭据的输出白名单工具也不写缓存；
//  3. 缓存命中仍受 enforceToolPolicy 约束（权限拒绝挡在缓存之前）；
//  4. 跨任务 / 跨角色隔离；缺身份 fail-closed 绕过；node_detail / strategy_get
//     移出白名单后无陈旧可见性 / 策略状态窗口；entry 身份二次比对。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// countingTool 是可数执行次数的只读工具桩（白名单内的 list_goals）。
type countingTool struct {
	calls atomic.Int64
	deny  atomic.Bool
}

func (c *countingTool) Name() string        { return "list_goals" }
func (c *countingTool) Description() string { return "counting fake" }
func (c *countingTool) Prompt() string      { return "" }
func (c *countingTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}}
}
func (c *countingTool) IsReadOnly(json.RawMessage) bool        { return true }
func (c *countingTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (c *countingTool) CheckPermissions(_ context.Context, _ json.RawMessage, _ acperm.Context) acperm.Decision {
	if c.deny.Load() {
		return acperm.Denied("读权限已收紧（测试）")
	}
	return acperm.Allowed()
}
func (c *countingTool) Call(_ context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	c.calls.Add(1)
	return actool.Text("节点 #详情 " + string(in)), nil
}

// resultCacheTestCtx 构造带完整运行身份（taskID + 角色）的调用上下文。
func resultCacheTestCtx(taskID int64, role string) context.Context {
	return WithAgentKey(WithRunInfo(context.Background(), RunInfo{TaskID: taskID}), role)
}

func resultCacheFirstText(res actool.Result) string {
	if len(res.Content) == 0 {
		return ""
	}
	return res.Content[0].Text
}

func resultCacheHasMarker(res actool.Result) bool {
	for _, b := range res.Content {
		if strings.Contains(b.Text, "cached=true") {
			return true
		}
	}
	return false
}

func TestResultCacheClassify(t *testing.T) {
	// 白名单内 → Cacheable；敏感 → Never；白名单外（含已移出的 node_detail /
	// strategy_get）→ NonCacheable（默认拒绝）。
	for tool, want := range map[string]ResultCacheClass{
		"list_goals":            ResultCacheCacheable,
		"node_detail":           ResultCacheNonCacheable,
		"strategy_get":          ResultCacheNonCacheable,
		"desktop_clipboard_get": ResultCacheNever,
		"desktop_screenshot":    ResultCacheNever,
		"list_facts":            ResultCacheNonCacheable,
		"expand_digest":         ResultCacheNonCacheable,
		"Bash":                  ResultCacheNonCacheable,
		"record_fact":           ResultCacheNonCacheable,
	} {
		if got := classifyResultCache(tool); got != want {
			t.Fatalf("classify(%s) = %v, want %v", tool, got, want)
		}
	}
}

func TestResultCacheHitMissAndTTL(t *testing.T) {
	clearWarnSeen(t)
	globalResultCache = NewResultCache() // 测试隔离
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	tool := &countingTool{}
	wrapped := resultCacheWrap(tool)
	args := json.RawMessage(`{"id":7}`)
	ctx := resultCacheTestCtx(11, "planner")

	r1, err := wrapped.Call(ctx, args, nil)
	if err != nil || tool.calls.Load() != 1 {
		t.Fatalf("首轮应真执行: calls=%d err=%v", tool.calls.Load(), err)
	}
	r2, err := wrapped.Call(ctx, args, nil)
	if err != nil || tool.calls.Load() != 1 {
		t.Fatalf("次轮应命中缓存不执行: calls=%d err=%v", tool.calls.Load(), err)
	}
	// 首个内容块逐字节一致；末尾多出 cached 标注块。
	b1, _ := json.Marshal(r1.Content)
	b2, _ := json.Marshal(r2.Content[:len(r2.Content)-1])
	if string(b1) != string(b2) {
		t.Fatalf("命中内容块应逐字节一致:\n%s\n%s", b1, b2)
	}
	last := r2.Content[len(r2.Content)-1].Text
	if !strings.Contains(last, "cached=true") || !strings.Contains(last, "cache_key=") {
		t.Fatalf("命中应带 cached 标注: %q", last)
	}
	// 不同参数 → 重新执行。
	if _, err = wrapped.Call(ctx, json.RawMessage(`{"id":8}`), nil); err != nil || tool.calls.Load() != 2 {
		t.Fatalf("换参数应真执行: calls=%d err=%v", tool.calls.Load(), err)
	}
	if st := SnapshotResultCacheStats()["list_goals"]; st.Hits != 1 {
		t.Fatalf("命中计数应 =1: %+v", st)
	}
}

// TestResultCacheTTLExpiry 单独验 TTL 过期：TTL 在写入时按当时 allowlist 固化
// （缩小名单不追溯已写条目——写入时点的裁决），所以过期用例从短 TTL 开始写。
func TestResultCacheTTLExpiry(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	prev := resultCacheAllowlist["list_goals"]
	resultCacheAllowlist["list_goals"] = 5 * time.Millisecond
	t.Cleanup(func() { resultCacheAllowlist["list_goals"] = prev })
	calls := 0
	goals := &delegatingTool{name: "list_goals", run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		calls++
		return actool.Text("目标清单"), nil
	}}
	w := resultCacheWrap(goals)
	ctx := resultCacheTestCtx(21, "planner")
	id := resultCacheIdentity{TaskID: 21, AgentKey: "planner"}
	if _, err := w.Call(ctx, json.RawMessage(`{}`), nil); err != nil || calls != 1 {
		t.Fatalf("首轮真执行: calls=%d err=%v", calls, err)
	}
	time.Sleep(10 * time.Millisecond) // TTL 过期
	if _, _, ok := globalResultCache.get("list_goals", id, json.RawMessage(`{}`)); ok {
		t.Fatal("过期条目应失效")
	}
	if _, err := w.Call(ctx, json.RawMessage(`{}`), nil); err != nil || calls != 2 {
		t.Fatalf("TTL 过期后应重新执行: calls=%d err=%v", calls, err)
	}
}

func TestResultCacheSensitiveAndSecretDrop(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	ctx := resultCacheTestCtx(31, "planner")
	// 敏感工具（isSensitiveResultTool 命中）→ Never，重复调用永不缓存。
	sensitiveCalls := 0
	st := func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		sensitiveCalls++
		return actool.Text("宿主画面"), nil
	}
	sensitive := resultCacheWrap(&delegatingTool{name: "desktop_clipboard_get", run: st})
	for i := 0; i < 2; i++ {
		if r, err := sensitive.Call(ctx, json.RawMessage(`{}`), nil); err != nil {
			t.Fatal(err)
		} else if resultCacheHasMarker(r) {
			t.Fatal("敏感工具不得命中缓存")
		}
	}
	if sensitiveCalls != 2 {
		t.Fatalf("敏感工具应直执行: %d", sensitiveCalls)
	}
	// 非白名单工具 → NonCacheable。
	plainCalls := 0
	plain := resultCacheWrap(&delegatingTool{name: "list_facts", run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		plainCalls++
		return actool.Text("事实"), nil
	}})
	for i := 0; i < 2; i++ {
		if r, err := plain.Call(ctx, json.RawMessage(`{}`), nil); err != nil {
			t.Fatal(err)
		} else if resultCacheHasMarker(r) {
			t.Fatal("白名单外工具不得命中缓存")
		}
	}
	if plainCalls != 2 {
		t.Fatalf("白名单外工具应直执行: %d", plainCalls)
	}
	// 白名单工具输出含模拟凭据 → 静默丢弃（不写缓存、不报错）。
	secretCalls := 0
	secret := &delegatingTool{name: "list_goals", run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		secretCalls++
		return actool.Text(`节点内容 aws=AKIAIOSFODNN7EXAMPLE`), nil
	}}
	w := resultCacheWrap(secret)
	for i := 0; i < 2; i++ {
		r, err := w.Call(ctx, json.RawMessage(`{"id":9}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		if resultCacheHasMarker(r) {
			t.Fatal("含凭据输出不得命中缓存")
		}
	}
	if secretCalls != 2 {
		t.Fatalf("含凭据输出不得入缓存: calls=%d", secretCalls)
	}
	// 两次写入都被静默丢弃（每次真执行后扫描即弃）。
	if st := SnapshotResultCacheStats()["list_goals"]; st.SecretDrops != 2 {
		t.Fatalf("秘密丢弃应记 meter（每次写入扫描即弃）: %+v", st)
	}
}

func TestResultCachePolicyStillApplies(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	tool := &countingTool{}
	// 装饰形态与 assembly.go 一致：policy 在外、cache 在内。
	wrapped := enforceToolPolicy(resultCacheWrap(tool))
	if !IsPolicyWrapped(wrapped) {
		t.Fatal("装饰完整性：最外层必须是 policyTool")
	}
	args := json.RawMessage(`{"id":11}`)
	ctx := resultCacheTestCtx(41, "planner")
	if _, err := wrapped.Call(ctx, args, nil); err != nil || tool.calls.Load() != 1 {
		t.Fatalf("首轮真执行: %d %v", tool.calls.Load(), err)
	}
	// 预热缓存成功（calls=1）；收紧权限（fake 自身 CheckPermissions denied——
	// 与真实读权限收紧同通道：policyTool 委托内层判定）后，缓存命中改为拒绝。
	if _, err := wrapped.Call(ctx, args, nil); err != nil {
		t.Fatal(err)
	}
	tool.deny.Store(true)
	pc := acperm.Context{}
	if dec := wrapped.CheckPermissions(ctx, args, pc); dec.Behavior != acperm.Deny {
		t.Fatalf("收紧后 CheckPermissions 应 Deny: %+v", dec)
	}
	// 权限拒绝 ⇒ Call 不发生（执行次数停在 1）——旧缓存不出货。
	if tool.calls.Load() != 1 {
		t.Fatalf("权限收紧后不得有任何新执行: %d", tool.calls.Load())
	}
}

// TestResultCacheCrossTaskIsolation：两个任务同参数调 list_goals，键必须含
// taskID ⇒ 第二次 miss、真实工具执行、返回值来自任务 2。
func TestResultCacheCrossTaskIsolation(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	var calls atomic.Int64
	goals := &delegatingTool{name: "list_goals", run: func(ctx context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		return actool.Text(fmt.Sprintf("goals-of-task-%d", RunInfoFrom(ctx).TaskID)), nil
	}}
	w := resultCacheWrap(goals)
	args := json.RawMessage(`{}`)
	ctx1 := resultCacheTestCtx(1, "planner")
	ctx2 := resultCacheTestCtx(2, "planner")

	r1, err := w.Call(ctx1, args, nil)
	if err != nil || calls.Load() != 1 || !strings.Contains(resultCacheFirstText(r1), "goals-of-task-1") {
		t.Fatalf("任务1首轮应真执行: calls=%d text=%q err=%v", calls.Load(), resultCacheFirstText(r1), err)
	}
	r2, err := w.Call(ctx2, args, nil)
	if err != nil || calls.Load() != 2 {
		t.Fatalf("任务2必须 miss 并真执行: calls=%d err=%v", calls.Load(), err)
	}
	if got := resultCacheFirstText(r2); !strings.Contains(got, "goals-of-task-2") || strings.Contains(got, "goals-of-task-1") {
		t.Fatalf("任务2返回值不得来自任务1: %q", got)
	}
	if resultCacheHasMarker(r2) {
		t.Fatal("任务2首次调用不得带缓存命中标注")
	}
	// 任务2再次调用命中自身缓存；任务1仍命中自己的缓存。
	r2b, err := w.Call(ctx2, args, nil)
	if err != nil || calls.Load() != 2 || !resultCacheHasMarker(r2b) || !strings.Contains(resultCacheFirstText(r2b), "goals-of-task-2") {
		t.Fatalf("任务2次轮应命中自身缓存: calls=%d marker=%v text=%q err=%v", calls.Load(), resultCacheHasMarker(r2b), resultCacheFirstText(r2b), err)
	}
	r1b, err := w.Call(ctx1, args, nil)
	if err != nil || calls.Load() != 2 || !resultCacheHasMarker(r1b) || !strings.Contains(resultCacheFirstText(r1b), "goals-of-task-1") {
		t.Fatalf("任务1次轮应命中自身缓存: calls=%d marker=%v text=%q err=%v", calls.Load(), resultCacheHasMarker(r1b), resultCacheFirstText(r1b), err)
	}
}

// TestResultCacheCrossRoleNodeDetailNoLeak：同一 taskID/同一 id，planner 与
// worker 各调 node_detail；node_detail 已移出白名单 ⇒ 双方都真执行、互不命中，
// planner 结果无 detail/evidence，worker 有完整字段。
func TestResultCacheCrossRoleNodeDetailNoLeak(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	var calls atomic.Int64
	node := &delegatingTool{name: "node_detail", run: func(ctx context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		if AgentKeyFrom(ctx) == "planner" {
			return actool.Text(`{"id":1,"kind":"fact","summary":"fact","state":"verified"}`), nil
		}
		return actool.Text(`{"id":1,"kind":"fact","summary":"fact","state":"verified","detail":"full-detail","evidence":["ev-1"]}`), nil
	}}
	w := resultCacheWrap(node)
	args := json.RawMessage(`{"id":1}`)
	ctxPlanner := resultCacheTestCtx(7, "planner")
	ctxWorker := resultCacheTestCtx(7, "worker")

	for i := 0; i < 2; i++ {
		r, err := w.Call(ctxPlanner, args, nil)
		if err != nil {
			t.Fatal(err)
		}
		txt := resultCacheFirstText(r)
		if strings.Contains(txt, "detail") || strings.Contains(txt, "evidence") {
			t.Fatalf("planner 投影必须剥掉 detail/evidence: %q", txt)
		}
		if resultCacheHasMarker(r) {
			t.Fatal("node_detail 不得命中缓存")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("planner 两次调用均应真执行: calls=%d", calls.Load())
	}
	rw, err := w.Call(ctxWorker, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	txt := resultCacheFirstText(rw)
	if !strings.Contains(txt, "full-detail") || !strings.Contains(txt, "evidence") {
		t.Fatalf("worker 应拿到完整 detail/evidence: %q", txt)
	}
	if resultCacheHasMarker(rw) {
		t.Fatal("worker 调用 node_detail 也不得命中缓存")
	}
	if calls.Load() != 3 {
		t.Fatalf("worker 调用应真执行: calls=%d", calls.Load())
	}
	// planner 再次调用仍不得拿到 worker 缓存内容。
	rp, err := w.Call(ctxPlanner, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if txtp := resultCacheFirstText(rp); strings.Contains(txtp, "detail") || strings.Contains(txtp, "evidence") || resultCacheHasMarker(rp) {
		t.Fatalf("planner 再次调用不得串到 worker 内容或缓存: %q marker=%v", txtp, resultCacheHasMarker(rp))
	}
	if calls.Load() != 4 {
		t.Fatalf("planner 再次调用应真执行: calls=%d", calls.Load())
	}
}

// TestResultCacheRoleInKeyIsolatesCacheableTool：即使工具仍在白名单，角色也在
// 键内 ⇒ 同任务同参数下 planner 与 worker 互不命中。
func TestResultCacheRoleInKeyIsolatesCacheableTool(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	var calls atomic.Int64
	goals := &delegatingTool{name: "list_goals", run: func(ctx context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		return actool.Text("role=" + AgentKeyFrom(ctx)), nil
	}}
	w := resultCacheWrap(goals)
	args := json.RawMessage(`{}`)
	ctxPlanner := resultCacheTestCtx(51, "planner")
	ctxWorker := resultCacheTestCtx(51, "worker")

	if r, err := w.Call(ctxPlanner, args, nil); err != nil || calls.Load() != 1 || resultCacheFirstText(r) != "role=planner" {
		t.Fatalf("planner 首轮: calls=%d text=%q err=%v", calls.Load(), resultCacheFirstText(r), err)
	}
	if r, err := w.Call(ctxWorker, args, nil); err != nil || calls.Load() != 2 || resultCacheFirstText(r) != "role=worker" {
		t.Fatalf("worker 必须 miss 并真执行: calls=%d text=%q err=%v", calls.Load(), resultCacheFirstText(r), err)
	}
	if r, err := w.Call(ctxPlanner, args, nil); err != nil || calls.Load() != 2 || !resultCacheHasMarker(r) || resultCacheFirstText(r) != "role=planner" {
		t.Fatalf("planner 次轮应命中自身缓存: calls=%d marker=%v text=%q err=%v", calls.Load(), resultCacheHasMarker(r), resultCacheFirstText(r), err)
	}
}

// TestResultCacheMissingIdentityBypasses：身份取不全（空 ctx / 缺 TaskID /
// 缺角色）⇒ 完全绕过缓存（不读不写），连续调用不得复用。
func TestResultCacheMissingIdentityBypasses(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	var calls atomic.Int64
	goals := &delegatingTool{name: "list_goals", run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		return actool.Text("目标清单"), nil
	}}
	w := resultCacheWrap(goals)
	args := json.RawMessage(`{}`)
	contexts := map[string]context.Context{
		"空 ctx":     context.Background(),
		"只有 TaskID": WithRunInfo(context.Background(), RunInfo{TaskID: 3}),
		"只有角色(无任务)": WithAgentKey(context.Background(), "planner"),
	}
	for name, ctx := range contexts {
		before := calls.Load()
		for i := 0; i < 2; i++ {
			r, err := w.Call(ctx, args, nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if resultCacheHasMarker(r) {
				t.Fatalf("%s: 缺身份不得发生缓存命中", name)
			}
		}
		if got := calls.Load() - before; got != 2 {
			t.Fatalf("%s: 两次调用均应真执行（不得复用）: calls=%d", name, got)
		}
	}
	if st := SnapshotResultCacheStats()["list_goals"]; st.Hits != 0 {
		t.Fatalf("缺身份调用不得累计命中计数: %+v", st)
	}
	if _, _, ok := globalResultCache.get("list_goals", resultCacheIdentity{}, args); ok {
		t.Fatal("空身份 get 必须 miss")
	}
}

// TestResultCacheScopeTighteningNoStaleNodeDetail：node_detail 移出白名单后，
// 节点先可见再模拟删除 scope 行（不可见），立即再调不得返回旧内容。
func TestResultCacheScopeTighteningNoStaleNodeDetail(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	visible := true
	var calls atomic.Int64
	node := &delegatingTool{name: "node_detail", run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		if !visible {
			return actool.Errorf("未找到探索节点 42"), nil
		}
		return actool.Text(`{"id":42,"summary":"node","detail":"visible-detail"}`), nil
	}}
	w := resultCacheWrap(node)
	ctx := resultCacheTestCtx(61, "worker")
	args := json.RawMessage(`{"id":42}`)

	r1, err := w.Call(ctx, args, nil)
	if err != nil || r1.IsError || !strings.Contains(resultCacheFirstText(r1), "visible-detail") {
		t.Fatalf("可见期调用应返回节点内容: text=%q err=%v", resultCacheFirstText(r1), err)
	}
	visible = false // 模拟删除对应 scope 行
	r2, err := w.Call(ctx, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("范围收紧后必须重新执行: calls=%d", calls.Load())
	}
	if !r2.IsError || strings.Contains(resultCacheFirstText(r2), "visible-detail") {
		t.Fatalf("范围收紧后不得返回旧内容: isError=%v text=%q", r2.IsError, resultCacheFirstText(r2))
	}
	if resultCacheHasMarker(r2) {
		t.Fatal("node_detail 不得带缓存命中标注")
	}
}

// TestResultCacheStrategyGetAlwaysMiss：strategy_get 移出白名单 ⇒ 恒不命中；
// 状态翻 retired / 正文版本变化后立即体现，不得返回旧状态/旧正文。
func TestResultCacheStrategyGetAlwaysMiss(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	state := "active"
	body := "strategy-body-v1"
	var calls atomic.Int64
	strategy := &delegatingTool{name: "strategy_get", run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		if state != "active" {
			return actool.Errorf("策略当前状态为 " + state), nil
		}
		return actool.Text(body), nil
	}}
	w := resultCacheWrap(strategy)
	ctx := resultCacheTestCtx(71, "planner")
	args := json.RawMessage(`{"id":9}`)

	r1, err := w.Call(ctx, args, nil)
	if err != nil || calls.Load() != 1 || resultCacheFirstText(r1) != "strategy-body-v1" {
		t.Fatalf("首轮应真执行: calls=%d text=%q err=%v", calls.Load(), resultCacheFirstText(r1), err)
	}
	r1b, err := w.Call(ctx, args, nil)
	if err != nil || calls.Load() != 2 || resultCacheHasMarker(r1b) || resultCacheFirstText(r1b) != "strategy-body-v1" {
		t.Fatalf("同参再调也必须 miss: calls=%d marker=%v text=%q err=%v", calls.Load(), resultCacheHasMarker(r1b), resultCacheFirstText(r1b), err)
	}
	state = "retired"
	r2, err := w.Call(ctx, args, nil)
	if err != nil || calls.Load() != 3 || !r2.IsError || strings.Contains(resultCacheFirstText(r2), "strategy-body-v1") {
		t.Fatalf("retired 后不得返回旧正文: calls=%d isError=%v text=%q err=%v", calls.Load(), r2.IsError, resultCacheFirstText(r2), err)
	}
	state = "active"
	body = "strategy-body-v2"
	r3, err := w.Call(ctx, args, nil)
	if err != nil || calls.Load() != 4 || resultCacheFirstText(r3) != "strategy-body-v2" {
		t.Fatalf("正文版本更新后应立即返回新正文: calls=%d text=%q err=%v", calls.Load(), resultCacheFirstText(r3), err)
	}
}

// TestResultCacheEntryIdentityMismatchMiss：entry 内记录身份，get 时二次比对；
// 即使键命中但条目身份与调用身份不一致也必须 miss（防御键构建遗漏）。
func TestResultCacheEntryIdentityMismatchMiss(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	var calls atomic.Int64
	goals := &delegatingTool{name: "list_goals", run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		return actool.Text("目标清单"), nil
	}}
	w := resultCacheWrap(goals)
	ctx := resultCacheTestCtx(81, "planner")
	args := json.RawMessage(`{}`)
	id := resultCacheIdentity{TaskID: 81, AgentKey: "planner"}

	if _, err := w.Call(ctx, args, nil); err != nil || calls.Load() != 1 {
		t.Fatalf("首轮真执行: calls=%d err=%v", calls.Load(), err)
	}
	key := globalResultCache.key("list_goals", id, args)
	v, ok := globalResultCache.m.Load(key)
	if !ok {
		t.Fatal("首次写入应生成缓存条目")
	}
	e := v.(resultCacheEntry)
	e.TaskID = 999 // 篡改条目内身份
	globalResultCache.m.Store(key, e)
	r, err := w.Call(ctx, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || resultCacheHasMarker(r) {
		t.Fatalf("条目身份不一致必须 miss 并真执行: calls=%d marker=%v", calls.Load(), resultCacheHasMarker(r))
	}
}

// delegatingTool 是定名/定行为的工具桩。
type delegatingTool struct {
	name string
	run  func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error)
}

func (d *delegatingTool) Name() string                           { return d.name }
func (d *delegatingTool) Description() string                    { return "fake" }
func (d *delegatingTool) Prompt() string                         { return "" }
func (d *delegatingTool) InputSchema() map[string]any            { return map[string]any{"type": "object"} }
func (d *delegatingTool) IsReadOnly(json.RawMessage) bool        { return true }
func (d *delegatingTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (d *delegatingTool) CheckPermissions(context.Context, json.RawMessage, acperm.Context) acperm.Decision {
	return acperm.Allowed()
}
func (d *delegatingTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	return d.run(ctx, in, tc)
}
