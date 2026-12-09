package evolution

import (
	"testing"
)

// TestVetoAdapterRegistry 钉住注册表与证据闸：五键卡面序；越注册表拒；缺
// evaluator version 拒（调整④追溯锚）；套件类 adapter 缺 suite 拒。
func TestVetoAdapterRegistry(t *testing.T) {
	keys := AdapterKeys()
	want := []string{"veto", "go_test", "tool_contract", "runtime_metrics", "holdout", "integration"}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("注册表键序应为卡面序: %v", keys)
		}
	}
	if AdapterInRegistry("shadow_review") {
		t.Fatalf("越注册表键应不在册")
	}
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: AdapterVeto, EvaluatorVersion: "ev-1"}); err == nil {
		t.Fatalf("veto 证据缺 suite 标识应拒")
	}
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: AdapterHoldout, EvaluatorVersion: "ev-1"}); err == nil {
		t.Fatalf("holdout 证据缺 suite 标识应拒")
	}
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: AdapterVeto, SuiteID: "s-1"}); err == nil {
		t.Fatalf("证据缺 evaluator version 应拒")
	}
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: "human_review", EvaluatorVersion: "ev-1", SuiteID: "s-1"}); err == nil {
		t.Fatalf("越注册表 adapter 应拒")
	}
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: AdapterGoTest, EvaluatorVersion: "ev-1"}); err != nil {
		t.Fatalf("go_test 证据（套件不适用）应过: %v", err)
	}
}

// TestVetoAdapterEvidence 钉住五 adapter 的确定性证据形态：标识五元组随证据落
// 盘（调整③ CRSI 消费面）；失败明细进 Evidence kv 而非裸布尔。
func TestVetoAdapterEvidence(t *testing.T) {
	// veto：败带 reason 明细+标识齐。
	r, err := (VetoEvaluator{Outcome: VetoOutcome{
		Passed: false, SuiteID: "s-pentest", Reason: "non_inferior 失败",
		RunKey: "r-7", PolicyModel: "glm:m1", HarnessSHA: "h0", ContractVersion: "tc-3",
	}, EvaluatorVersion: "ev-9"}).Evaluate()
	if err != nil || r.Passed {
		t.Fatalf("veto 败证据应可装载: %v", err)
	}
	if r.RunKey != "r-7" || r.PolicyModel != "glm:m1" || r.HarnessSHA != "h0" || r.SuiteID != "s-pentest" || r.ContractVersion != "tc-3" {
		t.Fatalf("veto 证据应带五标识: %+v", r)
	}
	if r.Evidence["reason"] != "non_inferior 失败" {
		t.Fatalf("失败原因应进证据明细: %+v", r.Evidence)
	}
	// go_test / tool_contract / runtime。
	if r, err := (GoTestEvaluator{PackagesPassed: 3, PackagesFailed: 1, RunKey: "r-7", EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || r.Passed || r.Evidence["packages_failed"] != "1" {
		t.Fatalf("go_test 有败应红且计数入证据")
	}
	if r, err := (ToolContractEvaluator{ContractVersion: "", Violations: nil, RunKey: "r-7", EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || r.Passed {
		t.Fatalf("tool contract 缺版本应红")
	}
	if r, err := (RuntimeMetricsEvaluator{Thresholds: map[string]float64{"fp": 0.05, "lat": 2.0}, Observed: map[string]float64{"fp": 0.01, "lat": 3.0}, RunKey: "r-7", EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || r.Passed || r.Evidence["over:lat"] == "" {
		t.Fatalf("runtime 单指标超阈应红且明细入证据: %+v", r.Evidence)
	}
	if r, err := (RuntimeMetricsEvaluator{Thresholds: map[string]float64{"fp": 0.05}, Observed: map[string]float64{"fp": 0.01, "weird": 9.0}, RunKey: "r-7", EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || !r.Passed || r.Evidence["unbounded:weird"] == "" {
		t.Fatalf("无阈观测指标应记 unbounded 且不误判红")
	}
	// holdout：未泛化红；纪律破坏红；全过绿。
	if r, err := (HoldoutEvaluator{SuiteID: "h-1", Generalized: false, HiddenFromProposer: true, EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || r.Passed {
		t.Fatalf("holdout 未泛化应红")
	}
	if r, err := (HoldoutEvaluator{SuiteID: "h-1", Generalized: true, HiddenFromProposer: false, EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || r.Passed || r.Evidence["discipline"] == "" {
		t.Fatalf("holdout 纪律破坏应红且明细载明")
	}
	if r, err := (HoldoutEvaluator{SuiteID: "h-1", Generalized: true, HiddenFromProposer: true, EvaluatorVersion: "ev-9"}).Evaluate(); err != nil || !r.Passed {
		t.Fatalf("holdout 全过应绿: %v", err)
	}
}

// TestVetoRelocationContract 钉住调整①④⑤：Veto 不发布 harness；veto 失败只
// 拦晋升不拦任务执行不触发安全降级；recompute_verified 可追溯且非唯一 promote
// flag。
func TestVetoRelocationContract(t *testing.T) {
	// ⑤：只拦晋升。
	reports := []EvaluatorReport{
		{AdapterKey: AdapterVeto, Passed: false, EvaluatorVersion: "ev-1", SuiteID: "s-1"},
		{AdapterKey: AdapterGoTest, Passed: true, EvaluatorVersion: "ev-1"},
	}
	scope := VetoFailureScopeOf(reports)
	if !scope.BlocksPromotion {
		t.Fatalf("veto 失败应阻止 candidate 晋升")
	}
	if scope.BlocksTaskExecution || scope.TriggersSecurityDegradation {
		t.Fatalf("veto 失败不得阻止任务执行/触发安全降级: %+v", scope)
	}
	green := VetoFailureScopeOf([]EvaluatorReport{{AdapterKey: AdapterVeto, Passed: true, EvaluatorVersion: "ev-1", SuiteID: "s-1"}})
	if green.BlocksPromotion || green.BlocksTaskExecution || green.TriggersSecurityDegradation {
		t.Fatalf("veto 过三面都应宽: %+v", green)
	}
	// ④：可追溯定义。
	if err := ValidRecomputeAttestation(RecomputeAttestation{Verified: true}); err == nil {
		t.Fatalf("recompute_verified=true 双缺应拒（不可追溯）")
	}
	if err := ValidRecomputeAttestation(RecomputeAttestation{EvaluatorVersion: "ev-1", InputsDigest: "d-1", Verified: false}); err != nil {
		t.Fatalf("Verified=false 无需追溯面: %v", err)
	}
	// ①④ 编译面。
	if vetoPublishesHarness {
		t.Fatalf("Veto 不得发布 harness（只返回评测证据）")
	}
	if recomputeAlonePromotes {
		t.Fatalf("recompute_verified 不是唯一 promote flag（晋升走 selector CRSI-12）")
	}
	// 接口面：五 adapter 都实现 EvaluatorAdapter。
	var _ []EvaluatorAdapter = []EvaluatorAdapter{
		VetoEvaluator{}, GoTestEvaluator{}, ToolContractEvaluator{}, RuntimeMetricsEvaluator{}, HoldoutEvaluator{},
	}
	if err := VetoAdapterSelfCheck(); err != nil {
		t.Fatalf("veto adapter 自检: %v", err)
	}
}
