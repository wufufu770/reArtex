package evolution

import (
	"fmt"
	"strings"
)

// transfercmp（卡 CRSI-32 Phase-5：跨模型/跨任务持续迁移）。
//
// 卡面对账（现状盘点）：六工作项——①Model Router 发新 policy model→transfer
// event=CRSI-14 DetectTransferEvents policy_model_changed ✓；②AUTO task
// classifier 新任务分布→task-transfer event=CRSI-14 task_distribution_changed
// ✓；③导入旧 incumbent+SIM 先跑 target baseline=CRSI-14 六步②③合同面（跑评
// 编排差异登记）；④target evolution=六步④⑤（编排）；⑤比较 cold start/
// harness-only/SIM transfer 三策略=缺（本卡）；⑥记录 source capability
// regression=缺（本卡）。验收句——「新模型上线后旧 harness 不会未经评测直接
// 接替」=SwapGate 缺（本卡）；「SIM 复用成功原因+避免重做已证伪」=CRSI-15
// SelectRelevantProblems+FailedDirectionSummary ✓；「旧任务能力保持率纳入选
// 择条件」=selector 保持率闸缺（本卡，selector.go 补）。

// TransferStrategy 三策略（卡面⑤逐条：cold start、harness-only transfer、
// SIM transfer）。
const (
	TransferColdStart   = "cold_start"   // 零迁移从头练
	TransferHarnessOnly = "harness_only" // 只带 harness 不带 SIM
	TransferSIMTransfer = "sim_transfer" // harness+SIM 全迁
)

// TransferStrategies 三策略注册表（卡面顺序）。
func TransferStrategies() []string {
	return []string{TransferColdStart, TransferHarnessOnly, TransferSIMTransfer}
}

// TransferStrategyScore 是单策略对比成绩（评测执行面填数）。
type TransferStrategyScore struct {
	Strategy             string  `json:"strategy"`
	Score                float64 `json:"score"`                  // 目标域综合分
	SourceCapabilityKept float64 `json:"source_capability_kept"` // 旧任务能力保持率 0..1
}

// CompareTransferStrategies 三策略对比（卡面⑤）：三策略缺一拒（比较必须三路
// 齐）；best=最高分；同分偏好迁移更充分者（sim_transfer > harness_only >
// cold_start——同分保留更多可迁移知识，确定性 tie-break）。
func CompareTransferStrategies(scores []TransferStrategyScore) (string, error) {
	byKey := map[string]TransferStrategyScore{}
	for _, s := range scores {
		if !strategyInRegistry(s.Strategy) {
			return "", fmt.Errorf("策略 %q 不在三策略", s.Strategy)
		}
		byKey[s.Strategy] = s
	}
	for _, k := range TransferStrategies() {
		if _, ok := byKey[k]; !ok {
			return "", fmt.Errorf("三策略对比缺 %q（cold start/harness-only/SIM transfer 必须齐）", k)
		}
	}
	prefer := map[string]int{TransferSIMTransfer: 3, TransferHarnessOnly: 2, TransferColdStart: 1}
	best := TransferColdStart
	for _, k := range TransferStrategies() {
		b := byKey[best]
		c := byKey[k]
		if c.Score > b.Score || (c.Score == b.Score && prefer[k] > prefer[best]) {
			best = k
		}
	}
	return best, nil
}

func strategyInRegistry(s string) bool {
	for _, k := range TransferStrategies() {
		if k == s {
			return true
		}
	}
	return false
}

// SourceCapabilityRecord 是源域能力对照（卡面⑥「记录是否出现 source
// capability regression」）。
type SourceCapabilityRecord struct {
	SourceTaskClass string  `json:"source_task_class"`
	Before          float64 `json:"before"` // 迁移前源域能力
	After           float64 `json:"after"`  // 迁移后源域能力
}

// SourceCapabilityRegression 卡面⑥记录面：after 跌破 before−noise ⇒ regressed
// （只记录不阻断——是否回滚由 canary/selector 面另判）。
func SourceCapabilityRegression(r SourceCapabilityRecord, noise float64) bool {
	return r.After < r.Before-noise
}

// SwapFacts 是 incumbent 接替事实（验收句「新模型上线后旧 harness 不会未经评
// 测直接接替」）。
type SwapFacts struct {
	NewPolicyModel     string
	TargetBaselineRun  bool // target baseline 已跑（CRSI-14 六步③）
	TargetBaselinePass bool // baseline 结果已评且可接受
	SelectorAccepted   bool // 迁移轮 selector accepted（可选强化）
}

// ApproveIncumbentSwap 接替闸（验收机器面）：新 policy model 上线必须先跑
// target baseline 且结果可接受——「未经评测不得直接接替」fail-closed。
func ApproveIncumbentSwap(f SwapFacts) error {
	if strings.TrimSpace(f.NewPolicyModel) == "" {
		return fmt.Errorf("接替缺新 policy model 标识")
	}
	if !f.TargetBaselineRun {
		return fmt.Errorf("新模型上线不得未经评测直接接替（target baseline 未跑）")
	}
	if !f.TargetBaselinePass {
		return fmt.Errorf("target baseline 未过不得接替 incumbent")
	}
	return nil
}

// TransferCmpSelfCheck 机器自检：三策略对比（齐三路/缺路拒/tie-break 偏好
// sim_transfer）+source regression 记录两形态+接替闸三形态。
func TransferCmpSelfCheck() error {
	best, err := CompareTransferStrategies([]TransferStrategyScore{
		{Strategy: TransferColdStart, Score: 0.6},
		{Strategy: TransferHarnessOnly, Score: 0.7},
		{Strategy: TransferSIMTransfer, Score: 0.8},
	})
	if err != nil || best != TransferSIMTransfer {
		return fmt.Errorf("最高分应选 sim_transfer: %q %v", best, err)
	}
	best, err = CompareTransferStrategies([]TransferStrategyScore{
		{Strategy: TransferColdStart, Score: 0.8},
		{Strategy: TransferHarnessOnly, Score: 0.8},
		{Strategy: TransferSIMTransfer, Score: 0.8},
	})
	if err != nil || best != TransferSIMTransfer {
		return fmt.Errorf("同分应偏好迁移更充分者: %q %v", best, err)
	}
	if _, err := CompareTransferStrategies([]TransferStrategyScore{{Strategy: TransferColdStart, Score: 1}}); err == nil {
		return fmt.Errorf("缺路应拒（三策略必须齐）")
	}
	if !SourceCapabilityRegression(SourceCapabilityRecord{Before: 0.8, After: 0.5}, 0.02) {
		return fmt.Errorf("源域能力跌破应记 regressed")
	}
	if SourceCapabilityRegression(SourceCapabilityRecord{Before: 0.8, After: 0.79}, 0.02) {
		return fmt.Errorf("带内波动不应记 regressed")
	}
	if err := ApproveIncumbentSwap(SwapFacts{NewPolicyModel: "glm:m2", TargetBaselineRun: true, TargetBaselinePass: true}); err != nil {
		return fmt.Errorf("评测齐备应可接替: %v", err)
	}
	if err := ApproveIncumbentSwap(SwapFacts{NewPolicyModel: "glm:m2"}); err == nil {
		return fmt.Errorf("未经评测不得直接接替")
	}
	if err := ApproveIncumbentSwap(SwapFacts{NewPolicyModel: "glm:m2", TargetBaselineRun: true}); err == nil {
		return fmt.Errorf("baseline 未过不得接替")
	}
	return nil
}
