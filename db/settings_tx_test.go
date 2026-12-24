package db

// ASK-TIMEOUT-TX-1：多键设置写入必须在单事务内原子提交/回滚。

import (
	"strings"
	"testing"
)

func TestSetSettingsTxAtomic(t *testing.T) {
	d := openTestDB(t)
	defer func() { _ = d.Close() }()
	const k1, k2 = "artex_test_tx_k1", "artex_test_tx_k2"
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM settings WHERE key IN ($1,$2)`, k1, k2)
	})

	// 正常批量提交。
	if err := d.SetSettingsTx([]SettingKV{{Key: k1, Value: "10"}, {Key: k2, Value: "deny"}}); err != nil {
		t.Fatalf("批量写入应成功: %v", err)
	}
	if v, ok, err := d.GetSetting(k2); err != nil || !ok || v != "deny" {
		t.Fatalf("k2 未落库: v=%q ok=%v err=%v", v, ok, err)
	}

	// 第二条的 NUL 会让 PostgreSQL 22P05 报错，第一条必须整体回滚。
	err := d.SetSettingsTx([]SettingKV{{Key: k1, Value: "999"}, {Key: k2, Value: "a\x00b"}})
	if err == nil || !strings.Contains(err.Error(), "写入设置") {
		t.Fatalf("含 NUL 的批量写入应报错并点名设置键，实际 %v", err)
	}
	if v, _, _ := d.GetSetting(k1); v != "10" {
		t.Fatalf("事务未回滚：k1 被改成 %q（期望 10）", v)
	}
}
