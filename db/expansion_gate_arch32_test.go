package db

// ARCH-3.2 红断言（DB 层）：三档门槛单一真相源、启动快照/热更新、
// 非法值 fail-closed 到最严档，以及与 1.6 冻结/2.3 高价值/3.1 共享缓存联动。

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/cveintel"
	"github.com/Autumn-27/artex/peaksearch"
)

func arch32UnsetEnv(t *testing.T, name string) {
	t.Helper()
	prev, had := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(name, prev)
		} else {
			_ = os.Unsetenv(name)
		}
	})
}

func arch32ClearTierEnv(t *testing.T) {
	t.Helper()
	arch32UnsetEnv(t, ExpansionTierEnvKey)
	arch32UnsetEnv(t, ValidationWorkerEnvKey)
}

func TestArch32ExpansionTierResolutionAndSnapshot(t *testing.T) {
	arch32ClearTierEnv(t)
	d := openTestDB(t)
	const key = ExpansionTierSettingKey
	prev, hadPrev, err := d.GetSetting(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadPrev {
			_ = d.SetSetting(key, prev)
		} else {
			_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)
		}
		_, _, _ = RefreshExpansionTier(nil)
	})
	_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)

	// 缺省 = strict_manual（默认手动）。
	tier, ceiling, err := EffectiveExpansionTier(d)
	if err != nil || tier != ExpansionTierStrictManual || ceiling != ExpansionTierFullAuto {
		t.Fatalf("缺省档位应 strict_manual: tier=%q ceiling=%q err=%v", tier, ceiling, err)
	}

	// 逐级放宽：strict_manual < guarded_auto < full_auto。
	if !(expansionTierRank(ExpansionTierStrictManual) < expansionTierRank(ExpansionTierGuardedAuto) &&
		expansionTierRank(ExpansionTierGuardedAuto) < expansionTierRank(ExpansionTierFullAuto)) {
		t.Fatal("三档顺序必须是 strict_manual < guarded_auto < full_auto")
	}
	for _, want := range []string{ExpansionTierGuardedAuto, ExpansionTierFullAuto, ExpansionTierStrictManual} {
		got, err := SetExpansionTier(d, want)
		if err != nil || got != want || CachedExpansionTier() != want {
			t.Fatalf("热更新档位 %q 失败: got=%q cached=%q err=%v", want, got, CachedExpansionTier(), err)
		}
	}

	// 非法值（settings 或 env）一律 fail-closed 到 strict_manual。
	if err := d.SetSetting(key, "YOLO_EVERYTHING"); err != nil {
		t.Fatal(err)
	}
	if tier, _, err := EffectiveExpansionTier(d); err != nil || tier != ExpansionTierStrictManual {
		t.Fatalf("非法设置值必须 fail-closed 到 strict_manual: %q err=%v", tier, err)
	}
	if _, err := SetExpansionTier(d, "YOLO_EVERYTHING"); err == nil {
		t.Fatal("写入非法档位必须拒绝")
	}
	_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)
	t.Setenv(ExpansionTierEnvKey, "BOGUS")
	tier, ceiling, err = EffectiveExpansionTier(d)
	if err != nil || tier != ExpansionTierStrictManual || ceiling != ExpansionTierStrictManual {
		t.Fatalf("非法 env 必须封顶 strict_manual: tier=%q ceiling=%q err=%v", tier, ceiling, err)
	}
	// env 最严档封顶时，热更新不得越权放宽。
	if _, err := SetExpansionTier(d, ExpansionTierFullAuto); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := d.GetSetting(key); v != ExpansionTierStrictManual || CachedExpansionTier() != ExpansionTierStrictManual {
		t.Fatalf("env 封顶下不得放宽到 full_auto: setting=%q cached=%q", v, CachedExpansionTier())
	}

	// 启动期快照：刷新后缓存与真相源一致（新部署无 settings 时取 env 档位）。
	_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)
	t.Setenv(ExpansionTierEnvKey, ExpansionTierGuardedAuto)
	_, _, err = InitExpansionTier(d)
	if err != nil || CachedExpansionTier() != ExpansionTierGuardedAuto {
		t.Fatalf("启动快照不一致: cached=%q err=%v", CachedExpansionTier(), err)
	}
}

func TestArch32EvaluateExpansionGateProgression(t *testing.T) {
	all := ExpansionGateInput{
		BudgetSufficient: true, NoProgressReached: true,
		SharedCacheMiss: true, HighValue: true,
	}

	// strict_manual：即便四条件全满足，自动联动仍拒绝；仅人工可触发。
	strict := all
	strict.Tier = ExpansionTierStrictManual
	if ok, reason := EvaluateExpansionGate(strict); ok || reason != "strict_manual" {
		t.Fatalf("strict_manual 必须拒绝全部自动二级扩展: ok=%v reason=%q", ok, reason)
	}
	strict.HumanTriggered = true
	if ok, reason := EvaluateExpansionGate(strict); !ok || reason != "human" {
		t.Fatalf("strict_manual 应放行人工触发: ok=%v reason=%q", ok, reason)
	}

	// guarded_auto：四项条件缺一不可。
	for _, tc := range []struct {
		name   string
		mutate func(*ExpansionGateInput)
		reason string
	}{
		{"budget", func(in *ExpansionGateInput) { in.BudgetSufficient = false }, "budget_insufficient"},
		{"progress", func(in *ExpansionGateInput) { in.NoProgressReached = false }, "progress_stall_required"},
		{"cache", func(in *ExpansionGateInput) { in.SharedCacheMiss = false }, "shared_cache_hit"},
		{"high_value", func(in *ExpansionGateInput) { in.HighValue = false }, "high_value_required"},
	} {
		in := all
		in.Tier = ExpansionTierGuardedAuto
		tc.mutate(&in)
		if ok, reason := EvaluateExpansionGate(in); ok || reason != tc.reason {
			t.Fatalf("guarded_auto 缺 %s 必须拒绝: ok=%v reason=%q want=%q", tc.name, ok, reason, tc.reason)
		}
	}
	guarded := all
	guarded.Tier = ExpansionTierGuardedAuto
	if ok, reason := EvaluateExpansionGate(guarded); !ok || reason != "guarded_auto" {
		t.Fatalf("guarded_auto 四条件满足应放行: ok=%v reason=%q", ok, reason)
	}

	// full_auto：仍受硬上限与 1.6 全局冻结 fail-closed 约束。
	for _, tc := range []struct {
		name   string
		mutate func(*ExpansionGateInput)
		reason string
	}{
		{"global_frozen", func(in *ExpansionGateInput) { in.GlobalFrozen = true }, "global_expansion_frozen"},
		{"hard_cap", func(in *ExpansionGateInput) { in.HardCapExceeded = true }, "hard_cap_exceeded"},
	} {
		in := ExpansionGateInput{Tier: ExpansionTierFullAuto, HumanTriggered: true}
		tc.mutate(&in)
		if ok, reason := EvaluateExpansionGate(in); ok || reason != tc.reason {
			t.Fatalf("full_auto 不得越过 %s: ok=%v reason=%q", tc.name, ok, reason)
		}
	}
	full := ExpansionGateInput{Tier: ExpansionTierFullAuto}
	if ok, _ := EvaluateExpansionGate(full); !ok {
		t.Fatal("full_auto 在无冻结/无超限时允许自动联动")
	}

	// 非法档位 → strict_manual fail-closed。
	if ok, reason := EvaluateExpansionGate(ExpansionGateInput{Tier: "bogus", HumanTriggered: false}); ok || !strings.Contains(reason, "strict_manual") {
		t.Fatalf("非法档位必须 fail-closed: ok=%v reason=%q", ok, reason)
	}
}

func TestArch32GuardedAutoDBSignalsLinkageGates(t *testing.T) {
	arch32ClearTierEnv(t)
	d := openTestDB(t)
	// 共享派生测试库中前序用例的 task_budget_periods 会累计进全局预算快照；
	// 本用例需要确定的 1000 初始全局预算，先清空预算账本（仅测试库）。
	if _, err := d.Exec(`DELETE FROM task_budget_reservations`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DELETE FROM task_budget_periods`); err != nil {
		t.Fatal(err)
	}

	// 1.6 全局冻结联动：预算耗尽后 BudgetSufficient=false。
	budget := int64(1000)
	if err := d.SetTokenBudget(TokenBudget{
		Scope: BudgetScopeGlobal, TaskID: "", Period: BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTokenBudget(BudgetScopeGlobal, "", BudgetPeriodPerTask) })
	task, err := d.CreateTask("arch32 门槛联动", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := task.ID
	ok, err := d.ExpansionBudgetSufficient("")
	if err != nil || !ok {
		t.Fatalf("初始预算应充足: ok=%v err=%v", ok, err)
	}
	rid, err := d.ReserveTaskBudget(strconv.FormatInt(task.ID, 10), 700, QuotaPurposeExecution)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SettleTaskBudget(rid, 700); err != nil {
		t.Fatal(err)
	}
	ok, err = d.ExpansionBudgetSufficient("")
	if err != nil || ok {
		t.Fatalf("1.6 全局冻结后预算必须不足: ok=%v err=%v", ok, err)
	}

	// 3.1 共享缓存命中联动：命中后 SharedCacheMiss=false。
	const scope = "arch32-gate-test"
	peakKey := peaksearch.ChainCacheKey(scope, "arch32 query")
	payload := json.RawMessage(`{"docs":[],"pathway":"builtin_webfetch"}`)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM peak_search_cache WHERE scope=$1`, scope)
		_, _ = d.Exec(`DELETE FROM cve_component_cache WHERE scope=$1`, scope)
	})
	peakIn := []byte(`{"scope":"` + scope + `","query":"arch32 query"}`)
	if miss, err := d.ExpansionSharedCacheMiss("peaksearch", peakIn); err != nil || !miss {
		t.Fatalf("未入缓存应 miss: miss=%v err=%v", miss, err)
	}
	if err := d.PeakCachePut(peakKey, scope, "builtin_webfetch", payload, PeakCacheTTLDefault); err != nil {
		t.Fatal(err)
	}
	if miss, err := d.ExpansionSharedCacheMiss("peaksearch", peakIn); err != nil || miss {
		t.Fatalf("3.1 命中共享缓存后不得重复自动检索: miss=%v err=%v", miss, err)
	}
	cveKey := cveintel.ComponentCacheKey(scope, "npm", "lodash", "4.17.20", "")
	cveIn := []byte(`{"scope":"` + scope + `","ecosystem":"npm","component":"lodash","version":"4.17.20"}`)
	if miss, err := d.ExpansionSharedCacheMiss("cve_lookup", cveIn); err != nil || !miss {
		t.Fatalf("CVE 未入缓存应 miss: miss=%v err=%v", miss, err)
	}
	if err := d.CVEComponentCachePut(cveKey, scope, "lodash", "4.17.20", "CVE-2020-8203", "affected", "test", payload, CVECacheTTLDefault); err != nil {
		t.Fatal(err)
	}
	if miss, err := d.ExpansionSharedCacheMiss("cve_lookup", cveIn); err != nil || miss {
		t.Fatalf("CVE 命中共享缓存后不得重复自动检索: miss=%v err=%v", miss, err)
	}

	// 2.3 高价值门联动：仅高价值标签/高危 CVE 满足。
	if ExpansionHighValue("webfuzz_replay", []byte(`{"request":"GET /static/index.html HTTP/1.1\r\nHost: x\r\n\r\n"}`)) {
		t.Fatal("非高价值接口不得满足高价值门")
	}
	if !ExpansionHighValue("webfuzz_replay", []byte(`{"request":"POST /api/login HTTP/1.1\r\nHost: x\r\n\r\npassword=1"}`)) {
		t.Fatal("登录接口必须命中 2.3 高价值门")
	}
	if !ExpansionHighValue("cve_lookup", []byte(`{"cve_id":"CVE-2024-1234","severity":"critical"}`)) {
		t.Fatal("高危 CVE 必须命中高价值门")
	}
	_ = taskID
}

func TestArch32ValidationWorkerSwitchDefaultsOn(t *testing.T) {
	arch32ClearTierEnv(t)
	d := openTestDB(t)
	const key = ValidationWorkerSettingKey
	prev, hadPrev, err := d.GetSetting(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadPrev {
			_ = d.SetSetting(key, prev)
		} else {
			_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)
		}
		_ = InitValidationWorkerSwitch(d)
	})
	_, _ = d.Exec(`DELETE FROM settings WHERE key=$1`, key)

	arch32UnsetEnv(t, ValidationWorkerEnvKey)
	for _, tc := range []struct {
		env  string
		want bool
	}{
		{"", true}, {"  ", true}, {"garbage", false}, {"true", true}, {"1", true},
		{"false", false}, {"0", false}, {"FALSE", false},
	} {
		t.Setenv(ValidationWorkerEnvKey, tc.env)
		if got := ValidationWorkerEnabled(d); got != tc.want {
			t.Fatalf("ARTEX_VALIDATION_WORKER_ENABLED=%q → %v, want %v", tc.env, got, tc.want)
		}
	}
	// 无效 settings 值同样 fail-closed 关闭（与 env 同口径：缺省常开、非法关闭）。
	t.Setenv(ValidationWorkerEnvKey, "")
	if err := d.SetSetting(key, "bogus"); err != nil {
		t.Fatal(err)
	}
	if ValidationWorkerEnabled(d) {
		t.Fatal("无效 settings 值必须 fail-closed 关闭 worker")
	}
	if err := d.SetSetting(key, "false"); err != nil {
		t.Fatal(err)
	}
	if ValidationWorkerEnabled(d) {
		t.Fatal("settings 显式 false 应关闭 worker（触发 drain/人工接管）")
	}
	if on := InitValidationWorkerSwitch(d); on {
		t.Fatal("启动快照应记录显式关闭状态")
	}
}
