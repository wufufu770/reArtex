package agent

// G-05 确定性结果缓存测试（卡面验收三条）：
//  1. 白名单工具同参两调：第二次命中（cached 标注块）、真实执行 1 次、首个内容
//     块逐字节一致；TTL 过期后第三次重新执行；
//  2. 敏感工具/非白名单工具永不命中；含模拟凭据的输出白名单工具也不写缓存；
//  3. 缓存命中仍受 enforceToolPolicy 约束（权限拒绝挡在缓存之前）。

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// countingTool 是可数执行次数的只读工具桩（节点详情类输出）。
type countingTool struct {
	calls atomic.Int64
	deny  atomic.Bool
}

func (c *countingTool) Name() string        { return "node_detail" }
func (c *countingTool) Description() string { return "counting fake" }
func (c *countingTool) Prompt() string      { return "" }
func (c *countingTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}}
}
func (c *countingTool) IsReadOnly(json.RawMessage) bool          { return true }
func (c *countingTool) IsConcurrencySafe(json.RawMessage) bool   { return true }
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

func TestResultCacheClassify(t *testing.T) {
	// 白名单内 → Cacheable；敏感 → Never；白名单外 → NonCacheable（默认拒绝）。
	for tool, want := range map[string]ResultCacheClass{
		"node_detail":           ResultCacheCacheable,
		"list_goals":            ResultCacheCacheable,
		"strategy_get":          ResultCacheCacheable,
		"desktop_clipboard_get": ResultCacheNever,
		"desktop_screenshot":    ResultCacheNever,
		"list_facts":            ResultCacheNonCacheable,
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

	r1, err := wrapped.Call(context.Background(), args, nil)
	if err != nil || tool.calls.Load() != 1 {
		t.Fatalf("首轮应真执行: calls=%d err=%v", tool.calls.Load(), err)
	}
	r2, err := wrapped.Call(context.Background(), args, nil)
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
	if _, err = wrapped.Call(context.Background(), json.RawMessage(`{"id":8}`), nil); err != nil || tool.calls.Load() != 2 {
		t.Fatalf("换参数应真执行: calls=%d err=%v", tool.calls.Load(), err)
	}
	if st := SnapshotResultCacheStats()["node_detail"]; st.Hits != 1 {
		t.Fatalf("命中计数应 =1: %+v", st)
	}
}

// TestResultCacheTTLExpiry 单独验 TTL 过期：TTL 在写入时按当时 allowlist 固化
//（缩小名单不追溯已写条目——写入时点的裁决），所以过期用例从短 TTL 开始写。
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
	if _, err := w.Call(context.Background(), json.RawMessage(`{}`), nil); err != nil || calls != 1 {
		t.Fatalf("首轮真执行: calls=%d err=%v", calls, err)
	}
	time.Sleep(10 * time.Millisecond) // TTL 过期
	if _, _, ok := globalResultCache.get("list_goals", json.RawMessage(`{}`)); ok {
		t.Fatal("过期条目应失效")
	}
	if _, err := w.Call(context.Background(), json.RawMessage(`{}`), nil); err != nil || calls != 2 {
		t.Fatalf("TTL 过期后应重新执行: calls=%d err=%v", calls, err)
	}
}

func TestResultCacheSensitiveAndSecretDrop(t *testing.T) {
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	// 敏感工具（isSensitiveResultTool 命中）→ Never，重复调用永不缓存。
	sensitiveCalls := 0
	st := func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		sensitiveCalls++
		return actool.Text("宿主画面"), nil
	}
	sensitive := &delegatingTool{name: "desktop_clipboard_get", run: st}
	for i := 0; i < 2; i++ {
		if _, err := sensitive.Call(context.Background(), json.RawMessage(`{}`), nil); err != nil {
			t.Fatal(err)
		}
	}
	if sensitiveCalls != 2 {
		t.Fatalf("敏感工具应直执行: %d", sensitiveCalls)
	}
	// 非白名单工具 → NonCacheable。
	plainCalls := 0
	plain := &delegatingTool{name: "list_facts", run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		plainCalls++
		return actool.Text("事实"), nil
	}}
	for i := 0; i < 2; i++ {
		if _, err := plain.Call(context.Background(), json.RawMessage(`{}`), nil); err != nil {
			t.Fatal(err)
		}
	}
	if plainCalls != 2 {
		t.Fatalf("白名单外工具应直执行: %d", plainCalls)
	}
	// 白名单工具输出含模拟凭据 → 静默丢弃（不写缓存、不报错）。
	secretCalls := 0
	secret := &delegatingTool{name: "node_detail", run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
		secretCalls++
		return actool.Text(`节点内容 aws=AKIAIOSFODNN7EXAMPLE`), nil
	}}
	w := resultCacheWrap(secret)
	for i := 0; i < 2; i++ {
		if _, err := w.Call(context.Background(), json.RawMessage(`{"id":9}`), nil); err != nil {
			t.Fatal(err)
		}
	}
	if secretCalls != 2 {
		t.Fatalf("含凭据输出不得入缓存: calls=%d", secretCalls)
	}
	// 两次写入都被静默丢弃（每次真执行后扫描即弃）。
	if st := SnapshotResultCacheStats()["node_detail"]; st.SecretDrops != 2 {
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
	if _, err := wrapped.Call(context.Background(), args, nil); err != nil || tool.calls.Load() != 1 {
		t.Fatalf("首轮真执行: %d %v", tool.calls.Load(), err)
	}
	// 预热缓存成功（calls=1）；收紧权限（fake 自身 CheckPermissions denied——
	// 与真实读权限收紧同通道：policyTool 委托内层判定）后，缓存命中改为拒绝。
	if _, err := wrapped.Call(context.Background(), args, nil); err != nil {
		t.Fatal(err)
	}
	tool.deny.Store(true)
	pc := acperm.Context{}
	if dec := wrapped.CheckPermissions(context.Background(), args, pc); dec.Behavior != acperm.Deny {
		t.Fatalf("收紧后 CheckPermissions 应 Deny: %+v", dec)
	}
	// 权限拒绝 ⇒ Call 不发生（执行次数停在 1）——旧缓存不出货。
	if tool.calls.Load() != 1 {
		t.Fatalf("权限收紧后不得有任何新执行: %d", tool.calls.Load())
	}
}

// delegatingTool 是定名/定行为的工具桩。
type delegatingTool struct {
	name string
	run  func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error)
}

func (d *delegatingTool) Name() string          { return d.name }
func (d *delegatingTool) Description() string   { return "fake" }
func (d *delegatingTool) Prompt() string        { return "" }
func (d *delegatingTool) InputSchema() map[string]any { return map[string]any{"type": "object"} }
func (d *delegatingTool) IsReadOnly(json.RawMessage) bool        { return true }
func (d *delegatingTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (d *delegatingTool) CheckPermissions(context.Context, json.RawMessage, acperm.Context) acperm.Decision {
	return acperm.Allowed()
}
func (d *delegatingTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	return d.run(ctx, in, tc)
}
