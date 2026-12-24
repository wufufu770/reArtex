package server

// AMBER-URL-GUARD-1：畸形 Amber URL 写入时被拒、运行时返回错误而非 nil req panic。

import (
	"strings"
	"testing"
)

func TestAmberMalformedURLNeverPanics(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m.Close()
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)

	if err := putExternalChannelURL(m.pg, "amber_base_url", "http://[::1"); err == nil {
		t.Fatal("畸形 URL 应在设置写入面被拒绝")
	}
	// 绕过写入面直接落库（模拟历史脏数据 / 运维直改库），运行时也必须 fail-closed。
	if err := m.pg.SetSetting("amber_base_url", "http://[::1"); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetSetting("amber_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.pg.SetSetting("amber_base_url", "")
		_ = m.pg.SetSetting("amber_enabled", "")
	})

	if _, werr := s.amberWrite("scope", "body", "sess"); werr == nil || !strings.Contains(werr.Error(), "Amber 地址无效") {
		t.Fatalf("amberWrite 应返回地址错误而非 panic，实际 %v", werr)
	}
	if _, _, gerr := s.amberGet("/x"); gerr == nil || !strings.Contains(gerr.Error(), "Amber 地址无效") {
		t.Fatalf("amberGet 应返回地址错误而非 panic，实际 %v", gerr)
	}
}
