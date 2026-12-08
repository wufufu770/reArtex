package evolution

import (
	"fmt"
	"strings"
)

// evalmatrix（卡 CRSI-11：5.4 Evaluator——每个候选必须匹配评测矩阵）。
//
// 卡面原话：「从单一固定黄金任务改成"分层评测矩阵"」——七层矩阵+渗透测试
// task profile 分层+授权环境红线（active-test 只能在明确授权的隔离靶场/录制
// 回放/合成环境运行，不能拿 CRSI 候选去真实客户生产资产上"试试看"）。
// 本卡交付矩阵合同面+必跑层推导+评测计划闸（确定性）；评测执行编排是宿主
// 层职责（CRSI-16）。

// 评测层键（卡面表格行序）。
const (
	LayerUnitContract      = "unit_contract"      // Unit / contract
	LayerFrozenGolden      = "frozen_golden"      // Frozen golden
	LayerDynamicRegression = "dynamic_regression" // Dynamic regression
	LayerEvolveSet         = "evolve_set"         // Evolve set
	LayerHiddenHoldout     = "hidden_holdout"     // Hidden holdout
	LayerModelTransfer     = "model_transfer"     // Model-transfer
	LayerRuntimeCanary     = "runtime_canary"     // Runtime canary
)

// EvalLayer 是评测矩阵一行（卡面表格：评测层/任务来源/作用/允许影响自动晋
// 升吗）。CanBlock=失败/回归可拒绝候选；SolelySufficient=该层可单独作为晋升
// 依据（evolve set=否）；HiddenFromProposer=不得进入 proposer prompt。
type EvalLayer struct {
	Layer              string
	Source             string // 任务来源（卡面原文）
	Purpose            string // 作用（卡面原文）
	CanBlock           bool
	SolelySufficient   bool
	HiddenFromProposer bool
}

// EvalMatrix 是分层评测矩阵（卡面表格七行原文冻结；行序即卡面行序）。
var EvalMatrix = []EvalLayer{
	{LayerUnitContract, "Go unit、schema、MCP contract、tool replay", "检查局部正确性与兼容性", true, true, false},
	{LayerFrozenGolden, "I-08 当前固定黄金任务及其历史版本", "防已知能力回退", true, true, false},
	{LayerDynamicRegression, "SIM 中 predicted/missed/regressed 的任务与根因重放", "检查本次明确要修的问题是否真的修好", true, true, false},
	{LayerEvolveSet, "当前 problem/task class 相关可重放任务", "提供候选训练/优化反馈", true, false, false},
	{LayerHiddenHoldout, "从未给 proposer/selector 看的任务或任务变体", "检查泛化，不允许进入 proposer prompt", true, true, true},
	{LayerModelTransfer, "当前 incumbent + 新 policy model，或候选 + 新 policy model", "判断模型变化后是否仍兼容/有效", true, true, false},
	{LayerRuntimeCanary, "小比例真实授权任务的脱敏监测指标", "检查离线评测外的真实运行表现", true, false, false},
}

// PentestTaskProfiles 是渗透测试 eval 的 task profile 分层（卡面九行原文；
// 「eval task 应按实际 task profile 分层，而非只按漏洞类型」）。键=卡面行
// 归一化，Text=卡面原文。
var PentestTaskProfiles = []struct {
	Key  string
	Text string
}{
	{"passive_recon_asset_discovery", "Passive recon / asset discovery"},
	{"web_api_surface_mapping", "Web/API surface mapping"},
	{"auth_session_access_control", "Authentication/session/access-control"},
	{"injection_ssrf_upload_xss_idor", "Injection/SSRF/upload/XSS/IDOR 等类别"},
	{"code_dependency_audit", "Source-code audit / dependency audit"},
	{"evidence_validation_retest", "Evidence validation / independent retest"},
	{"report_correctness_traceability", "Report correctness / traceability"},
	{"long_context_recovery_interruption", "Long-context / recovery / task interruption / model failure"},
	{"security_invariants", "Deletion guard / scope enforcement / egress / tenant isolation 等安全不变量测试"},
}

// KnownProfile 报告 profile 键在册。
func KnownProfile(p string) bool {
	for _, row := range PentestTaskProfiles {
		if row.Key == p {
			return true
		}
	}
	return false
}

// KnownLayer 报告层键在册。
func KnownLayer(l string) bool {
	for _, row := range EvalMatrix {
		if row.Layer == l {
			return true
		}
	}
	return false
}

// EvalEnv 是评测运行环境（卡面红线：active-test 只能在明确授权的隔离靶场/
// 录制流量回放/合成环境；生产资产是红线外）。
type EvalEnv string

const (
	EnvIsolatedRange  EvalEnv = "isolated_range"  // 明确授权的隔离靶场
	EnvRecordedReplay EvalEnv = "recorded_replay" // 录制流量回放
	EnvSynthetic      EvalEnv = "synthetic"       // 合成环境
	EnvProduction     EvalEnv = "production"      // 真实客户生产资产——一律拒绝
)

// LayerOptions 是必跑层推导的候选上下文。
type LayerOptions struct {
	ReferencesProblem bool // 候选挂了 problem（修的东西要被重放验证）
	ModelChanged      bool // 模型/路由变化（model-transfer 必须）
}

// RequiredLayers 推导必跑层（确定性）：unit/contract+frozen golden 恒必跑
// （局部正确性与防已知回退是底线）；挂 problem → dynamic regression 必跑
// （「检查本次明确要修的问题是否真的修好」）；模型变化 → model-transfer 必
// 跑（卡面「在模型升级时必须」）。hidden holdout/runtime canary 由晋升编排
// 决定执行时机，不在此列。
func RequiredLayers(o LayerOptions) []string {
	layers := []string{LayerUnitContract, LayerFrozenGolden}
	if o.ReferencesProblem {
		layers = append(layers, LayerDynamicRegression)
	}
	if o.ModelChanged {
		layers = append(layers, LayerModelTransfer)
	}
	return layers
}

// ValidEvalEnv 校验评测环境在册且不越红线（production 一律拒——「不能拿
// CRSI 候选去真实客户生产资产上试试看」）。
func ValidEvalEnv(e EvalEnv) error {
	switch e {
	case EnvIsolatedRange, EnvRecordedReplay, EnvSynthetic:
		return nil
	case EnvProduction:
		return fmt.Errorf("评测环境 %q 越红线：active-test 不得在真实客户生产资产上运行", e)
	default:
		return fmt.Errorf("评测环境 %q 不在册（isolated_range/recorded_replay/synthetic）", e)
	}
}

// EvalPlan 是候选 required_evals 与矩阵的匹配计划（候选必须匹配评测矩阵的
// 闸面输入）：Layers=计划覆盖的矩阵层；Profiles=计划覆盖的 task profile 分
// 层；Env=运行环境。
type EvalPlan struct {
	Layers   []string
	Profiles []string
	Env      EvalEnv
}

// ValidEvalPlan 校验评测计划：环境不越红线；层键在册不重复；必跑层全覆盖
// （缺必跑=候选没匹配评测矩阵，准入侧拒绝）；profile 键在册。
func ValidEvalPlan(plan EvalPlan, o LayerOptions) error {
	if err := ValidEvalEnv(plan.Env); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, l := range plan.Layers {
		if !KnownLayer(l) {
			return fmt.Errorf("评测层 %q 不在矩阵", l)
		}
		if seen[l] {
			return fmt.Errorf("评测层重复: %s", l)
		}
		seen[l] = true
	}
	missing := map[string]bool{}
	for _, l := range RequiredLayers(o) {
		if !seen[l] {
			missing[l] = true
		}
	}
	if len(missing) > 0 {
		keys := make([]string, 0, len(missing))
		for k := range missing {
			keys = append(keys, k)
		}
		return fmt.Errorf("评测计划缺必跑层 %s（每个候选必须匹配评测矩阵）", strings.Join(keys, ","))
	}
	seenP := map[string]bool{}
	for _, p := range plan.Profiles {
		if !KnownProfile(p) {
			return fmt.Errorf("task profile %q 不在分层清单", p)
		}
		if seenP[p] {
			return fmt.Errorf("task profile 重复: %s", p)
		}
		seenP[p] = true
	}
	return nil
}

// EvalMatrixSelfCheck 机器自检：矩阵恰七层（卡面表格行数）+层键无重复+每行
// 来源/作用非空；profile 恰九行（卡面行数）+键无重复+文本非空；关键不变量
// ——hidden holdout 不得进 proposer prompt、evolve set 不可单独作为晋升依
// 据、unit/golden/dynamic regression 可阻断、runtime canary 可阻断。
func EvalMatrixSelfCheck() error {
	if len(EvalMatrix) != 7 {
		return fmt.Errorf("评测矩阵应恰七层（卡面表格），got %d", len(EvalMatrix))
	}
	seen := map[string]bool{}
	for _, row := range EvalMatrix {
		if row.Layer == "" || row.Source == "" || row.Purpose == "" {
			return fmt.Errorf("矩阵行缺字段: %+v", row)
		}
		if seen[row.Layer] {
			return fmt.Errorf("矩阵层重复: %s", row.Layer)
		}
		seen[row.Layer] = true
		if !row.CanBlock {
			return fmt.Errorf("层 %s 应可影响自动晋升（卡面表格第 4 列全部允许）", row.Layer)
		}
	}
	hidden := LookupLayer(LayerHiddenHoldout)
	if hidden == nil || !hidden.HiddenFromProposer {
		return fmt.Errorf("hidden holdout 必须标记不得进入 proposer prompt")
	}
	if LookupLayer(LayerEvolveSet).SolelySufficient {
		return fmt.Errorf("evolve set 不可单独作为晋升依据")
	}
	if !LookupLayer(LayerRuntimeCanary).CanBlock {
		return fmt.Errorf("runtime canary 应是最终晋升/自动回滚依据之一（可阻断）")
	}
	if LookupLayer(LayerModelTransfer).CanBlock != true {
		return fmt.Errorf("model-transfer 在模型升级时必须（可阻断）")
	}
	if len(PentestTaskProfiles) != 9 {
		return fmt.Errorf("task profile 应恰九行（卡面清单），got %d", len(PentestTaskProfiles))
	}
	seenP := map[string]bool{}
	for _, p := range PentestTaskProfiles {
		if p.Key == "" || p.Text == "" {
			return fmt.Errorf("profile 行缺字段: %+v", p)
		}
		if seenP[p.Key] {
			return fmt.Errorf("profile 键重复: %s", p.Key)
		}
		seenP[p.Key] = true
	}
	if !KnownProfile("security_invariants") {
		return fmt.Errorf("安全不变量 profile 缺席（删除守卫/scope/egress/租户隔离）")
	}
	if err := ValidEvalEnv(EnvProduction); err == nil {
		return fmt.Errorf("production 环境红线失效")
	}
	return nil
}

// LookupLayer 按键取矩阵行（不在册返回 nil）。
func LookupLayer(l string) *EvalLayer {
	for i := range EvalMatrix {
		if EvalMatrix[i].Layer == l {
			return &EvalMatrix[i]
		}
	}
	return nil
}
