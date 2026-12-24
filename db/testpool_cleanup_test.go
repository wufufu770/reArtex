package db

// DB-TESTPOOL-1：测试助手 openTestDB 必须关闭 Open 建出的双连接池，
// 否则几十个用例就会耗尽 PG max_connections（53300）并引发 42P01 雪崩。
// 这里连续打开/关闭多次并观测当前库上的连接数有界。

import "testing"

func TestOpenTestDBClosesPools(t *testing.T) {
	const rounds = 12
	var peak int
	for i := 0; i < rounds; i++ {
		d := openTestDB(t)
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()`).Scan(&n); err != nil {
			t.Skipf("无法读取 pg_stat_activity: %v", err)
		}
		if n > peak {
			peak = n
		}
		// 显式提前关闭：t.Cleanup 也会再关一次（幂等），验证归还生效。
		if err := d.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	// 12 轮顺序打开，若未关闭连接会累积到 >=12；有界应远小于轮数。
	if peak >= rounds {
		t.Fatalf("openTestDB 连接疑似泄漏：%d 轮内峰值连接数 %d", rounds, peak)
	}
}
