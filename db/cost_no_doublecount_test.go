package db

// COST-NO-DOUBLECOUNT-1：InputTokens 含缓存，非缓存输入须扣除 CacheRead+CacheWrite；
// cache_write 单价可配且读回一致。

import (
	"testing"
)

func TestComputeCostNoCacheDoubleCount(t *testing.T) {
	p := ProfilePrice{PerMInput: 10, PerMOutput: 20, PerMCacheRead: 1, PerMCacheWrite: 5}
	// 输入 1000 全为 cache read ⇒ 非缓存输入 0，成本 = 1 + 输出成本。
	got := ComputeCost(1000, 100, 1000, 0, p)
	want := 1000.0/1e6*1 + 100.0/1e6*20
	if got < want-1e-9 || got > want+1e-9 {
		t.Fatalf("缓存读被双算: got=%v want=%v", got, want)
	}
	// 混合缓存读+写。
	got = ComputeCost(1000, 0, 600, 200, p)
	want = 200.0/1e6*10 + 600.0/1e6*1 + 200.0/1e6*5
	if got < want-1e-9 || got > want+1e-9 {
		t.Fatalf("混合缓存计价错误: got=%v want=%v", got, want)
	}
}

func TestProfilePriceCacheWriteRoundTrip(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	const name = "cost-no-doublecount-test"
	if err := d.SaveProfilePrice(ProfilePrice{
		ProfileName: name, PerMInput: 10, PerMOutput: 20, PerMCacheRead: 1, PerMCacheWrite: 5,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_profile_prices WHERE profile_name=$1`, name) })
	prices, err := d.ProfilePrices()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range prices {
		if p.ProfileName == name && p.PerMCacheWrite != 5 {
			t.Fatalf("cache_write 单价读回=%v，期望 5", p.PerMCacheWrite)
		}
	}
}
