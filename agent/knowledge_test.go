package agent

// G-04 agent 侧缓存前置测试：查—存—失效三件事 + 敏感复核（不入缓存/不出缓存）。
// 检索层用计数 thunk（卡面验收 #1「检索层未被调用」的直接证据）。

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func openKnowledgePG(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no test database configured (%v)", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestCachedKnowledgeRetrieveHitMiss(t *testing.T) {
	pg := openKnowledgePG(t)
	uniq := fmt.Sprintf("缓存夹具 %d", time.Now().UnixNano())
	calls := 0
	retrieve := func() (string, error) {
		calls++
		return fmt.Sprintf("结果-%d", calls), nil
	}
	key := db.KnowledgeCacheKey(db.KnowledgeScopeStrategy, uniq, 5, nil)
	t.Cleanup(func() { pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, key) })

	// 第一轮：miss → 真检索（calls=1）→ 入缓存。
	out1, hit, err := cachedKnowledgeRetrieve(pg, db.KnowledgeScopeStrategy, uniq, 5, nil, retrieve)
	if err != nil || hit || calls != 1 {
		t.Fatalf("首轮应 miss+检索一次: out=%q hit=%v calls=%d err=%v", out1, hit, calls, err)
	}
	// 第二轮：命中 → 检索层未被调用、结果逐字节一致。
	out2, hit, err := cachedKnowledgeRetrieve(pg, db.KnowledgeScopeStrategy, uniq, 5, nil, retrieve)
	if err != nil || !hit || calls != 1 {
		t.Fatalf("次轮应命中且不检索: hit=%v calls=%d err=%v", hit, calls, err)
	}
	if out1 != out2 {
		t.Fatalf("命中结果应逐字节一致: %q vs %q", out1, out2)
	}
	// 写失效（知识写入方口径）→ 再 miss。
	if err := pg.KnowledgeCacheInvalidateScope(db.KnowledgeScopeStrategy); err != nil {
		t.Fatal(err)
	}
	if _, hit, _ = cachedKnowledgeRetrieve(pg, db.KnowledgeScopeStrategy, uniq, 5, nil, retrieve); hit || calls != 2 {
		t.Fatalf("失效后应重新检索: hit=%v calls=%d", hit, calls)
	}
}

func TestCachedKnowledgeRetrieveSensitiveNeverCached(t *testing.T) {
	pg := openKnowledgePG(t)
	uniq := fmt.Sprintf("敏感夹具 %d", time.Now().UnixNano())
	calls := 0
	sensitive := "查询结果 [敏感输出已元信息化] tool=desktop_clipboard_get bytes=10 captured_at=…"
	retrieve := func() (string, error) {
		calls++
		return sensitive, nil
	}
	key := db.KnowledgeCacheKey(db.KnowledgeScopeMemory, uniq, 0, nil)
	t.Cleanup(func() { pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, key) })

	// 敏感结果：不写缓存 → 第二轮仍真检索（calls=2）。
	out, hit, err := cachedKnowledgeRetrieve(pg, db.KnowledgeScopeMemory, uniq, 0, nil, retrieve)
	if err != nil || hit || calls != 1 || out != sensitive {
		t.Fatalf("首轮敏感直返: out=%q hit=%v calls=%d err=%v", out, hit, calls, err)
	}
	if _, hit, _ = cachedKnowledgeRetrieve(pg, db.KnowledgeScopeMemory, uniq, 0, nil, retrieve); hit || calls != 2 {
		t.Fatalf("敏感结果不得入缓存（次轮应真检索）: hit=%v calls=%d", hit, calls)
	}
	// 出缓存防线：手工塞一条敏感标记的缓存 → 命中被弃、键被删、按 miss 重检索。
	marked := db.KnowledgeCacheKey(db.KnowledgeScopeMemory, uniq+"-marked", 0, nil)
	t.Cleanup(func() { pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, marked) })
	if err := pg.KnowledgeCachePut(marked, db.KnowledgeScopeMemory, []byte(`"`+strings.ReplaceAll(sensitive, `"`, `\"`)+`"`), time.Minute); err != nil {
		t.Fatal(err)
	}
	calls = 0
	out2, hit, err := cachedKnowledgeRetrieve(pg, db.KnowledgeScopeMemory, uniq+"-marked", 0, nil, retrieve)
	if err != nil || hit || calls != 1 || !strings.Contains(out2, "敏感输出") {
		t.Fatalf("缓存中的敏感行应被弃用: out=%q hit=%v calls=%d err=%v", out2, hit, calls, err)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM knowledge_cache WHERE cache_key=$1`, marked).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("命中敏感的键应被物理删除")
	}

	// 钩子路径：KnowledgeSearchScreen 命中 → 不入缓存。
	prev := KnowledgeSearchScreen
	KnowledgeSearchScreen = func(scope, result string) bool { return strings.Contains(result, "机密") }
	t.Cleanup(func() { KnowledgeSearchScreen = prev })
	uniqHook := uniq + "-hook"
	hookKey := db.KnowledgeCacheKey(db.KnowledgeScopeStrategy, uniqHook, 5, nil)
	t.Cleanup(func() { pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, hookKey) })
	hookCalls := 0
	out3, hit, err := cachedKnowledgeRetrieve(pg, db.KnowledgeScopeStrategy, uniqHook, 5, nil, func() (string, error) {
		hookCalls++
		return "含机密内容的结果", nil
	})
	if err != nil || hit || hookCalls != 1 || out3 != "含机密内容的结果" {
		t.Fatalf("钩子敏感直返: out=%q hit=%v calls=%d err=%v", out3, hit, hookCalls, err)
	}
	if _, hit, _ = cachedKnowledgeRetrieve(pg, db.KnowledgeScopeStrategy, uniqHook, 5, nil, func() (string, error) {
		hookCalls++
		return "含机密内容的结果", nil
	}); hit || hookCalls != 2 {
		t.Fatalf("钩子命中的结果不得入缓存: hit=%v calls=%d", hit, hookCalls)
	}
}

func TestCachedKnowledgeRetrievePassthrough(t *testing.T) {
	// nil 句柄 / 空查询：不过缓存，直接透传检索层。
	calls := 0
	out, hit, err := cachedKnowledgeRetrieve(nil, db.KnowledgeScopeMemory, "q", 0, nil, func() (string, error) {
		calls++
		return "直查", nil
	})
	if err != nil || hit || calls != 1 || out != "直查" {
		t.Fatalf("nil 句柄透传: out=%q hit=%v calls=%d err=%v", out, hit, calls, err)
	}
	out, hit, err = cachedKnowledgeRetrieve(nil, db.KnowledgeScopeMemory, "   ", 0, nil, func() (string, error) {
		calls++
		return "空查询", nil
	})
	if err != nil || hit || calls != 2 || out != "空查询" {
		t.Fatalf("空查询透传: out=%q hit=%v calls=%d err=%v", out, hit, calls, err)
	}
}
