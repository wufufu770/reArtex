package db

// DB-TESTPOOL-1：测试助手 openTestDB 必须关闭 Open 建出的双连接池，
// 否则几十个用例就会耗尽 PG max_connections（53300）并引发 42P01 雪崩。
// 这里连续打开/关闭多次并观测当前库上的连接数有界。

import "testing"

func TestOpenTestDBClosesPools(t *testing.T) {
	const rounds = 12
	const countConn = `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()`
	// 共享派生库中前序用例可能遗留空闲连接；以本用例开始前的连接数为基线，
	// 只观测 12 轮 openTestDB 带来的增量（仍精确捕获每轮不关池的累积泄漏）。
	probe, err := Open(mustTestDSN(t))
	if err != nil {
		t.Skipf("打开测试库失败: %v", err)
	}
	var baseline int
	if err := probe.QueryRow(countConn).Scan(&baseline); err != nil {
		_ = probe.Close()
		t.Skipf("无法读取 pg_stat_activity: %v", err)
	}
	_ = probe.Close()

	var peak int
	for i := 0; i < rounds; i++ {
		d := openTestDB(t)
		var n int
		if err := d.QueryRow(countConn).Scan(&n); err != nil {
			t.Skipf("无法读取 pg_stat_activity: %v", err)
		}
		if n-baseline > peak {
			peak = n - baseline
		}
		// 显式提前关闭：t.Cleanup 也会再关一次（幂等），验证归还生效。
		if err := d.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	// 12 轮顺序打开，若未关闭连接会累积到 >=12；有界应远小于轮数。
	if peak >= rounds {
		t.Fatalf("openTestDB 连接疑似泄漏：%d 轮内峰值增量 %d（基线 %d）", rounds, peak, baseline)
	}
}

func mustTestDSN(t *testing.T) string {
	t.Helper()
	dsn, _, err := DSN()
	if err != nil {
		t.Skipf("无派生测试库（%v）", err)
	}
	return dsn
}
