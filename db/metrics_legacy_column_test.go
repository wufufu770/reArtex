package db

import (
	"testing"
)

// E2E P1-3 回归：存量库 llm_profile_prices 缺 per_m_cache_write 时，
// EnsureMetricsSchema 必须幂等补列，使 ProfilePrices / 5 个读面不再 42703/500。
func TestEnsureMetricsSchemaAddsLegacyCacheWriteColumn(t *testing.T) {
	dsn, _, err := DSN()
	if err != nil {
		t.Skipf("无派生测试库: %v", err)
	}
	// 新建独立连接池模拟存量库（metricsSchemaReady 按连接池记忆，不命中迁移）。
	d, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	metricsSchemaReady.Delete(d.DB)
	t.Cleanup(func() { metricsSchemaReady.Delete(d.DB) })
	if _, err := d.Exec(`ALTER TABLE llm_profile_prices DROP COLUMN IF EXISTS per_m_cache_write`); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureMetricsSchema(); err != nil {
		t.Fatalf("存量库迁移失败: %v", err)
	}
	var exists int
	if err := d.QueryRow(`SELECT count(*) FROM information_schema.columns
WHERE table_name='llm_profile_prices' AND column_name='per_m_cache_write'`).Scan(&exists); err != nil || exists != 1 {
		t.Fatalf("per_m_cache_write 未补齐: exists=%d err=%v", exists, err)
	}
	if _, err := d.ProfilePrices(); err != nil {
		t.Fatalf("ProfilePrices 仍失败: %v", err)
	}
	// 再跑一次应幂等且列默认值为 0。
	if err := d.EnsureMetricsSchema(); err != nil {
		t.Fatalf("重复迁移不幂等: %v", err)
	}
}
