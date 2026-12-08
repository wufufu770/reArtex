package evolution

import (
	"fmt"
	"strings"
)

// knowledgesplit（卡 CRSI-19：6.4 I-01 区分「渗透测试知识」与「harness 改进知识」）。
//
// 卡面对账（现状盘点）：I-01 旧面在册且保留零删改——db/schema_strategy.sql
// （strategies/strategy_edges/strategy_evidence 表）+db/strategies.go（47 函数）
// +db/strategy_curator.go；strategy_utility 语义由 db 经验权重面承载。本卡交付
// 两域知识的**类型级分离合同**：渗透测试知识（I-01 域）与 harness 改进知识
// （CRSI SIM 域）各有专属 kind/provenance/标识字段；「I-01 可以在 SIM 的证据字
// 段引用 strategy ID」=单向引用面（StrategyRefsIn）；「CRSI 不能把一个 strategy
// 误当成一次 harness 改动，也不能让 CRSI 的 harness attempt 直接晋升成渗透测
// 试策略」=双向交叉晋升闸（ValidKnowledgeRecord）。

// KnowledgeDomain 两域键。
const (
	KnowledgePentestStrategy    = "pentest_strategy"    // I-01 域：渗透测试知识
	KnowledgeHarnessImprovement = "harness_improvement" // CRSI SIM 域：harness 改进知识
)

// KnowledgeProvenance 来源面（交叉晋升闸的判定锚）。
const (
	ProvenanceIS01Store   = "i01_strategy_store" // 来自 I-01 strategies 库
	ProvenanceCRSIAttempt = "crsi_attempt"       // 来自 CRSI harness attempt
)

// I01KnowledgeKind 五键（卡面：成功/失败的测试策略；资产/服务/漏洞类别的适用
// 条件；Playbook、攻击链和资产 fingerprint——I-01 域专属）。
const (
	I01KTestStrategy     = "test_strategy"                    // 成功/失败的测试策略
	I01KApplicability    = "asset_service_vuln_applicability" // 资产/服务/漏洞类别的适用条件
	I01KPlaybook         = "playbook"                         // Playbook
	I01KAttackChain      = "attack_chain"                     // 攻击链
	I01KAssetFingerprint = "asset_fingerprint"                // 资产 fingerprint
)

// I01KnowledgeKinds 五键注册表（卡面顺序）。
func I01KnowledgeKinds() []string {
	return []string{I01KTestStrategy, I01KApplicability, I01KPlaybook, I01KAttackChain, I01KAssetFingerprint}
}

// SIMQuestionKind 六问键（卡面逐条顺序——CRSI SIM 只处理 harness 改进面问题，
// I-01 域专属六问）。
const (
	SimQCompletionMisjudge = "completion_misjudge"        // 主 Agent 为什么误判完成
	SimQToolContractFail   = "tool_contract_failure"      // 哪个工具合同使调用失败
	SimQContextLoss        = "context_summary_loss"       // 哪个上下文摘要策略丢失证据
	SimQModelPromptDrift   = "model_prompt_drift"         // 新模型是否不再遵循旧 prompt
	SimQModelRouting       = "model_routing_cost_quality" // 哪个模型路由在特定 task profile 下成本/质量更好
	SimQSpecialistOverhead = "specialist_split_overhead"  // 哪个 Specialist 拆分条件造成不必要开销
)

// SIMQuestionKinds 六键注册表（卡面顺序）。
func SIMQuestionKinds() []string {
	return []string{SimQCompletionMisjudge, SimQToolContractFail, SimQContextLoss, SimQModelPromptDrift, SimQModelRouting, SimQSpecialistOverhead}
}

// StrategyRefPrefix 是 SIM 证据字段引用 I-01 strategy 的前缀（「I-01 可以在
// SIM 的证据字段引用 strategy ID」=唯一允许的引用方向）。
const StrategyRefPrefix = "strategy:"

// StrategyRefsIn 从证据引用面提取 strategy 引用（保序）。
func StrategyRefsIn(evidenceRefs []string) []string {
	out := make([]string, 0, len(evidenceRefs))
	for _, r := range evidenceRefs {
		if strings.HasPrefix(r, StrategyRefPrefix) && strings.TrimSpace(strings.TrimPrefix(r, StrategyRefPrefix)) != "" {
			out = append(out, r)
		}
	}
	return out
}

// KnowledgeRecord 是一条两域知识的类型面：域、kind、来源与专属标识互斥在案。
type KnowledgeRecord struct {
	Domain            string   `json:"domain"`                       // 两域之一
	Kind              string   `json:"kind"`                         // 域内 kind 键
	Provenance        string   `json:"provenance"`                   // 来源（交叉晋升闸锚）
	StrategyID        string   `json:"strategy_id,omitempty"`        // I-01 面专属（CRSI 面必空）
	HarnessSHA        string   `json:"harness_sha,omitempty"`        // CRSI 面专属（I-01 面必空）
	ChangedComponents []string `json:"changed_components,omitempty"` // CRSI 面专属（不得含 strategy: 前缀）
	EvidenceRefs      []string `json:"evidence_refs,omitempty"`      // 双域可带 strategy:<id> 引用
}

// ValidKnowledgeRecord 双向交叉晋升闸+域内标识一致性（卡面机器面）：
//   - 域与 kind 必须同域（pentest 五键 / SIM 六问键）；
//   - I-01 域：StrategyID 必填、harness 面三字段必空、provenance 必须是
//     i01_strategy_store（「CRSI 的 harness attempt 不能直接晋升成渗透测试策略」）；
//   - CRSI 域：HarnessSHA 必填、StrategyID 必空、provenance 必须是
//     crsi_attempt（「CRSI 不能把一个 strategy 误当成一次 harness 改动」）、
//     ChangedComponents 不得含 strategy: 前缀（strategy 只能出现在证据引用）。
func ValidKnowledgeRecord(r KnowledgeRecord) error {
	if r.Domain != KnowledgePentestStrategy && r.Domain != KnowledgeHarnessImprovement {
		return fmt.Errorf("domain %q 不在两域", r.Domain)
	}
	inRegistry := false
	var kinds []string
	if r.Domain == KnowledgePentestStrategy {
		kinds = I01KnowledgeKinds()
	} else {
		kinds = SIMQuestionKinds()
	}
	for _, k := range kinds {
		if k == r.Kind {
			inRegistry = true
			break
		}
	}
	if !inRegistry {
		return fmt.Errorf("kind %q 不在域 %s 的注册表", r.Kind, r.Domain)
	}
	switch r.Domain {
	case KnowledgePentestStrategy:
		if strings.TrimSpace(r.StrategyID) == "" {
			return fmt.Errorf("I-01 域记录必须带 StrategyID（strategies 库键）")
		}
		if r.HarnessSHA != "" || len(r.ChangedComponents) > 0 {
			return fmt.Errorf("I-01 域记录不得携带 harness 面（HarnessSHA/ChangedComponents）")
		}
		if r.Provenance != ProvenanceIS01Store {
			return fmt.Errorf("渗透测试策略的来源必须是 I-01 strategies 库（harness attempt 不得直接晋升成策略）: %s", r.Provenance)
		}
	case KnowledgeHarnessImprovement:
		if strings.TrimSpace(r.HarnessSHA) == "" {
			return fmt.Errorf("CRSI 域记录必须带 HarnessSHA（harness 改动标识）")
		}
		if strings.TrimSpace(r.StrategyID) != "" {
			return fmt.Errorf("CRSI 域记录不得携带 StrategyID（strategy 不是 harness 改动）")
		}
		if r.Provenance != ProvenanceCRSIAttempt {
			return fmt.Errorf("harness 改进知识的来源必须是 CRSI attempt: %s", r.Provenance)
		}
		if err := RejectStrategyComponentIn(r.ChangedComponents); err != nil {
			return err
		}
	}
	for _, ref := range StrategyRefsIn(r.EvidenceRefs) {
		_ = ref // 前缀合法性已在 StrategyRefsIn 过滤（空 id 不进列表）
	}
	return nil
}

// RejectStrategyComponentIn 闸（卡面「CRSI 不能把一个 strategy 误当成一次
// harness 改动」）：组件面出现 strategy: 前缀=把策略误当组件改动。
func RejectStrategyComponentIn(components []string) error {
	for _, c := range components {
		if strings.HasPrefix(c, StrategyRefPrefix) {
			return fmt.Errorf("组件面不得含 strategy 引用 %q（strategy 只能出现在证据字段，不是 harness 组件改动）", c)
		}
	}
	return nil
}

// KnowledgeSplitSelfCheck 机器自检：两域键序不漂移；引用方向面；双域记录闸+
// 双向交叉晋升闸。
func KnowledgeSplitSelfCheck() error {
	if got := StrategyRefsIn([]string{"strategy:st-1", "ev-2", "strategy:", "strategy:st-2"}); len(got) != 2 {
		return fmt.Errorf("strategy 引用提取失效: %v", got)
	}
	i01 := KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: I01KPlaybook, Provenance: ProvenanceIS01Store, StrategyID: "st-9", EvidenceRefs: []string{"strategy:st-1"}}
	if err := ValidKnowledgeRecord(i01); err != nil {
		return fmt.Errorf("合法 I-01 记录应过: %v", err)
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: I01KPlaybook, Provenance: ProvenanceCRSIAttempt, StrategyID: "st-9"}); err == nil {
		return fmt.Errorf("harness attempt 来源的策略记录应拒（交叉晋升闸）")
	}
	sim := KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: SimQToolContractFail, Provenance: ProvenanceCRSIAttempt, HarnessSHA: "h0", ChangedComponents: []string{"agent/prompt.go"}, EvidenceRefs: []string{"strategy:st-1"}}
	if err := ValidKnowledgeRecord(sim); err != nil {
		return fmt.Errorf("合法 CRSI 记录应过: %v", err)
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: SimQToolContractFail, Provenance: ProvenanceCRSIAttempt, HarnessSHA: "h0", StrategyID: "st-1"}); err == nil {
		return fmt.Errorf("CRSI 记录带 StrategyID 应拒（strategy 不是 harness 改动）")
	}
	if err := RejectStrategyComponentIn([]string{"agent/prompt.go", "strategy:st-1"}); err == nil {
		return fmt.Errorf("组件面含 strategy 前缀应拒")
	}
	return nil
}
