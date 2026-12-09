package evolution

import (
	"fmt"
	"strings"
)

// vetoadapter（卡 CRSI-17：6.2 I-06 保留 Veto，但重新定位）。
//
// 卡面保留清单对账（现状盘点）：server/veto_client.go、server/veto_export.go、
// db veto_runs（schema_veto.sql）、reartex_pentest_v1 确定性 rubric、paired
// comparison、full recompute、Go/Python 规范 JSON+HMAC 测试向量全部原样保留
// ——本卡零删改（执行约束#4）。调整面落点：
//   ① Veto 只负责返回评测证据，不直接发布 harness（编译面钉死 vetoPublishesHarness）。
//   ② 五个 evaluator adapters：VetoEvaluator/GoTestEvaluator/ToolContractEvaluator/
//      RuntimeMetricsEvaluator/HoldoutEvaluator =本文件注册表+确定性证据装配；
//      server 侧真实接线（VetoEvaluator 包 server/veto_client.go 影子重算）是
//      宿主编排面随 CRSI-30（差异登记）。
//   ③ 标识面两处：server.VetoResult 本卡加 run/model/harness/suite/contract 五
//      字段（omitempty 加法兼容）；CRSI 消费面=EvaluatorReport 同五标识。
//   ④ recompute_verified=「本次评测输入已按当前 evaluator version 全量重算并可
//      追溯」=证据事实（RecomputeAttestation），不是唯一 promote flag。
//   ⑤ Veto 失败只阻止 candidate 晋升；不阻止正常任务执行，不触发安全降级
//      （VetoFailureScope 机器面）。

// AdapterKey evaluator adapter 键（CRSI-17 五键卡面逐字顺序 + CRSI-30 Phase-3⑥
// 补 integration evaluator）。
const (
	AdapterVeto           = "veto"
	AdapterGoTest         = "go_test"
	AdapterToolContract   = "tool_contract"
	AdapterRuntimeMetrics = "runtime_metrics"
	AdapterHoldout        = "holdout"
	AdapterIntegration    = "integration"
)

// AdapterKeys 注册表权威序：CRSI-17 五键在前，CRSI-30 integration 补位末尾。
func AdapterKeys() []string {
	return []string{AdapterVeto, AdapterGoTest, AdapterToolContract, AdapterRuntimeMetrics, AdapterHoldout, AdapterIntegration}
}

// AdapterInRegistry 报告 adapter 键在册。
func AdapterInRegistry(key string) bool {
	for _, k := range AdapterKeys() {
		if k == key {
			return true
		}
	}
	return false
}

// vetoPublishesHarness 调整①编译面钉死：Veto 只返回评测证据，不直接发布
// harness（发布走 selector+canary CRSI-12/16）。恒 false，SelfCheck 钉住。
const vetoPublishesHarness = false

// EvaluatorReport 是一份评测证据（调整③：标识+明细，不是裸布尔）。
type EvaluatorReport struct {
	AdapterKey       string            `json:"adapter"`
	Passed           bool              `json:"passed"`
	EvaluatorVersion string            `json:"evaluator_version"` // 调整④追溯锚
	RunKey           string            `json:"run_id,omitempty"`
	PolicyModel      string            `json:"policy_model,omitempty"`
	HarnessSHA       string            `json:"harness_sha,omitempty"`
	SuiteID          string            `json:"suite_id,omitempty"`
	ContractVersion  string            `json:"contract_version,omitempty"`
	Evidence         map[string]string `json:"evidence,omitempty"` // kv 明细（失败原因/计数），非布尔
}

// ValidEvaluatorReport 证据闸：adapter 在册；evaluator version 必填（调整④
// 「按当前 evaluator version」——没有版本谈不上重算可追溯）；套件类 adapter
// （veto/holdout）必须带 suite 标识。
func ValidEvaluatorReport(r EvaluatorReport) error {
	if !AdapterInRegistry(r.AdapterKey) {
		return fmt.Errorf("adapter %q 不在注册表", r.AdapterKey)
	}
	if strings.TrimSpace(r.EvaluatorVersion) == "" {
		return fmt.Errorf("evaluator version 必填（重算可追溯锚）")
	}
	if (r.AdapterKey == AdapterVeto || r.AdapterKey == AdapterHoldout) && strings.TrimSpace(r.SuiteID) == "" {
		return fmt.Errorf("adapter %s 证据必须带 suite 标识", r.AdapterKey)
	}
	return nil
}

// VetoFailureScope 是 veto 证据对系统各面的作用范围（调整⑤机器面）：失败只阻
// 止 candidate 晋升；不阻止正常任务执行；不触发安全降级。
type VetoFailureScope struct {
	BlocksPromotion             bool `json:"blocks_promotion"`
	BlocksTaskExecution         bool `json:"blocks_task_execution"`
	TriggersSecurityDegradation bool `json:"triggers_security_degradation"`
}

// VetoFailureScopeOf 由证据集推出阻断范围：任一 veto 证据未过 ⇒ 只拦晋升两宽。
func VetoFailureScopeOf(reports []EvaluatorReport) VetoFailureScope {
	out := VetoFailureScope{BlocksTaskExecution: false, TriggersSecurityDegradation: false}
	for _, r := range reports {
		if r.AdapterKey == AdapterVeto && !r.Passed {
			out.BlocksPromotion = true
		}
	}
	return out
}

// RecomputeAttestation 把 recompute_verified 钉成卡面定义：「本次评测输入已按
// 当前 evaluator version 全量重算并可追溯」——Verified=true 的前提是版本与全
// 量输入摘要双在案（可追溯）；它只是证据事实，不单独构成晋升 flag（晋升必须
// 走 selector CRSI-12 多目标+硬条件）。
type RecomputeAttestation struct {
	EvaluatorVersion string `json:"evaluator_version"`
	InputsDigest     string `json:"inputs_digest"` // 全量输入摘要（可追溯）
	Verified         bool   `json:"recompute_verified"`
}

// ValidRecomputeAttestation：Verified=true 必须 version+digest 双在案。
func ValidRecomputeAttestation(a RecomputeAttestation) error {
	if !a.Verified {
		return nil
	}
	if strings.TrimSpace(a.EvaluatorVersion) == "" || strings.TrimSpace(a.InputsDigest) == "" {
		return fmt.Errorf("recompute_verified=true 应可追溯：evaluator version 与全量输入摘要双在案")
	}
	return nil
}

// recomputeAlonePromotes 调整④反面编译面钉死：仅凭 recompute_verified 不得晋
// 升（promote flag 由 selector 产出，CRSI-12）。恒 false，SelfCheck 钉住。
const recomputeAlonePromotes = false

// EvaluatorAdapter 调整②合同面：只产证据（EvaluatorReport），不发布 harness、
// 不改任何状态（调整①对全部 adapter 一致适用）。
type EvaluatorAdapter interface {
	Key() string
	Evaluate() (EvaluatorReport, error)
}

// VetoOutcome 是 Veto 证据来源值对象（宿主侧由 server.VetoResult 适配——真实
// 接线随 CRSI-30）。
type VetoOutcome struct {
	Passed          bool
	SuiteID         string
	Reason          string
	RunKey          string
	PolicyModel     string
	HarnessSHA      string
	ContractVersion string
}

// VetoEvaluator 适配 Veto 评测（reartex_pentest_v1/paired comparison/full
// recompute 语义原样保留在 server/veto_client.go，本面只收证据）。
type VetoEvaluator struct {
	Outcome          VetoOutcome
	EvaluatorVersion string
}

func (e VetoEvaluator) Key() string { return AdapterVeto }

func (e VetoEvaluator) Evaluate() (EvaluatorReport, error) {
	ev := map[string]string{}
	if !e.Outcome.Passed && strings.TrimSpace(e.Outcome.Reason) != "" {
		ev["reason"] = e.Outcome.Reason
	}
	r := EvaluatorReport{
		AdapterKey:       e.Key(),
		Passed:           e.Outcome.Passed,
		EvaluatorVersion: e.EvaluatorVersion,
		RunKey:           e.Outcome.RunKey,
		PolicyModel:      e.Outcome.PolicyModel,
		HarnessSHA:       e.Outcome.HarnessSHA,
		SuiteID:          e.Outcome.SuiteID,
		ContractVersion:  e.Outcome.ContractVersion,
		Evidence:         ev,
	}
	return r, ValidEvaluatorReport(r)
}

// GoTestEvaluator 适配 go test 局部正确性证据（CRSI-11 unit_contract 层）。
type GoTestEvaluator struct {
	PackagesPassed   int
	PackagesFailed   int
	RunKey           string
	HarnessSHA       string
	EvaluatorVersion string
}

func (e GoTestEvaluator) Key() string { return AdapterGoTest }

func (e GoTestEvaluator) Evaluate() (EvaluatorReport, error) {
	r := EvaluatorReport{
		AdapterKey:       e.Key(),
		Passed:           e.PackagesFailed == 0 && e.PackagesPassed > 0,
		EvaluatorVersion: e.EvaluatorVersion,
		RunKey:           e.RunKey,
		HarnessSHA:       e.HarnessSHA,
		Evidence: map[string]string{
			"packages_passed": fmt.Sprintf("%d", e.PackagesPassed),
			"packages_failed": fmt.Sprintf("%d", e.PackagesFailed),
		},
	}
	return r, ValidEvaluatorReport(r)
}

// IntegrationEvaluator 适配集成测试证据（卡 CRSI-30 Phase-3⑥「接入
// tool-contract、integration、unit、runtime evaluator」补位——跨组件集成套件
// 全过才绿；套件计数入 evidence）。
type IntegrationEvaluator struct {
	SuitesPassed     int
	SuitesFailed     int
	RunKey           string
	HarnessSHA       string
	EvaluatorVersion string
}

func (e IntegrationEvaluator) Key() string { return AdapterIntegration }

func (e IntegrationEvaluator) Evaluate() (EvaluatorReport, error) {
	r := EvaluatorReport{
		AdapterKey:       e.Key(),
		Passed:           e.SuitesFailed == 0 && e.SuitesPassed > 0,
		EvaluatorVersion: e.EvaluatorVersion,
		RunKey:           e.RunKey,
		HarnessSHA:       e.HarnessSHA,
		Evidence: map[string]string{
			"suites_passed": fmt.Sprintf("%d", e.SuitesPassed),
			"suites_failed": fmt.Sprintf("%d", e.SuitesFailed),
		},
	}
	return r, ValidEvaluatorReport(r)
}

// ToolContractEvaluator 适配 MCP tool contract 兼容性证据。
type ToolContractEvaluator struct {
	ContractVersion  string
	Violations       []string
	RunKey           string
	HarnessSHA       string
	EvaluatorVersion string
}

func (e ToolContractEvaluator) Key() string { return AdapterToolContract }

func (e ToolContractEvaluator) Evaluate() (EvaluatorReport, error) {
	r := EvaluatorReport{
		AdapterKey:       e.Key(),
		Passed:           strings.TrimSpace(e.ContractVersion) != "" && len(e.Violations) == 0,
		EvaluatorVersion: e.EvaluatorVersion,
		RunKey:           e.RunKey,
		HarnessSHA:       e.HarnessSHA,
		ContractVersion:  e.ContractVersion,
		Evidence:         map[string]string{"violations": fmt.Sprintf("%d", len(e.Violations))},
	}
	return r, ValidEvaluatorReport(r)
}

// RuntimeMetricsEvaluator 适配运行时监测指标证据（CRSI-11 runtime_canary 层的
// 脱敏指标面）：每个带阈值的观测指标都须在阈内。
type RuntimeMetricsEvaluator struct {
	Thresholds       map[string]float64 // 上界阈值
	Observed         map[string]float64
	RunKey           string
	PolicyModel      string
	EvaluatorVersion string
}

func (e RuntimeMetricsEvaluator) Key() string { return AdapterRuntimeMetrics }

func (e RuntimeMetricsEvaluator) Evaluate() (EvaluatorReport, error) {
	ev := map[string]string{}
	passed := len(e.Observed) > 0
	for k, v := range e.Observed {
		th, ok := e.Thresholds[k]
		if !ok {
			ev["unbounded:"+k] = fmt.Sprintf("%v", v)
			continue
		}
		if v > th {
			passed = false
			ev["over:"+k] = fmt.Sprintf("%v>%v", v, th)
		}
	}
	r := EvaluatorReport{
		AdapterKey:       e.Key(),
		Passed:           passed,
		EvaluatorVersion: e.EvaluatorVersion,
		RunKey:           e.RunKey,
		PolicyModel:      e.PolicyModel,
		Evidence:         ev,
	}
	return r, ValidEvaluatorReport(r)
}

// HoldoutEvaluator 适配隐藏 holdout 证据（CRSI-11 hidden_holdout 层）：泛化通
// 过且 holdout 纪律（不允许进入 proposer prompt）被维持才算过。
type HoldoutEvaluator struct {
	SuiteID            string
	RunKey             string
	PolicyModel        string
	Generalized        bool
	HiddenFromProposer bool
	EvaluatorVersion   string
}

func (e HoldoutEvaluator) Key() string { return AdapterHoldout }

func (e HoldoutEvaluator) Evaluate() (EvaluatorReport, error) {
	ev := map[string]string{}
	if !e.HiddenFromProposer {
		ev["discipline"] = "holdout 必须保持对 proposer 隐藏（CRSI-11）"
	}
	r := EvaluatorReport{
		AdapterKey:       e.Key(),
		Passed:           e.Generalized && e.HiddenFromProposer,
		EvaluatorVersion: e.EvaluatorVersion,
		RunKey:           e.RunKey,
		PolicyModel:      e.PolicyModel,
		SuiteID:          e.SuiteID,
		Evidence:         ev,
	}
	return r, ValidEvaluatorReport(r)
}

// VetoAdapterSelfCheck 机器自检：调整①④⑤编译面+证据闸+五 adapter 确定性形态。
func VetoAdapterSelfCheck() error {
	if vetoPublishesHarness {
		return fmt.Errorf("调整①失效：Veto 不得发布 harness")
	}
	if recomputeAlonePromotes {
		return fmt.Errorf("调整④失效：recompute_verified 不是唯一 promote flag")
	}
	keys := AdapterKeys()
	want := []string{AdapterVeto, AdapterGoTest, AdapterToolContract, AdapterRuntimeMetrics, AdapterHoldout, AdapterIntegration}
	for i := range want {
		if keys[i] != want[i] {
			return fmt.Errorf("注册表键序漂移: %v", keys)
		}
	}
	if AdapterInRegistry("shadow_review") {
		return fmt.Errorf("越注册表键不应在册")
	}
	// 调整⑤：veto 败只拦晋升。
	fail := []EvaluatorReport{{AdapterKey: AdapterVeto, Passed: false, EvaluatorVersion: "ev-1", SuiteID: "s-1"}}
	scope := VetoFailureScopeOf(fail)
	if !scope.BlocksPromotion || scope.BlocksTaskExecution || scope.TriggersSecurityDegradation {
		return fmt.Errorf("调整⑤失效：veto 失败应只阻止晋升: %+v", scope)
	}
	pass := []EvaluatorReport{{AdapterKey: AdapterVeto, Passed: true, EvaluatorVersion: "ev-1", SuiteID: "s-1"}}
	if VetoFailureScopeOf(pass).BlocksPromotion {
		return fmt.Errorf("veto 过不应阻止晋升")
	}
	// 证据闸。
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: AdapterVeto, EvaluatorVersion: "ev-1"}); err == nil {
		return fmt.Errorf("veto 证据缺 suite 应拒")
	}
	if err := ValidEvaluatorReport(EvaluatorReport{AdapterKey: AdapterVeto, SuiteID: "s-1"}); err == nil {
		return fmt.Errorf("证据缺 evaluator version 应拒")
	}
	// 调整④可追溯。
	if err := ValidRecomputeAttestation(RecomputeAttestation{Verified: true, EvaluatorVersion: "ev-1"}); err == nil {
		return fmt.Errorf("recompute_verified=true 缺全量输入摘要应拒")
	}
	if err := ValidRecomputeAttestation(RecomputeAttestation{Verified: true, InputsDigest: "d-1"}); err == nil {
		return fmt.Errorf("recompute_verified=true 缺 evaluator version 应拒")
	}
	if err := ValidRecomputeAttestation(RecomputeAttestation{Verified: true, EvaluatorVersion: "ev-1", InputsDigest: "d-1"}); err != nil {
		return fmt.Errorf("双在案 attest 应过: %v", err)
	}
	// 五 adapter 确定性形态。
	if r, err := (GoTestEvaluator{PackagesPassed: 2, PackagesFailed: 0, EvaluatorVersion: "ev-1"}).Evaluate(); err != nil || !r.Passed {
		return fmt.Errorf("go_test 全过应绿: %v", err)
	}
	if r, err := (GoTestEvaluator{PackagesPassed: 2, PackagesFailed: 1, EvaluatorVersion: "ev-1"}).Evaluate(); err != nil || r.Passed || r.Evidence["packages_failed"] != "1" {
		return fmt.Errorf("go_test 有败应红且计数入证据")
	}
	if r, err := (ToolContractEvaluator{ContractVersion: "tc-3", Violations: []string{"tool added"}, EvaluatorVersion: "ev-1"}).Evaluate(); err != nil || r.Passed {
		return fmt.Errorf("tool contract 有违例应红")
	}
	if r, err := (RuntimeMetricsEvaluator{Thresholds: map[string]float64{"fp": 0.05}, Observed: map[string]float64{"fp": 0.2}, EvaluatorVersion: "ev-1"}).Evaluate(); err != nil || r.Passed || r.Evidence["over:fp"] == "" {
		return fmt.Errorf("runtime 超阈应红且越阈明细入证据")
	}
	if r, err := (HoldoutEvaluator{SuiteID: "h-1", Generalized: true, HiddenFromProposer: false, EvaluatorVersion: "ev-1"}).Evaluate(); err != nil || r.Passed {
		return fmt.Errorf("holdout 纪律破坏应红（HiddenFromProposer 必须维持）")
	}
	return nil
}
