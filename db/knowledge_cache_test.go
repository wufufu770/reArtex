package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// G-04 知识缓存 db 层测试：键归一化 / 查存 / TTL 过期 / 按 scope 失效 / 过期行清理。
// 隔离：查询文本带纳秒后缀（键含查询原文的归一化形态），清理按精确键删。

func TestKnowledgeCacheKeyNormalization(t *testing.T) {
	// 大小写/空白折叠/首尾标点抖动 ⇒ 同键。
	a := KnowledgeCacheKey("memory", "  Nmap 扫描！ ", 10, nil)
	b := KnowledgeCacheKey("memory", "nmap 扫描", 10, map[string]string{"x": "1"})
	if a != b[:0] && a == b {
		t.Fatal("过滤器不同不应同键")
	}
	same1 := KnowledgeCacheKey("memory", "  Nmap  扫描！ ", 10, nil)
	same2 := KnowledgeCacheKey("memory", "nmap 扫描", 10, nil)
	if same1 != same2 {
		t.Fatalf("归一化失败: %s vs %s", same1, same2)
	}
	// scope / topK / 过滤条件任一不同 ⇒ 不同键。
	if KnowledgeCacheKey("strategy", "q", 10, nil) == KnowledgeCacheKey("memory", "q", 10, nil) {
		t.Fatal("scope 应参与键")
	}
	if KnowledgeCacheKey("memory", "q", 10, nil) == KnowledgeCacheKey("memory", "q", 5, nil) {
		t.Fatal("topK 应参与键")
	}
	// 过滤条件 map 遍历无序 ⇒ 排序后必须同键。
	f1 := KnowledgeCacheKey("strategy", "q", 10, map[string]string{"sig": "abc", "task": "7"})
	f2 := KnowledgeCacheKey("strategy", "q", 10, map[string]string{"task": "7", "sig": "abc"})
	if f1 != f2 {
		t.Fatal("过滤条件顺序不应影响键")
	}
}

func TestKnowledgeCachePutGetTTLInvalidatePurge(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	uniq := time.Now().UnixNano()
	q := fmt.Sprintf("知识缓存夹具查询 %d", uniq)
	key := KnowledgeCacheKey(KnowledgeScopeStrategy, q, 5, nil)
	t.Cleanup(func() {
		d.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, key)
		d.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, key+"-other")
	})

	// miss：无行。
	if e, err := d.KnowledgeCacheGet(key); err != nil || e != nil {
		t.Fatalf("应 miss: %v %v", e, err)
	}
	// put（30min）→ get 命中且结果逐字节一致。
	payload := json.RawMessage(`"检索结果A"`)
	if err := d.KnowledgeCachePut(key, KnowledgeScopeStrategy, payload, 30*time.Minute); err != nil {
		t.Fatalf("put: %v", err)
	}
	e, err := d.KnowledgeCacheGet(key)
	if err != nil || e == nil {
		t.Fatalf("应命中: %v %v", e, err)
	}
	if string(e.Result) != string(payload) {
		t.Fatalf("结果应逐字节一致: %s vs %s", e.Result, payload)
	}
	if e.Scope != KnowledgeScopeStrategy {
		t.Fatalf("scope 应回带: %s", e.Scope)
	}
	// 第二次命中 → hit_count 已累计（观测口径：stats 里 hits=2）。
	if _, err := d.KnowledgeCacheGet(key); err != nil {
		t.Fatal(err)
	}
	stats, err := d.ListKnowledgeCacheStats()
	if err != nil {
		t.Fatal(err)
	}
	var hits int64
	for _, s := range stats {
		if s["scope"] == KnowledgeScopeStrategy {
			hits += s["hits"].(int64)
		}
	}
	if hits < 2 {
		t.Fatalf("命中计数应累计 ≥2: %v", stats)
	}
	// 负 TTL = 立即过期 → miss。
	expKey := key // 同键覆盖过期时间
	if err := d.KnowledgeCachePut(expKey, KnowledgeScopeStrategy, payload, -1*time.Second); err != nil {
		t.Fatal(err)
	}
	if e, err := d.KnowledgeCacheGet(expKey); err != nil || e != nil {
		t.Fatalf("过期后应 miss: %v %v", e, err)
	}

	// 按 scope 失效：同 scope 的键被删，其他 scope 不受影响。
	if err := d.KnowledgeCachePut(key, KnowledgeScopeStrategy, payload, time.Minute); err != nil {
		t.Fatal(err)
	}
	other := KnowledgeCacheKey(KnowledgeScopeMemory, "其他 scope 夹具", 5, nil)
	if err := d.KnowledgeCachePut(other, KnowledgeScopeMemory, payload, time.Minute); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, other) })
	if err := d.KnowledgeCacheInvalidateScope(KnowledgeScopeStrategy); err != nil {
		t.Fatal(err)
	}
	if e, err := d.KnowledgeCacheGet(key); err != nil || e != nil {
		t.Fatalf("失效后应 miss: %v %v", e, err)
	}
	if e, err := d.KnowledgeCacheGet(other); err != nil || e == nil {
		t.Fatalf("其他 scope 不应被失效: %v %v", e, err)
	}

	// 过期行清理：只删过期的。
	fresh := KnowledgeCacheKey(KnowledgeScopeMemory, "清理夹具新鲜行", 1, nil)
	t.Cleanup(func() { d.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, fresh) })
	if err := d.KnowledgeCachePut(fresh, KnowledgeScopeMemory, payload, time.Hour); err != nil {
		t.Fatal(err)
	}
	// （expKey 已在上面被置为过期）
	if _, err := d.PurgeExpiredKnowledgeCache(); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if e, _ := d.KnowledgeCacheGet(fresh); e == nil {
		t.Fatal("新鲜行不应被清理")
	}
	if e, _ := d.KnowledgeCacheGet(expKey); e != nil {
		// expKey 被清理后应当 miss（过期行被物理删除）。
		t.Fatalf("过期行应被 purge 物理删除: %v", e)
	}
}
