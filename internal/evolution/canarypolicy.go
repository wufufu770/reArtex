package evolution

import (
	"fmt"
	"strings"
)

// canarypolicy（卡 CRSI-22：7.1 不再把「3 次真实运行」当成普遍回滚条件）。
//
// 卡面对账（现状盘点）：固定「连续 3 次全过」旧面原在 server/golden_suite.go
// （golden 层自己的晋升规则；该面 0.18.12 起随黄金集移出本仓、由外置测评器仓承接）；「3 次真实运行」作为普遍回滚条件
// 的面=本卡以动态观察窗替代（golden 层规则不动=差异登记）。七条建议逐条机
// 器化：①静态检查+完整自动测试+动态 regression+hidden holdout 先行
// （PreCanaryGates 四闸）；②低比例 Canary 只在授权可审计普通任务观察
// （Ratio 上界量化）；③按 task class/difficulty/execution depth/policy model
// 四维分层统计（CanaryStratum）；④达到最小样本量才做序贯检查，低样本或不确
// 定留在 Canary 不自动扩大（Stay）；⑤硬安全不变量失败立即回滚不等样本量
// （R1 优先级最高）；⑥质量超噪声带持续下降回滚（R3）；⑦成本上涨但质量提升
// 不足以抵偿时 pruner 退役候选（R4）。晋升判断不在本面（selector CRSI-12+
// 晋升编排 CRSI-16 承载=差异登记）。

// MaxCanaryRatio 量化「低比例」：canary 观测窗口占比上界（调阈值=语义变更须
// 评审注释载明）。
const MaxCanaryRatio = 0.20

// CanaryPolicy 是动态观察窗参数（替代固定三次）。
type CanaryPolicy struct {
	Ratio      float64 `json:"ratio"`       // 低比例观测窗 ∈ (0, MaxCanaryRatio]
	MinSamples int     `json:"min_samples"` // 序贯检查最小样本量（分层合计）
	NoiseBand  float64 `json:"noise_band"`  // 质量/成本噪声带（CRSI-12 同语义）
}

// ValidCanaryPolicy：ratio 低比例在册、样本量正、噪声带非负。
func ValidCanaryPolicy(p CanaryPolicy) error {
	if p.Ratio <= 0 || p.Ratio > MaxCanaryRatio {
		return fmt.Errorf("canary ratio 应在 (0,%v]（低比例观察）: %v", MaxCanaryRatio, p.Ratio)
	}
	if p.MinSamples < 1 {
		return fmt.Errorf("最小样本量应 ≥1（固定三次废弃，样本量按策略设定）")
	}
	if p.NoiseBand < 0 {
		return fmt.Errorf("噪声带应非负")
	}
	return nil
}

// PreCanaryGates 是进 canary 前的四闸（卡面①：静态检查、完整自动测试、动态
// regression、hidden holdout——全过才进低比例观察窗）。
type PreCanaryGates struct {
	StaticChecks      bool `json:"static_checks"`      // 静态检查
	FullAutoTests     bool `json:"full_auto_tests"`    // 完整自动测试
	DynamicRegression bool `json:"dynamic_regression"` // 动态 regression（CRSI-18 evals/dynamic）
	HiddenHoldout     bool `json:"hidden_holdout"`     // hidden holdout（CRSI-18 evals/holdout）
}

// PreCanaryReady 四闸全过才可进 canary（任一缺=不许进观察窗）。
func PreCanaryReady(g PreCanaryGates) error {
	if !g.StaticChecks {
		return fmt.Errorf("静态检查未过不得进 canary")
	}
	if !g.FullAutoTests {
		return fmt.Errorf("完整自动测试未过不得进 canary")
	}
	if !g.DynamicRegression {
		return fmt.Errorf("动态 regression 未过不得进 canary")
	}
	if !g.HiddenHoldout {
		return fmt.Errorf("hidden holdout 未过不得进 canary")
	}
	return nil
}

// CanaryStratum 是一个分层的观察统计（卡面③：task class/difficulty/execution
// depth/policy model 四维）。QualityDelta 相对 incumbent（负=下降）；CostRatio
// 相对 incumbent（>1=成本上涨）；SafetyInvariantFail=任一硬安全不变量失败。
type CanaryStratum struct {
	TaskClass           string  `json:"task_class"`
	Difficulty          string  `json:"difficulty"`
	Depth               string  `json:"execution_depth"`
	PolicyModel         string  `json:"policy_model"`
	Samples             int     `json:"samples"`
	Successes           int     `json:"successes"`
	QualityDelta        float64 `json:"quality_delta"`
	CostRatio           float64 `json:"cost_ratio"`
	SafetyInvariantFail bool    `json:"safety_invariant_fail"`
}

// CanaryDecision 动作三态（晋升不在本面——stay=继续留在 canary 观察）。
const (
	CanaryStay     = "stay"     // 继续观察（样本不足/指标确定前不自动扩大）
	CanaryRollback = "rollback" // 立即回滚（硬安全失败/质量超带下降）
	CanaryPrune    = "prune"    // pruner 退役候选（成本不抵质量）
)

// CanaryDecision 是观察窗序贯检查结论。
type CanaryDecision struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// EvaluateCanaryWindow 确定性序贯检查（规则按卡面⑤⑥⑦优先级）：
// R1 任一分层硬安全不变量失败 → 立即回滚（不等样本量）；
// R2 合计样本 < MinSamples → stay（低样本留在 Canary 不自动扩大）；
// R3 任一非空分层质量下降超噪声带 → 回滚（持续下降=窗口内分层统计已累积）；
// R4 任一非空分层成本上涨且质量提升不足以抵偿（QualityDelta < NoiseBand）
// → pruner 退役；
// R5 其余 → stay 继续观察（晋升由 selector+晋升编排决定，不在本面）。
func EvaluateCanaryWindow(p CanaryPolicy, strata []CanaryStratum) CanaryDecision {
	total := 0
	for _, s := range strata {
		if s.SafetyInvariantFail {
			return CanaryDecision{Action: CanaryRollback, Reason: "硬安全不变量失败立即回滚（不等待样本量）"}
		}
		total += s.Samples
	}
	if total < p.MinSamples {
		return CanaryDecision{Action: CanaryStay, Reason: "样本不足继续留在 canary（不自动扩大）"}
	}
	for _, s := range strata {
		if s.Samples > 0 && s.QualityDelta < -p.NoiseBand {
			return CanaryDecision{Action: CanaryRollback, Reason: "质量下降超噪声带回滚（分层 " + s.TaskClass + "/" + s.Difficulty + "）"}
		}
	}
	for _, s := range strata {
		if s.Samples > 0 && s.CostRatio > 1 && s.QualityDelta < p.NoiseBand {
			return CanaryDecision{Action: CanaryPrune, Reason: "成本上涨但质量提升不足以抵偿，pruner 退役候选（分层 " + s.TaskClass + "/" + s.PolicyModel + "）"}
		}
	}
	return CanaryDecision{Action: CanaryStay, Reason: "观察窗内指标确定且无回滚/退役信号，继续观察（晋升判断随晋升编排）"}
}

// CanaryPolicySelfCheck 机器自检：固定三次废弃面（策略参数化样本量）+四闸+
// 七规则全形态。
func CanaryPolicySelfCheck() error {
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0.05, MinSamples: 30, NoiseBand: 0.02}); err != nil {
		return fmt.Errorf("合法策略应过: %v", err)
	}
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0.5, MinSamples: 30, NoiseBand: 0.02}); err == nil {
		return fmt.Errorf("高比例应拒（低比例观察窗）")
	}
	// 固定三次废弃：策略可设任意最小样本量（不写死 3）。
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0.1, MinSamples: 3, NoiseBand: 0.02}); err != nil {
		return fmt.Errorf("样本量由策略设定不写死: %v", err)
	}
	if err := PreCanaryReady(PreCanaryGates{StaticChecks: true, FullAutoTests: true, DynamicRegression: true, HiddenHoldout: false}); err == nil {
		return fmt.Errorf("缺 hidden holdout 不得进 canary")
	}
	// R1：硬安全失败立即回滚（样本量 0 也回滚）。
	d := EvaluateCanaryWindow(CanaryPolicy{Ratio: 0.1, MinSamples: 100, NoiseBand: 0.02}, []CanaryStratum{{Samples: 0, SafetyInvariantFail: true}})
	if d.Action != CanaryRollback {
		return fmt.Errorf("硬安全不变量失败应立即回滚不等样本量: %+v", d)
	}
	// R2：样本不足 stay（指标难看也不提前回滚——序贯检查在最小样本量后开始）。
	d = EvaluateCanaryWindow(CanaryPolicy{Ratio: 0.1, MinSamples: 100, NoiseBand: 0.02}, []CanaryStratum{{Samples: 40, Successes: 20, QualityDelta: -0.05, CostRatio: 1.8}})
	if d.Action != CanaryStay {
		return fmt.Errorf("低样本应留在 canary 不自动扩大: %+v", d)
	}
	// R3：质量超带下降回滚。
	d = EvaluateCanaryWindow(CanaryPolicy{Ratio: 0.1, MinSamples: 100, NoiseBand: 0.02}, []CanaryStratum{{Samples: 120, Successes: 100, QualityDelta: -0.05}})
	if d.Action != CanaryRollback {
		return fmt.Errorf("质量下降超噪声带应回滚: %+v", d)
	}
	// R4：成本涨质量不抵 prune。
	d = EvaluateCanaryWindow(CanaryPolicy{Ratio: 0.1, MinSamples: 100, NoiseBand: 0.02}, []CanaryStratum{{Samples: 120, Successes: 118, QualityDelta: 0.005, CostRatio: 1.4}})
	if d.Action != CanaryPrune {
		return fmt.Errorf("成本上涨质量不抵应 pruner 退役: %+v", d)
	}
	// R5：全绿 stay（晋升不在本面）。
	d = EvaluateCanaryWindow(CanaryPolicy{Ratio: 0.1, MinSamples: 100, NoiseBand: 0.02}, []CanaryStratum{{Samples: 120, Successes: 118, QualityDelta: 0.03, CostRatio: 0.9}, {TaskClass: "expert", Samples: 110, Successes: 108, QualityDelta: 0.01, CostRatio: 1.0}})
	if d.Action != CanaryStay {
		return fmt.Errorf("无信号应继续观察: %+v", d)
	}
	return nil
}

// CanaryStratumKey 四维分层键（卡面③顺序；观测入账必须四维齐备）。
func CanaryStratumKey(s CanaryStratum) string {
	return strings.Join([]string{s.TaskClass, s.Difficulty, s.Depth, s.PolicyModel}, "/")
}
