package server

// F2A-6：合并闸模式与情报源白名单读设置失败不得静默 fail-open。
// 读失败时：保持最后已知有效值（无已知值则 fail-closed：enforce / 空情报源），
// 置状态未知标记并记日志；绝不把读失败解释成 off 或放宽成 DefaultIntelSources。

import (
	"os"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

func TestMergedGateSettingsReadFailureFailsClosed(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	pg := m.pg

	// 保存原设置并在结束时恢复（共享派生库纪律）。
	origMode, hadMode, err := pg.GetSetting(sodpolicy.SettingMergedGate)
	if err != nil {
		t.Fatal(err)
	}
	origIntel, hadIntel, err := pg.GetSetting(settingIntelSources)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.Close()
		restorer, oerr := db.Open(os.Getenv("ARTEX_PG_DSN"))
		if oerr != nil {
			return
		}
		defer restorer.Close()
		if hadMode {
			_ = restorer.SetSetting(sodpolicy.SettingMergedGate, origMode)
		} else {
			_, _ = restorer.Exec(`DELETE FROM settings WHERE key=$1`, sodpolicy.SettingMergedGate)
		}
		if hadIntel {
			_ = restorer.SetSetting(settingIntelSources, origIntel)
		} else {
			_, _ = restorer.Exec(`DELETE FROM settings WHERE key=$1`, settingIntelSources)
		}
	})

	const customIntel = `["crt.sh"]`
	if err := pg.SetSetting(sodpolicy.SettingMergedGate, sodpolicy.MergedGateEnforce); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSetting(settingIntelSources, customIntel); err != nil {
		t.Fatal(err)
	}

	// sKnown 已成功读到有效模式/白名单 → 读失败应保持最后已知有效值。
	sKnown := &Server{m: m}
	if got := sKnown.mergedGateMode(); got != sodpolicy.MergedGateEnforce {
		t.Fatalf("读前模式 = %q, want enforce", got)
	}
	if got := sKnown.intelSourceList(); len(got) != 1 || got[0] != "crt.sh" {
		t.Fatalf("读前白名单 = %v, want [crt.sh]", got)
	}
	sKnown.intelAt = time.Now().Add(-time.Minute) // 令 10s 缓存过期，强制重读

	// 关掉连接池制造 GetSetting error；sUnknown 从未成功读过任何值。
	if err := pg.Close(); err != nil {
		t.Fatal(err)
	}
	sUnknown := &Server{m: m}

	if got := sUnknown.mergedGateMode(); got != sodpolicy.MergedGateEnforce {
		t.Fatalf("无已知模式时读失败应 fail-closed enforce，got %q（off 即静默放宽）", got)
	}
	if !sUnknown.mergedGateReadUnknown() {
		t.Fatal("无已知模式读失败应置状态未知标记")
	}
	if got := sUnknown.intelSourceList(); len(got) != 0 {
		t.Fatalf("无已知白名单时读失败应 fail-closed 空情报源，got %v（DefaultIntelSources 即放宽）", got)
	}
	if sUnknown.intelSourceAllowed("crt.sh") || sUnknown.intelSourceAllowed("example.com") {
		t.Fatal("空情报源应拒绝全部来源")
	}

	// 有最后已知有效值：不得降级成 off，也不得放宽成默认 17 源。
	if got := sKnown.mergedGateMode(); got != sodpolicy.MergedGateEnforce {
		t.Fatalf("读失败应保持最后已知模式 enforce，got %q", got)
	}
	if !sKnown.mergedGateReadUnknown() {
		t.Fatal("读失败应置状态未知标记")
	}
	if got := sKnown.intelSourceList(); len(got) != 1 || got[0] != "crt.sh" {
		t.Fatalf("读失败应保持最后已知白名单 [crt.sh]，got %v", got)
	}
	if !sKnown.intelSourceAllowed("crt.sh") || sKnown.intelSourceAllowed("example.com") {
		t.Fatal("读失败后的白名单应保持严格边界")
	}
}
