package evolution

import (
	"testing"
)

// TestKnowledgeDomainRegistries 钉住两域键面：I-01 五键与 SIM 六问键序=卡面顺
// 序；两域不串键。
func TestKnowledgeDomainRegistries(t *testing.T) {
	i01 := I01KnowledgeKinds()
	wantI01 := []string{"test_strategy", "asset_service_vuln_applicability", "playbook", "attack_chain", "asset_fingerprint"}
	for i := range wantI01 {
		if i01[i] != wantI01[i] {
			t.Fatalf("I-01 五键序应为卡面序: %v", i01)
		}
	}
	sim := SIMQuestionKinds()
	wantSim := []string{"completion_misjudge", "tool_contract_failure", "context_summary_loss", "model_prompt_drift", "model_routing_cost_quality", "specialist_split_overhead"}
	for i := range wantSim {
		if sim[i] != wantSim[i] {
			t.Fatalf("SIM 六问键序应为卡面序: %v", sim)
		}
	}
	if got := StrategyRefsIn([]string{"strategy:st-1", "ev-plain", "strategy:", "strategy:st-2"}); len(got) != 2 || got[0] != "strategy:st-1" || got[1] != "strategy:st-2" {
		t.Fatalf("strategy 引用提取应保序且滤空 id: %v", got)
	}
}

// TestKnowledgeRecordGates 钉住双域记录闸：域内标识互斥（I-01 带 StrategyID
// 无 harness 面；CRSI 带 HarnessSHA 无 StrategyID）。
func TestKnowledgeRecordGates(t *testing.T) {
	i01 := KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: I01KTestStrategy, Provenance: ProvenanceIS01Store, StrategyID: "st-7", EvidenceRefs: []string{"strategy:st-3"}}
	if err := ValidKnowledgeRecord(i01); err != nil {
		t.Fatalf("合法 I-01 记录应过: %v", err)
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: I01KAttackChain, Provenance: ProvenanceIS01Store}); err == nil {
		t.Fatalf("I-01 记录缺 StrategyID 应拒")
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: I01KPlaybook, Provenance: ProvenanceIS01Store, StrategyID: "st-7", HarnessSHA: "h0"}); err == nil {
		t.Fatalf("I-01 记录带 HarnessSHA 应拒（不得携带 harness 面）")
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: SimQModelRouting, Provenance: ProvenanceIS01Store, StrategyID: "st-7"}); err == nil {
		t.Fatalf("SIM 六问键不得进 I-01 域（kind 须同域）")
	}
	sim := KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: SimQContextLoss, Provenance: ProvenanceCRSIAttempt, HarnessSHA: "h1", ChangedComponents: []string{"server/context.go"}, EvidenceRefs: []string{"strategy:st-3"}}
	if err := ValidKnowledgeRecord(sim); err != nil {
		t.Fatalf("合法 CRSI 记录应过（证据可带 strategy 引用）: %v", err)
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: SimQContextLoss, Provenance: ProvenanceCRSIAttempt}); err == nil {
		t.Fatalf("CRSI 记录缺 HarnessSHA 应拒")
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: SimQContextLoss, Provenance: ProvenanceCRSIAttempt, HarnessSHA: "h1", StrategyID: "st-3"}); err == nil {
		t.Fatalf("CRSI 记录带 StrategyID 应拒（不能把 strategy 误当成 harness 改动）")
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: I01KPlaybook, Provenance: ProvenanceCRSIAttempt, HarnessSHA: "h1"}); err == nil {
		t.Fatalf("I-01 五键不得进 CRSI 域（kind 须同域）")
	}
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: "memory_notes", Kind: SimQContextLoss, Provenance: ProvenanceCRSIAttempt, HarnessSHA: "h1"}); err == nil {
		t.Fatalf("越两域应拒")
	}
}

// TestCrossPromotionGates 钉住双向交叉晋升闸+组件面引用闸。
func TestCrossPromotionGates(t *testing.T) {
	// 正向：harness attempt 不得晋升成渗透测试策略。
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgePentestStrategy, Kind: I01KPlaybook, Provenance: ProvenanceCRSIAttempt, StrategyID: "st-5", HarnessSHA: "h1", ChangedComponents: []string{"agent/x.go"}}); err == nil {
		t.Fatalf("crsi_attempt 来源的策略记录应拒（harness attempt 不得直接晋升成渗透测试策略）")
	}
	// 反向：I-01 库来源不得冒充 harness 改进。
	if err := ValidKnowledgeRecord(KnowledgeRecord{Domain: KnowledgeHarnessImprovement, Kind: SimQSpecialistOverhead, Provenance: ProvenanceIS01Store, HarnessSHA: "h1"}); err == nil {
		t.Fatalf("i01_store 来源的 harness 记录应拒")
	}
	// 组件面引用闸：strategy 只能出现在证据字段。
	if err := RejectStrategyComponentIn([]string{"internal/evolution/sim.go", "strategy:st-2"}); err == nil {
		t.Fatalf("组件面含 strategy 前缀应拒（strategy 不是 harness 组件改动）")
	}
	if err := RejectStrategyComponentIn([]string{"internal/evolution/sim.go", "db/strategies.go"}); err != nil {
		t.Fatalf("正常组件面不应拒: %v", err)
	}
	if err := KnowledgeSplitSelfCheck(); err != nil {
		t.Fatalf("知识区分自检: %v", err)
	}
}
