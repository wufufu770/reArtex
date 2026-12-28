package db

// 任务 3.1 红断言：CVE 跨任务共享缓存（按组件名 + 精确版本）。
// ① 同 (组件, 精确版本) 跨任务命中共享缓存、不重复上游判定；
// ② 不同版本 / 不同组件名隔离；
// ③ TTL / 容量上限 / 写失效生效，verdict 只收三态与 unverified（绝不写确定结论）。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/cveintel"
)

func TestCVEComponentCacheKeyExactVersionIsolation(t *testing.T) {
	k1 := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "MAVEN", "Log4j-Core", "2.14.0", "")
	k2 := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", "  log4j-core ", "2.14.0", "")
	if k1 == "" || k1 != k2 {
		t.Fatalf("同 (组件,精确版本) 应得同一确定性键: %q vs %q", k1, k2)
	}
	otherVer := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", "log4j-core", "2.15.0", "")
	otherComp := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", "log4j", "2.14.0", "")
	otherEco := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "npm", "log4j-core", "2.14.0", "")
	for name, other := range map[string]string{
		"version": otherVer, "component": otherComp, "ecosystem": otherEco,
	} {
		if other == k1 {
			t.Fatalf("%s 不同不得串缓存键: %q", name, other)
		}
	}
	if cveintel.ComponentCacheKey(cveintel.CacheScopeEvaluateRanges, "maven", "log4j-core", "2.14.0", "") == k1 {
		t.Fatal("不同 scope 不得串缓存键")
	}
}

func TestCVEComponentCacheCrossTaskSharedTTLInvalidatePurge(t *testing.T) {
	d := openTestDB(t)
	key := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", "arch31-log4j", "2.14.0", "")
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM cve_component_cache WHERE component IN ('arch31-log4j','arch31-other')`)
	})
	payload := json.RawMessage(`[{"verdict":"affected","reason":"in range"}]`)

	// 首任务写入；第二任务同组件同精确版本命中，hit_count 递增。
	if _, ok, err := d.CVEComponentCacheGet(key); err != nil || ok {
		t.Fatalf("初次应 miss: ok=%v err=%v", ok, err)
	}
	if err := d.CVEComponentCachePut(key, cveintel.CacheScopeMatchComponent,
		"arch31-log4j", "2.14.0", "", "affected", "match_component", payload, cveintel.SharedCacheTTL); err != nil {
		t.Fatal(err)
	}
	sameJSON := func(a, b json.RawMessage) bool {
		var x, y any
		return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
	}
	got, ok, err := d.CVEComponentCacheGet(key)
	if err != nil || !ok || !sameJSON(got, payload) {
		t.Fatalf("跨任务共享命中失败: got=%s ok=%v err=%v", got, ok, err)
	}
	got2, ok2, err := d.CVEComponentCacheGet(key)
	if err != nil || !ok2 || !sameJSON(got2, payload) {
		t.Fatalf("第二次命中失败: got=%s ok=%v err=%v", got2, ok2, err)
	}
	var hits int
	if err := d.QueryRow(`SELECT hit_count FROM cve_component_cache WHERE cache_key=$1`, key).Scan(&hits); err != nil || hits != 2 {
		t.Fatalf("hit_count 应为 2: %d %v", hits, err)
	}

	// 不同版本 / 不同组件名不串缓存。
	for _, tc := range []struct {
		comp, ver string
	}{
		{"arch31-log4j", "2.15.0"},
		{"arch31-other", "2.14.0"},
	} {
		other := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", tc.comp, tc.ver, "")
		if _, hit, err := d.CVEComponentCacheGet(other); err != nil || hit {
			t.Fatalf("不同 (%s,%s) 不得命中: hit=%v err=%v", tc.comp, tc.ver, hit, err)
		}
	}

	// 写失效（按组件+精确版本）与 TTL 过期。
	if err := d.CVEComponentCacheInvalidateComponent("arch31-log4j", "2.14.0"); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := d.CVEComponentCacheGet(key); err != nil || hit {
		t.Fatalf("写失效后必须 miss: hit=%v err=%v", hit, err)
	}
	expKey := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", "arch31-log4j", "2.15.0", "")
	if err := d.CVEComponentCachePut(expKey, cveintel.CacheScopeMatchComponent,
		"arch31-log4j", "2.15.0", "", "maybe", "match_component", payload, -1*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := d.CVEComponentCacheGet(expKey); err != nil || hit {
		t.Fatalf("过期行不得命中: hit=%v err=%v", hit, err)
	}
	n, err := d.PurgeExpiredCVEComponentCache()
	if err != nil || n < 1 {
		t.Fatalf("过期清扫应删 ≥1 行: n=%d err=%v", n, err)
	}
}

func TestCVEComponentCacheCapacityAndVerdictGuard(t *testing.T) {
	d := openTestDB(t)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM cve_component_cache WHERE component LIKE 'arch31-cap-%'`)
	})
	// 绕过容量预填一批旧行，验证下一次 Put 会把总数收敛到上限内。
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	extra := 16
	for i := 0; i < CVECacheMaxEntries+extra; i++ {
		key := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven",
			fmt.Sprintf("arch31-cap-%04d", i), "1.0.0", "")
		if _, err := tx.Exec(`INSERT INTO cve_component_cache(cache_key,scope,component,exact_version,verdict,result,expires_at,fetched_at)
			VALUES ($1,$2,$3,'1.0.0','unverified','[]',now()+interval '30 minutes', now() - ($4 || ' seconds')::interval)`,
			key, cveintel.CacheScopeMatchComponent, fmt.Sprintf("arch31-cap-%04d", i), fmt.Sprint(CVECacheMaxEntries+extra-i)); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	newKey := cveintel.ComponentCacheKey(cveintel.CacheScopeMatchComponent, "maven", "arch31-cap-new", "1.0.0", "")
	if err := d.CVEComponentCachePut(newKey, cveintel.CacheScopeMatchComponent,
		"arch31-cap-new", "1.0.0", "", "affected", "match_component", json.RawMessage(`[]`), cveintel.SharedCacheTTL); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := d.QueryRow(`SELECT count(*) FROM cve_component_cache WHERE component LIKE 'arch31-cap-%'`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total > CVECacheMaxEntries {
		t.Fatalf("缓存容量超限: %d > %d", total, CVECacheMaxEntries)
	}
	if _, hit, err := d.CVEComponentCacheGet(newKey); err != nil || !hit {
		t.Fatalf("新写入行不得被驱逐: hit=%v err=%v", hit, err)
	}

	// verdict 白名单闸：绝不把未验证结果写成确定结论。
	for _, bad := range []string{"confirmed", "verified", "VULNERABLE", ""} {
		err := d.CVEComponentCachePut(newKey, cveintel.CacheScopeMatchComponent,
			"arch31-cap-new", "1.0.0", "", bad, "match_component", json.RawMessage(`[]`), cveintel.SharedCacheTTL)
		if bad == "" {
			if err != nil {
				t.Fatalf("空 verdict 应归一化为 unverified: %v", err)
			}
			var v string
			if err := d.QueryRow(`SELECT verdict FROM cve_component_cache WHERE cache_key=$1`, newKey).Scan(&v); err != nil || v != "unverified" {
				t.Fatalf("空 verdict 应落 unverified: %q %v", v, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "verdict") {
			t.Fatalf("非法 verdict %q 必须被拒: %v", bad, err)
		}
	}
}
