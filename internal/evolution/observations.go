package evolution

import (
	"fmt"
)

// observations（卡 CRSI-29 Phase-2：Evidence Collector + Diagnosis + Proposer）。
//
// 卡面对账（现状盘点）：六工作项——①server/evolution/collector.go=宿主编排面
// 随 CRSI-30/31（差异登记）；②七源归一成 observations=本卡；③确定性影响评分
// 五因子=本卡；④Proposer 读相关 SIM 引旧 problem 或建新=CRSI-07 matching+
// CRSI-09 ProposerInputs+CRSI-15 SelectRelevantProblems 已落；⑤manifest 先写
// predicted fixes 再评测=CRSI-09 PredictedFixes 非空闸已落；⑥逐步 edit budget
// +未探索组件=CRSI-09 AdjustedEditBudget+CRSI-15 UntriedComponents 已落。
// 验收句「候选必须带根因、理由、改动文件、预测任务、风险、base SHA；没有预测
// 项或没有证据支持的候选不进入评测」：六字段 manifest 在册；预测项闸在册；
// 证据支持闸=contracts.go 本卡补（新诊断 EvidenceRefs 必填）。

// ObservationKind 七源（卡面逐条：任务失败、成功、工具错误、goal gate、证据
// 验证、复测、成本）。
const (
	ObsTaskFailure        = "task_failure"
	ObsTaskSuccess        = "task_success"
	ObsToolError          = "tool_error"
	ObsGoalGate           = "goal_gate"
	ObsEvidenceValidation = "evidence_validation"
	ObsRetest             = "retest"
	ObsCost               = "cost"
)

// ObservationKinds 七源注册表（卡面顺序）。
func ObservationKinds() []string {
	return []string{ObsTaskFailure, ObsTaskSuccess, ObsToolError, ObsGoalGate, ObsEvidenceValidation, ObsRetest, ObsCost}
}

// Observation 是归一后的观测单元（卡面②：把七源归一成 observations）。
type Observation struct {
	Kind                    string `json:"kind"`
	EvidenceRef             string `json:"evidence_ref"` // 六源引用（CRSI-28 evidence.go）
	TaskClass               string `json:"task_class"`
	Detail                  string `json:"detail"`
	Severity                string `json:"severity"` // low/medium/high/critical
	Reproducible            bool   `json:"reproducible"`
	AffectsConfirmedFinding bool   `json:"affects_confirmed_finding"`
}

// SeverityRank 严重程度秩（影响评分因子③）。
var SeverityRank = map[string]int{"low": 1, "medium": 2, "high": 3, "critical": 4}

// CollectObservations 七源归一（卡面②）：逐条补 Kind 落 observation；保序去重
// （kind+ref 为键）；越注册表源/坏引用拒（SIM 记录可追溯）。
func CollectObservations(raw []Observation) ([]Observation, error) {
	seen := map[string]bool{}
	out := make([]Observation, 0, len(raw))
	for i, o := range raw {
		kindOK := false
		for _, k := range ObservationKinds() {
			if o.Kind == k {
				kindOK = true
				break
			}
		}
		if !kindOK {
			return nil, fmt.Errorf("observations[%d]: 源 %q 不在七源（任务失败/成功/工具错误/goal gate/证据验证/复测/成本）", i, o.Kind)
		}
		if err := ValidEvidenceRef(o.EvidenceRef); err != nil {
			return nil, fmt.Errorf("observations[%d]: %w", i, err)
		}
		if _, ok := SeverityRank[o.Severity]; !ok {
			return nil, fmt.Errorf("observations[%d]: 严重程度 %q 不在册", i, o.Severity)
		}
		key := o.Kind + "|" + o.EvidenceRef
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, o)
	}
	return out, nil
}

// ImpactFactors 确定性影响评分五因子（卡面③逐条：频率、任务范围、严重程度、
// 是否可复现、是否影响 confirmed finding）。
type ImpactFactors struct {
	Frequency               int  `json:"frequency"`                 // 频率（观测条数）
	TaskScope               int  `json:"task_scope"`                // 任务范围（不同 task class 数）
	SeverityRank            int  `json:"severity_rank"`             // 严重程度（最高秩）
	Reproducible            bool `json:"reproducible"`              // 是否可复现
	AffectsConfirmedFinding bool `json:"affects_confirmed_finding"` // 是否影响 confirmed finding
}

// ScoreImpact 确定性影响评分（卡面③）：五因子全入账。总分=频率×1+范围×2+严重
// 秩×3+可复现×2+confirmed×4（权重冻结=调权重属语义变更须评审注释载明）。
func ScoreImpact(obs []Observation) ImpactFactors {
	f := ImpactFactors{Frequency: len(obs)}
	classes := map[string]bool{}
	sev := 0
	for _, o := range obs {
		if o.TaskClass != "" {
			classes[o.TaskClass] = true
		}
		if r, ok := SeverityRank[o.Severity]; ok && r > sev {
			sev = r
		}
		if o.Reproducible {
			f.Reproducible = true
		}
		if o.AffectsConfirmedFinding {
			f.AffectsConfirmedFinding = true
		}
	}
	f.TaskScope = len(classes)
	f.SeverityRank = sev
	return f
}

// ImpactTotal 五因子总分（确定性；权重同 ScoreImpact 注释）。
func ImpactTotal(f ImpactFactors) int {
	total := f.Frequency*1 + f.TaskScope*2 + f.SeverityRank*3
	if f.Reproducible {
		total += 2
	}
	if f.AffectsConfirmedFinding {
		total += 4
	}
	return total
}

// ObservationsSelfCheck 机器自检：七源键序；归一去重+闸；五因子全入账。
func ObservationsSelfCheck() error {
	kinds := ObservationKinds()
	want := []string{ObsTaskFailure, ObsTaskSuccess, ObsToolError, ObsGoalGate, ObsEvidenceValidation, ObsRetest, ObsCost}
	for i := range want {
		if kinds[i] != want[i] {
			return fmt.Errorf("七源键序漂移: %v", kinds)
		}
	}
	raw := []Observation{
		{Kind: ObsTaskFailure, EvidenceRef: "task:49", TaskClass: "web", Severity: "high", Reproducible: true, AffectsConfirmedFinding: true},
		{Kind: ObsTaskFailure, EvidenceRef: "task:49", Severity: "high"}, // 重复键去重
		{Kind: ObsToolError, EvidenceRef: "tool_activity:ta-1", TaskClass: "web", Severity: "low"},
		{Kind: ObsRetest, EvidenceRef: "retest:r-3", TaskClass: "api", Severity: "critical", Reproducible: true},
	}
	obs, err := CollectObservations(raw)
	if err != nil {
		return fmt.Errorf("归一应成: %v", err)
	}
	if len(obs) != 3 {
		return fmt.Errorf("去重后应 3 条: %v", obs)
	}
	f := ScoreImpact(obs)
	if f.Frequency != 3 || f.TaskScope != 2 || f.SeverityRank != 4 || !f.Reproducible || !f.AffectsConfirmedFinding {
		return fmt.Errorf("五因子应全入账: %+v", f)
	}
	if total := ImpactTotal(f); total != 3*1+2*2+4*3+2+4 {
		return fmt.Errorf("总分确定性失守: %d", total)
	}
	if _, err := CollectObservations([]Observation{{Kind: "human_review", EvidenceRef: "task:1", Severity: "low"}}); err == nil {
		return fmt.Errorf("越七源应拒")
	}
	if _, err := CollectObservations([]Observation{{Kind: ObsCost, EvidenceRef: "bad:ref", Severity: "low"}}); err == nil {
		return fmt.Errorf("坏引用应拒")
	}
	if _, err := CollectObservations([]Observation{{Kind: ObsCost, EvidenceRef: "task:1", Severity: "extreme"}}); err == nil {
		return fmt.Errorf("越严重程度册应拒")
	}
	return nil
}
