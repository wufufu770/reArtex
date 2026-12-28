package db

// 任务 3.1 红断言（DB 层）：peaksearch 跨任务共享缓存 TTL/容量/失效 +
// 单任务 ≤3 次配额持久化。

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/peaksearch"
)

func TestPeakSearchCacheSharedTTLInvalidatePurge(t *testing.T) {
	d := openTestDB(t)
	const scope = "arch31-test-scope"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM peak_search_cache WHERE scope=$1`, scope) })
	payload := json.RawMessage(`{"docs":[{"url":"http://arch31.example/a","pathway_used":"builtin_webfetch","raw_text":"doc"}],"pathway":"builtin_webfetch"}`)
	key := peaksearch.ChainCacheKey(scope, "http://arch31.example/a")

	if _, ok, err := d.PeakCacheGet(key); err != nil || ok {
		t.Fatalf("初次应 miss: ok=%v err=%v", ok, err)
	}
	if err := d.PeakCachePut(key, scope, "builtin_webfetch", payload, PeakCacheTTLDefault); err != nil {
		t.Fatal(err)
	}
	var want, gotDoc any
	_ = json.Unmarshal(payload, &want)
	for i := 0; i < 2; i++ {
		got, ok, err := d.PeakCacheGet(key)
		if jerr := json.Unmarshal(got, &gotDoc); err != nil || !ok || jerr != nil || fmt.Sprint(gotDoc) != fmt.Sprint(want) {
			t.Fatalf("跨任务命中失败[%d]: got=%s ok=%v err=%v", i, got, ok, err)
		}
	}
	// 过期不入缓存命中 + 清扫。
	expKey := peaksearch.ChainCacheKey(scope, "http://arch31.example/expired")
	if err := d.PeakCachePut(expKey, scope, "builtin_webfetch", payload, -time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.PeakCacheGet(expKey); err != nil || ok {
		t.Fatalf("过期行不得命中: ok=%v err=%v", ok, err)
	}
	if n, err := d.PurgeExpiredPeakCache(); err != nil || n < 1 {
		t.Fatalf("过期清扫失败: n=%d err=%v", n, err)
	}
	// scope 写失效。
	if err := d.PeakCacheInvalidateScope(scope); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.PeakCacheGet(key); err != nil || ok {
		t.Fatalf("写失效后必须 miss: ok=%v err=%v", ok, err)
	}
	// 容量封顶。
	for i := 0; i < PeakCacheMaxEntries+4; i++ {
		k := peaksearch.ChainCacheKey(scope, fmt.Sprintf("http://arch31.example/cap-%d", i))
		if err := d.PeakCachePut(k, scope, "builtin_webfetch", payload, PeakCacheTTLDefault); err != nil {
			t.Fatal(err)
		}
	}
	var total int
	if err := d.QueryRow(`SELECT count(*) FROM peak_search_cache WHERE scope=$1`, scope).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total > PeakCacheMaxEntries {
		t.Fatalf("容量超限: %d > %d", total, PeakCacheMaxEntries)
	}
}

func TestPeakTaskQuotaPersistedAndCapped(t *testing.T) {
	d := openTestDB(t)
	task, err := d.CreateTask("arch31-peak-quota", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM peak_task_usage WHERE task_id=$1`, task.ID)
		_ = d.DeleteTask(task.ID)
	})
	// 新连接（模拟跨重启）读同一持久配额表。
	d2 := openTestDB(t)
	for i := 1; i <= PeakTaskQuotaMax; i++ {
		n, ok, err := d.PeakTaskQuotaReserve(task.ID, PeakTaskQuotaMax)
		if err != nil || !ok || n != i {
			t.Fatalf("第 %d 次预留失败: n=%d ok=%v err=%v", i, n, ok, err)
		}
	}
	n, ok, err := d2.PeakTaskQuotaReserve(task.ID, PeakTaskQuotaMax)
	if err != nil || ok || n != PeakTaskQuotaMax {
		t.Fatalf("超上限与新连接跨重启持久校验失败: n=%d ok=%v err=%v", n, ok, err)
	}
}
