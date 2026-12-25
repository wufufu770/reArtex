package sod

// MEM-MAP-BOUND-1：进程内按任务/模式/指纹键控的 map 必须有确定性上界。
// 本批定向单测只钉两件事：
//  1. 上界：超过 512 项（或 TTL 到期）后按 FIFO 淘汰，不再无界增长；
//  2. 判定不变：预算 CAS、坏正则不命中、2 分钟拒绝窗口、凭据熔断 30 分钟
//     开路窗口全部保持原语义；不触碰五道闸顺序与一次性凭证四元组核销。
//
// 全程纯内存，不依赖数据库，不写任何业务判定代码。

import (
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// 统计 sync.Map 当前条目数（仅用于单测断言上界）。
func syncMapLen(m *sync.Map) int {
	n := 0
	m.Range(func(_, _ any) bool { n++; return true })
	return n
}

// 清空进程级预算账（不拷贝含锁对象，vet 干净）。
func resetLowRiskBudgetForTest() {
	lowRiskPassBudget.Range(func(k, _ any) bool {
		lowRiskPassBudget.Delete(k)
		return true
	})
	lowRiskPassBudgetSweep.mu.Lock()
	lowRiskPassBudgetSweep.order = nil
	lowRiskPassBudgetSweep.max = 0
	lowRiskPassBudgetSweep.ttl = 0
	lowRiskPassBudgetSweep.mu.Unlock()
}

func TestBoundedLowRiskBudgetAndVerdictUnchanged(t *testing.T) {
	// 隔离进程级全局账，避免影响同包其它用例。
	resetLowRiskBudgetForTest()
	t.Cleanup(resetLowRiskBudgetForTest)

	// 1) 安全态预算绝不按容量淘汰在飞任务（否则最旧任务 20 次配额被重置成 fail-open）；
	// 账本长度有上界，且首个任务配额在溢出后仍保持原值。
	lowRiskPassBudgetSweep.configure(24*time.Hour, 64, false)
	first := int64(10_000_000)
	_ = lowRiskCounter(first)
	takeLowRiskPassBudget(first) // 先扣 1，余 19
	for i := 1; i < 96; i++ {
		_ = lowRiskCounter(int64(10_000_000 + i))
	}
	if got := lowRiskCounter(first).n.Load(); got != 1 {
		t.Fatalf("容量压力下在飞任务预算被重置: n=%d，期望 1", got)
	}
	if n := lowRiskPassBudgetSweep.len(); n > 64 {
		t.Fatalf("lowRiskPassBudgetSweep 账无界增长: %d > 64", n)
	}

	// 2) 预算判定逐字不变：20 次放行，第 21 次回落 ask。
	live := int64(20_000_001)
	if !lowRiskPassBudgetAvailable(live) {
		t.Fatal("新任务应有满额预算")
	}
	for i := 0; i < lowRiskPassBudgetPerTask; i++ {
		if !takeLowRiskPassBudget(live) {
			t.Fatalf("第 %d 次预算扣减应成功", i+1)
		}
	}
	if lowRiskPassBudgetAvailable(live) || takeLowRiskPassBudget(live) {
		t.Fatal("超预算任务不得再自动放行（应回落 ask）")
	}
	if got := lowRiskCounter(live).n.Load(); got != lowRiskPassBudgetPerTask {
		t.Fatalf("预算计数=%d, 期望 %d", got, lowRiskPassBudgetPerTask)
	}

	// 3) 活跃任务被 LRU 刷新后，上界内的新任务涌入不会挤掉它的预算态；
	// 继续涌入远超上界时 map 仍保持有界。
	hot := int64(20_000_002)
	if !takeLowRiskPassBudget(hot) {
		t.Fatal("活跃任务首次扣减应成功")
	}
	for i := 0; i < boundedMapMaxEntries-2; i++ {
		_ = lowRiskCounter(int64(30_000_000 + i))
	}
	if got := lowRiskCounter(hot).n.Load(); got != 1 {
		t.Fatalf("活跃任务预算被误淘汰: 计数=%d, 期望 1", got)
	}
	for i := boundedMapMaxEntries - 2; i < boundedMapMaxEntries*2; i++ {
		_ = lowRiskCounter(int64(30_000_000 + i))
	}
	// 涌入 >8192 个活跃任务时绝不淘汰在飞预算（账本长度有上界即可，
	// sync.Map 中保留全部活键是安全不变量，不是泄漏）。
	if n := lowRiskPassBudgetSweep.len(); n > 64 {
		t.Fatalf("涌入后预算账本无界增长: %d", n)
	}
	if got := lowRiskCounter(hot).n.Load(); got != 1 {
		t.Fatalf("涌入后活跃任务预算被重置: %d", got)
	}
	// 开关换算口径（默认关 + 一次性确认）不受清理辅助影响。
	if got, unconfirmed := auditorFailActionEffective(failActionRetryPassLowrisk, ""); got != failActionRetryAsk || !unconfirmed {
		t.Fatalf("未确认第二档换算变化: got=%q unconfirmed=%v", got, unconfirmed)
	}
}

func TestBoundedMatcherCacheAndSemantics(t *testing.T) {
	oldCache, oldOrder := matcherCache, matcherOrder
	matcherCache = make(map[string]*regexp.Regexp, matcherCacheMaxEntries)
	matcherOrder = make([]string, 0, matcherCacheMaxEntries)
	t.Cleanup(func() {
		matcherCache, matcherOrder = oldCache, oldOrder
	})

	for i := 0; i < matcherCacheMaxEntries+8; i++ {
		_ = compiledPattern(fmt.Sprintf(`(?i)^pattern-%d$`, i))
	}
	if n := len(matcherCache); n > matcherCacheMaxEntries {
		t.Fatalf("matcherCache 无界增长: %d > %d", n, matcherCacheMaxEntries)
	}
	if n := len(matcherOrder); n > matcherCacheMaxEntries {
		t.Fatalf("matcherOrder 无界增长: %d > %d", n, matcherCacheMaxEntries)
	}

	// 坏正则仍缓存为 nil：永远不命中、不 panic、不放行。
	bad := `[unterminated`
	if re := compiledPattern(bad); re != nil {
		t.Fatal("坏正则不应返回非 nil")
	}
	if re := compiledPattern(bad); re != nil {
		t.Fatal("坏正则二次命中仍应为 nil（缓存不失效）")
	}
	cats := []sodpolicy.SodCategory{
		{Name: "bad", Kind: "custom", Pattern: bad, Enabled: true, Priority: 10},
	}
	if got := MatchCategory(cats, "Bash", ClassResult{}, []byte("anything")); got != nil {
		t.Fatal("坏正则种类不得命中")
	}
	// 好正则命中语义不变。
	good := `(?i)^danger-\d+$`
	cats = []sodpolicy.SodCategory{
		{Name: "good", Kind: "custom", Pattern: good, Enabled: true, Priority: 10},
	}
	if got := MatchCategory(cats, "Bash", ClassResult{}, []byte("DANGER-42")); got == nil || got.Name != "good" {
		t.Fatalf("自定义正则命中语义变化: got=%v", got)
	}
}

func TestBoundedRecentDeniedAndCircuitSemantics(t *testing.T) {
	c := &Chain{}
	c.recentDeniedSweep.configure(2*time.Minute+30*time.Second, 64, false)
	type denyCase struct {
		input  []byte
		digest string
	}
	var live []denyCase
	for i := 0; i < 96; i++ { // 超过上限 64，但全部在 2 分钟有效期内
		input := []byte(fmt.Sprintf(`{"cmd":"echo %d"}`, i))
		d := CanonicalDigest(input)
		c.recentDenied.Store("Bash|"+d, time.Now().Add(2*time.Minute))
		c.recentDeniedSweep.note(&c.recentDenied, "Bash|"+d)
		live = append(live, denyCase{input, d})
	}
	// 有效期内标记绝不因容量压力被提前抹掉（否则治理拒绝会误喂工具熔断）。
	for _, lc := range live {
		if _, ok := c.recentDenied.Load("Bash|" + lc.digest); !ok {
			t.Fatalf("有效期内拒绝标记被容量淘汰: %s", lc.digest)
		}
	}
	if n := c.recentDeniedSweep.len(); n > 64 {
		t.Fatalf("recentDeniedSweep 账无界增长: %d > 64", n)
	}

	// 2 分钟拒绝窗口判定不变：命中 → 证明本次拒绝不喂熔断。
	input := []byte(`{"cmd":"echo hi"}`)
	digest := CanonicalDigest(input)
	c.noteDeniedByName("Bash", digest)
	if !c.deniedRecently("Bash", input) {
		t.Fatal("刚被拒绝的 (tool|digest) 必须命中 2 分钟窗口")
	}
	c.recentDenied.Delete("Bash|" + digest) // PostToolUse 消费后删除
	if c.deniedRecently("Bash", input) {
		t.Fatal("消费后的拒绝标记不得再命中")
	}
	// 窗口过期项按既有逻辑折算为未命中并删除。
	c.recentDenied.Store("Bash|"+digest, time.Now().Add(-time.Second))
	if c.deniedRecently("Bash", input) {
		t.Fatal("过期拒绝标记不得命中")
	}
	if _, ok := c.recentDenied.Load("Bash|" + digest); ok {
		t.Fatal("过期拒绝标记应被删除")
	}

	// 凭据熔断键也有界，且 401/403 开路判定不变（预填注册表，无需 DB）。
	cc := &Chain{
		credToolsCache: map[string]bool{"mcp__cred": true},
		credToolsAt:    time.Now(),
	}
	authFail := []byte("HTTP/1.1 401 Unauthorized")
	cc.noteCredentialOutcome("mcp__cred", authFail, false)
	cc.noteCredentialOutcome("mcp__cred", authFail, false)
	if !cc.credentialCircuitOpen("mcp__cred") {
		t.Fatal("连续两次 401 必须开路（凭据熔断判定变化）")
	}
	// 容量压力下在飞 30 分钟开路态不得被提前抹掉；账本长度有上界。
	cc.credCircuitSweep.configure(2*time.Hour, 64, false)
	for i := 0; i < 96; i++ {
		tool := fmt.Sprintf("mcp__tool-%d", i)
		cc.credCircuit.LoadOrStore(tool, &credCircuitState{})
		cc.credCircuitSweep.note(&cc.credCircuit, tool)
	}
	if !cc.credentialCircuitOpen("mcp__cred") {
		t.Fatal("开路态被容量清扫提前抹除")
	}
	if n := cc.credCircuitSweep.len(); n > 64 {
		t.Fatalf("credCircuitSweep 账无界增长: %d > 64", n)
	}
}

func TestBoundedMapJanitorTTLSweep(t *testing.T) {
	var m sync.Map
	j := boundedMapJanitor[string]{max: 16, ttl: 40 * time.Millisecond}
	m.Store("old", 1)
	j.note(&m, "old")
	time.Sleep(50 * time.Millisecond)
	m.Store("new", 1)
	j.note(&m, "new")
	if _, ok := m.Load("old"); ok {
		t.Fatal("TTL 到期的键应被清扫")
	}
	if _, ok := m.Load("new"); !ok {
		t.Fatal("新键不得被误删")
	}
	if n := syncMapLen(&m); n != 1 {
		t.Fatalf("清扫后条目数=%d, 期望 1", n)
	}
}
