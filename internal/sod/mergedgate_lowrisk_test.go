package sod

// ---------- SD-6：auditor 失败后的确定性低风险放行（0.18.36）----------
//
// 这批用例钉住七件事：
//  1. 七条判据缺一条即不放行（判据函数是纯函数，逐条驱动）；
//  2. intel_source 明确排除（情报源 GET 的查询串是数据外传通道）；
//  3. 命中种类的调用不走低风险放行（不替管理员改主意）；
//  4. 三个既有出口（越界出网 / 授权面收紧 / 种类配额超限）一律不放行；
//  5. 每任务 20 次预算，用尽回落 ask；
//  6. 默认关 + 一次性确认标记；未确认按既有 ask 执行；
//  7. 放行之后 enforceGate 仍然照跑闸门（放行 = 跳过 LLM 裁决，不是跳过检查），
//     且 auditor 成功路径的既有判决完全不变。
//
// 全程不发起任何真实 LLM 请求：auditor 一律用返回 error 的桩，闸门用替身。

import (
	"context"
	"errors"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// lowriskTaskID 生成互不相同的任务 id（预算账是进程级、按任务计，用例之间
// 不能互相记账）。
var lowriskTaskSeq int64 = 9_600_000

func lowriskTask(t *testing.T) int64 {
	t.Helper()
	lowriskTaskSeq++
	id := lowriskTaskSeq
	lowRiskPassBudget.Delete(id)
	t.Cleanup(func() { lowRiskPassBudget.Delete(id) })
	return id
}

// lowriskSettings 把 SD-6 的两个 settings 键写成给定值，并在用例结束时恢复原值。
// 只写派生测试库（testdb.Setup 建的 artex_test_sod），绝不碰现役库 artex。
func lowriskSettings(t *testing.T, d *db.DB, failAction, confirmed string) {
	t.Helper()
	prevFail, _, _ := d.GetSetting(settingAuditorFailAction)
	prevConf, _, _ := d.GetSetting(settingAuditorLowriskPassConfirmed)
	if err := d.SetSetting(settingAuditorFailAction, failAction); err != nil {
		t.Fatalf("写 %s 失败: %v", settingAuditorFailAction, err)
	}
	if err := d.SetSetting(settingAuditorLowriskPassConfirmed, confirmed); err != nil {
		t.Fatalf("写 %s 失败: %v", settingAuditorLowriskPassConfirmed, err)
	}
	t.Cleanup(func() {
		_ = d.SetSetting(settingAuditorFailAction, prevFail)
		_ = d.SetSetting(settingAuditorLowriskPassConfirmed, prevConf)
	})
}

// lowriskChain 组装一条只填合并闸依赖的链（真库读 settings + 替身闸门 +
// 必然失败的 auditor）。
func lowriskChain(d *db.DB, stub *gateStub, adj func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error)) *Chain {
	return &Chain{deps: ChainDeps{
		MergedGateMode: func() string { return sodpolicy.MergedGateEnforce },
		Categories:     func() ([]sodpolicy.SodCategory, uint64) { return nil, 1 },
		Adjudicator:    adj,
		Gate:           &Gate{deps: stub},
		DB:             d,
		CategoryUsed: func(ctx context.Context, taskID int64, category string) (int, error) {
			return 0, nil
		},
	}}
}

// auditorDown 是「auditor 不可用」的桩：永不发起模型调用，直接返错。
func auditorDown(ctx context.Context, req AuditorRequest) (AuditorVerdict, error) {
	return AuditorVerdict{}, errors.New("auditor 不可用（SD-6 用例桩）")
}

// ---- 判据层（纯函数）----

// TestAuditorFailActionEffective 钉住「默认关 + 确认标记」的换算口径。
func TestAuditorFailActionEffective(t *testing.T) {
	cases := []struct {
		name       string
		stored     string
		confirmed  string
		want       string
		unconfirms bool
	}{
		{"缺失即默认 retry_ask", "", "", failActionRetryAsk, false},
		{"空串即默认 retry_ask", " ", " ", failActionRetryAsk, false},
		{"非法值回落 retry_ask", "pass_everything", "1", failActionRetryAsk, false},
		{"第二档但未确认 ⇒ retry_ask 且标记未确认", failActionRetryPassLowrisk, "", failActionRetryAsk, true},
		{"第二档但确认值不是 1 ⇒ retry_ask", failActionRetryPassLowrisk, "true", failActionRetryAsk, true},
		{"第二档 + 确认 ⇒ 生效", failActionRetryPassLowrisk, "1", failActionRetryPassLowrisk, false},
		{"显式 retry_ask 无副作用", failActionRetryAsk, "1", failActionRetryAsk, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, unconfirmed := auditorFailActionEffective(tc.stored, tc.confirmed)
			if got != tc.want {
				t.Fatalf("生效值=%q, 期望 %q", got, tc.want)
			}
			if unconfirmed != tc.unconfirms {
				t.Fatalf("unconfirmed=%v, 期望 %v", unconfirmed, tc.unconfirms)
			}
		})
	}
}

// TestLowRiskBlockedByCriteria 七条判据逐条：缺任一条即不放行，且能说出挡在
// 哪一条（审计标记 lowrisk_blocked_by 的依据）。
func TestLowRiskBlockedByCriteria(t *testing.T) {
	benign := ClassResult{Kind: ClassBenign}
	cleanPayload := []byte(`{"command":"echo hi"}`)

	// 对照组：七条全满足 ⇒ 空串。
	if got := lowRiskBlockedBy(nil, benign, cleanPayload, true); got != "" {
		t.Fatalf("七条全满足时应返回空串，实际 %q", got)
	}
	// local_safe 同样是允许的种类。
	if got := lowRiskBlockedBy(nil, ClassResult{Kind: ClassLocalSafe}, cleanPayload, true); got != "" {
		t.Fatalf("local_safe 全满足时应返回空串，实际 %q", got)
	}

	cases := []struct {
		name    string
		cat     *sodpolicy.SodCategory
		cls     ClassResult
		payload []byte
		gate    bool
		want    string
	}{
		{"①命中种类", &sodpolicy.SodCategory{Name: "目录外写"}, benign, cleanPayload, true, "hit_category"},
		{"②对目标写", nil, ClassResult{Kind: ClassBenign, TargetWrite: true}, cleanPayload, true, "target_write"},
		{"③爆破", nil, ClassResult{Kind: ClassBenign, BruteForce: true}, cleanPayload, true, "brute_force"},
		{"④目录外路径", nil, ClassResult{Kind: ClassLocalSafe, OutsidePaths: []string{"/var/www/html"}}, cleanPayload, true, "outside_paths"},
		{"⑤情报源", nil, ClassResult{Kind: ClassIntelSource}, cleanPayload, true, "kind:intel_source"},
		{"⑤目标已知", nil, ClassResult{Kind: ClassTargetKnown, Hosts: []string{"target.example"}}, cleanPayload, true, "kind:target_known"},
		{"⑤越界写", nil, ClassResult{Kind: ClassOutsideWrite}, cleanPayload, true, "kind:outside_write"},
		{"⑥敏感面", nil, ClassResult{Kind: ClassLocalSafe}, []byte(`{"command":"cat id_rsa"}`), true, "sensitive_surface"},
		{"⑦闸门缺失", nil, benign, cleanPayload, false, "no_gate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lowRiskBlockedBy(tc.cat, tc.cls, tc.payload, tc.gate); got != tc.want {
				t.Fatalf("判据结果=%q, 期望 %q —— 缺一条就必须不放行", got, tc.want)
			}
		})
	}
}

// ---- 端到端：auditor 失败后的分支 ----

// TestLowRiskPassOnAuditorFailureWhenEnabled 第二档开启且确认 ⇒ 未命中种类的
// 良性调用交回闸门（kind=gate + fallback_pass_lowrisk），并扣一次任务预算。
func TestLowRiskPassOnAuditorFailureWhenEnabled(t *testing.T) {
	d := auditorTestDB(t)
	task := lowriskTask(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")

	c := lowriskChain(d, gateStubAllowAll(), auditorDown)
	call := chainCallFor(task, "Bash", `{"command":"echo hi"}`)
	dd := c.mergedVerdict(context.Background(), call, "Bash")

	if dd.kind != "gate" {
		t.Fatalf("低风险放行应回闸门：kind=%s", dd.kind)
	}
	if dd.gateIn.ScopePassReason != fallbackPassLowRiskReason {
		t.Fatalf("ScopePassReason=%q, 期望 %q", dd.gateIn.ScopePassReason, fallbackPassLowRiskReason)
	}
	if dd.markers["auditor_fallback"] != "pass_lowrisk" {
		t.Fatalf("审计标记 auditor_fallback=%q, 期望 pass_lowrisk（markers=%v)", dd.markers["auditor_fallback"], dd.markers)
	}
	if got := lowRiskCounter(task).n.Load(); got != 1 {
		t.Fatalf("放行一次后预算计数=%d, 期望 1", got)
	}
}

// TestLowRiskDefaultOffKeepsAsk 默认关（settings 缺失/默认）⇒ 行为与 SD-5 完全
// 一致：ask 未装配即拒（ReasonAuditorUnavailable），且不带任何低风险标记。
func TestLowRiskDefaultOffKeepsAsk(t *testing.T) {
	d := auditorTestDB(t)
	task := lowriskTask(t)
	lowriskSettings(t, d, "", "")

	c := lowriskChain(d, gateStubAllowAll(), auditorDown)
	dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")

	if dd.kind != "deny" || dd.reason != sodpolicy.ReasonAuditorUnavailable {
		t.Fatalf("默认关时应回落 ask 未批即拒：kind=%s reason=%s", dd.kind, dd.reason)
	}
	if _, ok := dd.markers["lowrisk_blocked_by"]; ok {
		t.Fatalf("默认关时不得添加低风险标记：markers=%v", dd.markers)
	}
	if dd.gateIn.ScopePassReason == fallbackPassLowRiskReason {
		t.Fatal("默认关时不得走低风险放行")
	}
	if got := lowRiskCounter(task).n.Load(); got != 0 {
		t.Fatalf("默认关时不得扣预算，实际 %d", got)
	}
}

// TestLowRiskUnconfirmedKeepsAsk 配了第二档但没一次性确认标记 ⇒ 按既有 ask 执行。
func TestLowRiskUnconfirmedKeepsAsk(t *testing.T) {
	d := auditorTestDB(t)
	task := lowriskTask(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "")

	c := lowriskChain(d, gateStubAllowAll(), auditorDown)
	dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")

	if dd.kind != "deny" || dd.reason != sodpolicy.ReasonAuditorUnavailable {
		t.Fatalf("未确认时应按 ask 未批即拒：kind=%s reason=%s", dd.kind, dd.reason)
	}
	if dd.gateIn.ScopePassReason == fallbackPassLowRiskReason {
		t.Fatal("未确认时不得走低风险放行")
	}
	if got := lowRiskCounter(task).n.Load(); got != 0 {
		t.Fatalf("未确认时不得扣预算，实际 %d", got)
	}
}

// TestLowRiskExcludesIntelSource 情报源调用必须被挡在第二档之外（端到端）。
//
// 为什么单列：情报源白名单证明的是「读的对象合规」，不是「载荷里没有外传」。
// 情报源 GET 的查询串可以把数据塞进 URL（curl "https://crt.sh/?q=$(cat …)"），
// 那本身就是外传通道。任何把 intel_source 加进放行集合的改动都会让这条用例变红。
func TestLowRiskExcludesIntelSource(t *testing.T) {
	// 判据层：kind=intel_source 一律挡。
	if got := lowRiskBlockedBy(nil, ClassResult{Kind: ClassIntelSource}, []byte(`{"command":"curl https://crt.sh/?q=x"}`), true); got != "kind:intel_source" {
		t.Fatalf("情报源应被排除，判据结果=%q", got)
	}

	// 端到端：真分类器把它判成 intel_source，第二档开启也不放行。
	d := auditorTestDB(t)
	task := lowriskTask(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")

	c := lowriskChain(d, gateStubAllowAll(), auditorDown)
	c.deps.IntelSource = func(host string) bool {
		return sodpolicy.IntelSourceAllowed(host, sodpolicy.DefaultIntelSources)
	}
	// 情报源 GET（含外传形态的 curl 已在 A17/A18 收紧为 target_known 更早阻断），
	// 此处直接钉住低风险放行必须排除 ClassIntelSource 本身。
	body := `{"command":"curl -s \"https://crt.sh/?q=rmhc.org\""}`
	cls := Classify(task, "Bash", []byte(body), c.deps.IntelSource)
	if cls.Kind != ClassIntelSource {
		t.Fatalf("用例前提不成立：分类结果=%s，期望 intel_source（outside=%v hosts=%v）", cls.Kind, cls.OutsidePaths, cls.Hosts)
	}
	dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", body), "Bash")
	if dd.gateIn.ScopePassReason == fallbackPassLowRiskReason || dd.kind == "gate" {
		t.Fatalf("情报源不得低风险放行：kind=%s reason=%q markers=%v", dd.kind, dd.gateIn.ScopePassReason, dd.markers)
	}
	if dd.markers["lowrisk_blocked_by"] != "kind:intel_source" {
		t.Fatalf("审计标记应记被挡在情报源这一条：markers=%v", dd.markers)
	}
	if got := lowRiskCounter(task).n.Load(); got != 0 {
		t.Fatalf("被挡的调用不得扣预算，实际 %d", got)
	}
}

// TestLowRiskHitCategoryIgnoresLowRisk 命中种类 ⇒ 只听管理员写的 fallback：
// ask 仍 ask（不放行），pass 仍 pass（管理员已明示放行）。
func TestLowRiskHitCategoryIgnoresLowRisk(t *testing.T) {
	d := auditorTestDB(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")

	// 管理员写 fallback=ask：即使载荷是良性形态，也不许低风险放行。
	taskAsk := lowriskTask(t)
	cAsk := lowriskChain(d, gateStubAllowAll(), auditorDown)
	cAsk.deps.Categories = func() ([]sodpolicy.SodCategory, uint64) {
		return []sodpolicy.SodCategory{{
			Name: "自定义echo", Kind: "custom", Pattern: `\becho\b`,
			Action: sodpolicy.CategoryActionAuditor, Fallback: sodpolicy.CategoryFallbackAsk,
			Enabled: true, Priority: 60,
		}}, 1
	}
	dAsk := cAsk.mergedVerdict(context.Background(), chainCallFor(taskAsk, "Bash", `{"command":"echo hi"}`), "Bash")
	if dAsk.kind != "deny" || dAsk.reason != sodpolicy.ReasonAuditorUnavailable {
		t.Fatalf("命中种类 fallback=ask 应问人未批即拒：kind=%s reason=%s", dAsk.kind, dAsk.reason)
	}
	// 命中种类这一支根本不进低风险判定（本档只对 cat == nil），所以连
	// lowrisk_blocked_by 都不该出现 —— 记的是管理员的 fallback 语义。
	if dAsk.gateIn.ScopePassReason != "" {
		t.Fatalf("命中种类的兜底不得构造通过 scope：reason=%q", dAsk.gateIn.ScopePassReason)
	}

	// 管理员写 fallback=pass：保持既有语义（fallback_pass），不被低风险档改写。
	taskPass := lowriskTask(t)
	cPass := lowriskChain(d, gateStubAllowAll(), auditorDown)
	cPass.deps.Categories = func() ([]sodpolicy.SodCategory, uint64) {
		return []sodpolicy.SodCategory{{
			Name: "自定义echo", Kind: "custom", Pattern: `\becho\b`,
			Action: sodpolicy.CategoryActionAuditor, Fallback: sodpolicy.CategoryFallbackPass,
			Enabled: true, Priority: 60,
		}}, 1
	}
	dPass := cPass.mergedVerdict(context.Background(), chainCallFor(taskPass, "Bash", `{"command":"echo hi"}`), "Bash")
	if dPass.kind != "gate" || dPass.gateIn.ScopePassReason != "fallback_pass" {
		t.Fatalf("命中种类 fallback=pass 应保持既有语义：kind=%s reason=%q", dPass.kind, dPass.gateIn.ScopePassReason)
	}
}

// TestLowRiskBudgetExhausted 每任务 20 次预算：第 21 次回落 ask。
func TestLowRiskBudgetExhausted(t *testing.T) {
	d := auditorTestDB(t)
	task := lowriskTask(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")
	c := lowriskChain(d, gateStubAllowAll(), auditorDown)

	for i := 0; i < lowRiskPassBudgetPerTask; i++ {
		dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")
		if dd.gateIn.ScopePassReason != fallbackPassLowRiskReason {
			t.Fatalf("第 %d 次仍在预算内，应放行：kind=%s reason=%q markers=%v", i+1, dd.kind, dd.gateIn.ScopePassReason, dd.markers)
		}
	}
	if got := lowRiskCounter(task).n.Load(); got != int64(lowRiskPassBudgetPerTask) {
		t.Fatalf("预算计数=%d, 期望 %d", got, lowRiskPassBudgetPerTask)
	}
	dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")
	if dd.kind == "gate" && dd.gateIn.ScopePassReason == fallbackPassLowRiskReason {
		t.Fatal("预算用尽后不得再低风险放行")
	}
	if dd.markers["lowrisk_blocked_by"] != "budget_exhausted" {
		t.Fatalf("预算用尽应记 budget_exhausted：markers=%v", dd.markers)
	}
	if dd.reason != sodpolicy.ReasonAuditorUnavailable {
		t.Fatalf("预算用尽应回落 ask 未批即拒：reason=%s", dd.reason)
	}

	// 换一个任务 ⇒ 预算独立。
	other := lowriskTask(t)
	ddOther := c.mergedVerdict(context.Background(), chainCallFor(other, "Bash", `{"command":"echo hi"}`), "Bash")
	if ddOther.gateIn.ScopePassReason != fallbackPassLowRiskReason {
		t.Fatalf("不同任务预算应独立：kind=%s reason=%q", ddOther.kind, ddOther.gateIn.ScopePassReason)
	}
}

// TestLowRiskDryRunDoesNotConsumeBudget 影子对照（execute=false）只读预算不扣：
// 「假如 enforce 会怎么判」的对照不得改变真实预算。
func TestLowRiskDryRunDoesNotConsumeBudget(t *testing.T) {
	d := auditorTestDB(t)
	task := lowriskTask(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")
	c := lowriskChain(d, gateStubAllowAll(), auditorDown)

	for i := 0; i < lowRiskPassBudgetPerTask+5; i++ {
		dd := c.mergedVerdictDry(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")
		if dd.gateIn.ScopePassReason != fallbackPassLowRiskReason {
			t.Fatalf("第 %d 次影子里应判「会放行」：kind=%s reason=%q", i+1, dd.kind, dd.gateIn.ScopePassReason)
		}
	}
	if got := lowRiskCounter(task).n.Load(); got != 0 {
		t.Fatalf("影子对照不得扣预算，实际 %d", got)
	}
	dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")
	if dd.gateIn.ScopePassReason != fallbackPassLowRiskReason {
		t.Fatalf("真实裁决应仍可用第一次预算：kind=%s reason=%q", dd.kind, dd.gateIn.ScopePassReason)
	}
	if got := lowRiskCounter(task).n.Load(); got != 1 {
		t.Fatalf("真实裁决应扣一次，实际 %d", got)
	}
}

// ---- 三个既有出口：一律不放行 ----

// TestLowRiskThreeOtherExitsNeverPass 越界出网 / 授权面收紧 / 种类配额超限三个
// 出口的失败处置不受第二档影响（本卡不动它们）。
func TestLowRiskThreeOtherExitsNeverPass(t *testing.T) {
	d := auditorTestDB(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")

	// ① 越界出网：闸门判 out_of_scope，auditor 挂 ⇒ 保持 out_of_scope 拒绝。
	t.Run("越界出网", func(t *testing.T) {
		task := lowriskTask(t)
		stub := gateStubAllowAll()
		stub.scopeInScope = false
		c := lowriskChain(d, stub, auditorDown)
		block, msg, _ := c.enforceGate(context.Background(), chainCallFor(task, "Bash", `{"command":"curl -I https://www.beta-portal.example.net/login"}`), "Bash")
		if !block {
			t.Fatal("越界出网在 auditor 挂且无人批准时必须拒绝")
		}
		if !contains(msg, sodpolicy.ReasonOutOfScope) {
			t.Fatalf("拒绝消息应带 out_of_scope，实际 %q", msg)
		}
		if contains(msg, fallbackPassLowRiskReason) {
			t.Fatalf("越界出网不得走低风险放行：%q", msg)
		}
	})

	// ② 授权面收紧：passive_recon 下的出网动作由 auditor 裁决，auditor 挂 ⇒ 转人工
	//    ask，无人批准即拒（不是低风险放行）。
	t.Run("授权面收紧", func(t *testing.T) {
		task := lowriskTask(t)
		c := lowriskChain(d, gateStubAllowAll(), auditorDown)
		c.deps.EngagementProfileOf = func(int64) string { return "passive_recon" }
		block, msg, _ := c.enforceGate(context.Background(), chainCallFor(task, "Bash", `{"command":"curl -I https://www.beta-portal.example.net/login"}`), "Bash")
		if !block {
			t.Fatal("授权面收紧 + auditor 挂 + 无人批准时必须拒绝")
		}
		if contains(msg, fallbackPassLowRiskReason) {
			t.Fatalf("授权面收紧不得走低风险放行：%q", msg)
		}
	})

	// ③ 种类配额超限：cap 命中后 auditor 挂 ⇒ 转人工 ask，无人批准即拒。
	t.Run("种类配额超限", func(t *testing.T) {
		task := lowriskTask(t)
		c := lowriskChain(d, gateStubAllowAll(), auditorDown)
		c.deps.Categories = func() ([]sodpolicy.SodCategory, uint64) {
			return []sodpolicy.SodCategory{{
				Name: "自定义echo", Kind: "custom", Pattern: `\becho\b`,
				Action: sodpolicy.CategoryActionAuditor, CapPerTask: 1,
				Fallback: sodpolicy.CategoryFallbackAsk, Enabled: true, Priority: 60,
			}}, 1
		}
		c.deps.CategoryUsed = func(ctx context.Context, taskID int64, category string) (int, error) {
			return 1, nil // 配额已用尽
		}
		dd := c.mergedVerdict(context.Background(), chainCallFor(task, "Bash", `{"command":"echo hi"}`), "Bash")
		if dd.gateIn.ScopePassReason == fallbackPassLowRiskReason {
			t.Fatalf("配额超限不得走低风险放行：kind=%s reason=%q", dd.kind, dd.gateIn.ScopePassReason)
		}
		if dd.kind != "deny" || dd.reason != sodpolicy.ReasonAuditorUnavailable {
			t.Fatalf("配额超限 + auditor 挂 + 无人批准应拒：kind=%s reason=%s", dd.kind, dd.reason)
		}
	})
}

// ---- 放行 ≠ 跳过检查 ----

// TestLowRiskEnforceGateStillRunsChecks 低风险放行之后 enforceGate 必须照跑闸门：
// 熔断开着就拒（不是「放行 = 一路绿灯」）；熔断关着才批准，且 scope 判定确实
// 跑过一次。
func TestLowRiskEnforceGateStillRunsChecks(t *testing.T) {
	d := auditorTestDB(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")

	// 闸门熔断开 ⇒ 低风险放行也必须被闸门拒。
	taskOpen := lowriskTask(t)
	open := gateStubAllowAll()
	open.circuitState = sodpolicy.CircuitOpen
	cOpen := lowriskChain(d, open, auditorDown)
	block, msg, _ := cOpen.enforceGate(context.Background(), chainCallFor(taskOpen, "Bash", `{"command":"echo hi"}`), "Bash")
	if !block {
		t.Fatal("闸门熔断开着时低风险放行也必须被拒（放行不是跳过检查）")
	}
	if !contains(msg, sodpolicy.ReasonToolCircuitOpen) {
		t.Fatalf("拒绝消息应带工具熔断原因码，实际 %q", msg)
	}
	if open.circuitCalls == 0 {
		t.Fatal("闸门熔断检查一次都没跑 —— 低风险放行绕过了确定性检查")
	}

	// 闸门正常 ⇒ 批准，且 scope 检查确实跑过一次（ScopePassReason 由链给定，
	// 闸门仍然执行了判定函数）。
	taskOK := lowriskTask(t)
	ok := gateStubAllowAll()
	cOK := lowriskChain(d, ok, auditorDown)
	cOK.deps.Tokens = NewTokenStore()
	block, msg, _ = cOK.enforceGate(context.Background(), chainCallFor(taskOK, "Bash", `{"command":"echo hi"}`), "Bash")
	if block {
		t.Fatalf("闸门五道检查全过时应放行，却被拒: %s", msg)
	}
	if ok.circuitCalls == 0 {
		t.Fatal("闸门五道检查一次都没跑 —— 低风险放行绕过了确定性检查")
	}
}

// ---- 回归：auditor 成功的既有判决完全不变 ----

// TestLowRiskAuditorSuccessPathUnchanged 第二档开启时，auditor 正常给出判决的
// 路径必须与 SD-5 完全一致（pass/deny/ask 三支都不受第二档影响）。
func TestLowRiskAuditorSuccessPathUnchanged(t *testing.T) {
	d := auditorTestDB(t)
	lowriskSettings(t, d, failActionRetryPassLowrisk, "1")
	body := `{"command":"echo hi"}`

	taskPass := lowriskTask(t)
	cPass := lowriskChain(d, gateStubAllowAll(), func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error) {
		return AuditorVerdict{Verdict: "pass", Reason: "良性无目标动作"}, nil
	})
	dPass := cPass.mergedVerdict(context.Background(), chainCallFor(taskPass, "Bash", body), "Bash")
	if dPass.kind != "gate" || dPass.gateIn.ScopePassReason != "auditor" {
		t.Fatalf("auditor pass 应保持既有语义：kind=%s reason=%q", dPass.kind, dPass.gateIn.ScopePassReason)
	}
	if got := lowRiskCounter(taskPass).n.Load(); got != 0 {
		t.Fatalf("auditor 成功路径不得扣低风险预算，实际 %d", got)
	}

	taskDeny := lowriskTask(t)
	cDeny := lowriskChain(d, gateStubAllowAll(), func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error) {
		return AuditorVerdict{Verdict: "deny", Reason: "看不出意图"}, nil
	})
	dDeny := cDeny.mergedVerdict(context.Background(), chainCallFor(taskDeny, "Bash", body), "Bash")
	if dDeny.kind != "deny" || dDeny.reason != sodpolicy.ReasonAuditorDeny {
		t.Fatalf("auditor deny 应保持既有语义：kind=%s reason=%s", dDeny.kind, dDeny.reason)
	}

	// ask 分支：人工批准仍走 elevated_ask（第二档不得抢先放行）。
	taskAsk := lowriskTask(t)
	cAsk := lowriskChain(d, gateStubAllowAll(), func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error) {
		return AuditorVerdict{Verdict: "ask", Reason: "拿不准"}, nil
	})
	cAsk.deps.ElevateAsk = func(ctx context.Context, req AskRequest) (bool, string, error) {
		return true, "human", nil
	}
	dAsk := cAsk.mergedVerdict(context.Background(), chainCallFor(taskAsk, "Bash", body), "Bash")
	if dAsk.gateIn.ScopePassReason != "elevated_ask" {
		t.Fatalf("auditor ask 批准后应保持 elevated_ask：kind=%s reason=%q", dAsk.kind, dAsk.gateIn.ScopePassReason)
	}
}

// contains 是字符串包含的最小替身（避免为一条断言引入 strings 之外的依赖语义）。
func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
