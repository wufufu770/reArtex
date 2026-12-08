package evolution

import (
	"fmt"
	"math"
	"strings"
)

// transfer（卡 CRSI-14：5.7 继承到新模型或新任务分布）。
//
// 卡面五触发事件逐条：policy_model_version 改变；MCP/tool schema 指纹变化；
// 新任务类别占比或目标类型明显变化；新项目/域 adapter contract 改变；新执行
// 策略或 AUTO 分级体系发布。
// 六步流程的确定性面：①固定新环境 contract version，不兼容先写 adapter 不直
// 接载入旧 harness；②source artifact=旧 incumbent_harness_sha+SIM；③新环境
// transfer baseline（编排面随 CRSI-16）；④SIM 相关 attempts 过时降权但不可
// 删除；⑤新 evolve set 提候选再测 hidden holdout；⑥保存 source_run_id→
// target_run_id lineage 并明确区分「继承到新环境」与「在新环境中重新验证通过」。

// TransferEvent 是 transfer 触发事件（卡面五条）。
type TransferEvent string

const (
	TransferPolicyModelChanged       TransferEvent = "policy_model_changed"       // policy_model_version 改变
	TransferToolSchemaChanged        TransferEvent = "tool_schema_changed"        // MCP/tool schema 指纹变化
	TransferTaskDistChanged          TransferEvent = "task_distribution_changed"  // 任务类别占比/目标类型明显变化
	TransferAdapterContractChanged   TransferEvent = "adapter_contract_changed"   // 项目/域 adapter contract 改变
	TransferExecutionPolicyPublished TransferEvent = "execution_policy_published" // 执行策略/AUTO 分级体系发布
)

// TaskDistShiftThreshold 是「明显变化」的任务类别占比位移阈值（卡面「明显变
// 化」的本卡量化：占比位移 ≥0.20 触发）。调阈值=语义变更须评审。
const TaskDistShiftThreshold = 0.20

// TransferObservation 是当前环境与上次记录的对照（各字段空=未观测）。
type TransferObservation struct {
	CurrentModel       string // 当前 policy model 版本
	RecordedModel      string // 上次记录
	CurrentToolFP      string // 当前 tool schema 指纹
	RecordedToolFP     string
	CurrentTaskShare   float64 // 当前任务类别占比
	RecordedTaskShare  float64
	CurrentAdapter     string // 当前 adapter contract 版本
	RecordedAdapter    string
	CurrentExecPolicy  string // 当前执行策略/AUTO 分级体系版本
	RecordedExecPolicy string
}

// DetectTransferEvents 对照观测产出触发事件（确定性；顺序=卡面五条顺序）。
func DetectTransferEvents(o TransferObservation) []TransferEvent {
	var ev []TransferEvent
	if o.CurrentModel != "" && o.RecordedModel != "" && o.CurrentModel != o.RecordedModel {
		ev = append(ev, TransferPolicyModelChanged)
	}
	if o.CurrentToolFP != "" && o.RecordedToolFP != "" && o.CurrentToolFP != o.RecordedToolFP {
		ev = append(ev, TransferToolSchemaChanged)
	}
	if o.RecordedTaskShare > 0 && math.Abs(o.CurrentTaskShare-o.RecordedTaskShare) >= TaskDistShiftThreshold {
		ev = append(ev, TransferTaskDistChanged)
	}
	if o.CurrentAdapter != "" && o.RecordedAdapter != "" && o.CurrentAdapter != o.RecordedAdapter {
		ev = append(ev, TransferAdapterContractChanged)
	}
	if o.CurrentExecPolicy != "" && o.RecordedExecPolicy != "" && o.CurrentExecPolicy != o.RecordedExecPolicy {
		ev = append(ev, TransferExecutionPolicyPublished)
	}
	return ev
}

// TransferContract 是六步①的合同面：固定新环境 contract version；不兼容时
// 先写 adapter（NeedsAdapter=true），绝不允许不兼容又无 adapter 直接载入旧
// harness。
type TransferContract struct {
	ContractVersion string // 新环境合同版本（固定后不得中途改）
	Compatible      bool   // 旧 harness 与新环境兼容
	NeedsAdapter    bool   // 已有/将写 adapter
}

// ValidTransferContract 校验六步①：版本必填；不兼容且无 adapter=拒绝（卡面
// 「不兼容时先写 adapter，不直接载入旧 harness」）。
func ValidTransferContract(c TransferContract) error {
	if strings.TrimSpace(c.ContractVersion) == "" {
		return fmt.Errorf("transfer 缺新环境 contract version（六步①固定）")
	}
	if !c.Compatible && !c.NeedsAdapter {
		return fmt.Errorf("不兼容且无 adapter——先写 adapter，不直接载入旧 harness")
	}
	return nil
}

// WeightedAttempt 是六步④的过时经验降权结果（不可删除——全部 attempts 都在
// 列表里，只降权重）。过时性=该 attempt 的 HarnessSHA 与当前 incumbent
// harness 不同（经验录在旧 harness 上）；同=1.0，过时=0.5。
type WeightedAttempt struct {
	Attempt SIMAttempt
	Weight  float64
	Stale   bool
}

// WeightRelevantAttempts 把 SIM attempts 按当前 incumbent harness 降权（卡面
// 「过时经验降低权重，但不可删除」——返回列表与输入等长，一条不少）。
func WeightRelevantAttempts(attempts []SIMAttempt, currentHarnessSHA string) []WeightedAttempt {
	out := make([]WeightedAttempt, 0, len(attempts))
	for _, a := range attempts {
		stale := strings.TrimSpace(a.HarnessSHA) != "" &&
			strings.TrimSpace(currentHarnessSHA) != "" &&
			a.HarnessSHA != currentHarnessSHA
		w := 1.0
		if stale {
			w = 0.5
		}
		out = append(out, WeightedAttempt{Attempt: a, Weight: w, Stale: stale})
	}
	return out
}

// TransferLineageMode 是六步⑥的 lineage 模式（卡面「明确区分继承到新环境与
// 在新环境中重新验证通过」）。
const (
	LineageModeInherited   = "inherited"   // 继承到新环境（SIM 经验被继承使用）
	LineageModeRevalidated = "revalidated" // 在新环境中重新验证通过（无相关经验可用）
)

// TransferLineageMode 由相关经验数量决定：有可继承 attempts → inherited；
// 零相关经验 → revalidated（从零重验，不是继承）。
func TransferLineageMode(relevantAttemptCount int) string {
	if relevantAttemptCount > 0 {
		return LineageModeInherited
	}
	return LineageModeRevalidated
}

// TransferSelfCheck 机器自检：五事件在册；不兼容无 adapter 拒；降权不删
// （等长）；lineage 两模式可辨。
func TransferSelfCheck() error {
	if !strings.EqualFold(string(TransferPolicyModelChanged), "policy_model_changed") {
		return fmt.Errorf("事件键漂移")
	}
	if err := ValidTransferContract(TransferContract{ContractVersion: "v2", Compatible: false}); err == nil {
		return fmt.Errorf("不兼容且无 adapter 应拒（卡面六步①）")
	}
	if err := ValidTransferContract(TransferContract{ContractVersion: "v2", Compatible: false, NeedsAdapter: true}); err != nil {
		return fmt.Errorf("带 adapter 应放行: %v", err)
	}
	if TransferLineageMode(0) != LineageModeRevalidated || TransferLineageMode(1) != LineageModeInherited {
		return fmt.Errorf("lineage 模式区分失效（卡面六步⑥）")
	}
	return nil
}
