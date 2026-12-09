package evolution

import (
	"testing"
)

// TestEvidenceRefCollection 钉住卡面②：六源 ID 统一收集到 evidence_refs——
// 卡面前缀顺序、保序去重、空 ID 不产空引用、跨源同号各自保留。
func TestEvidenceRefCollection(t *testing.T) {
	refs := CollectEvidenceRefs(
		[]string{"49", "50", "49"}, // 任务（源内重复去重）
		[]string{"i-1", ""},        // 意图（空跳过）
		[]string{"f-9", "49"},      // finding（与任务同号跨源各自保留）
		nil,                        // retest（空源）
		[]string{"ta-7"},           // tool activity
		[]string{"lu-3", "lu-3"},   // llm_usage（源内重复去重）
	)
	want := []string{"task:49", "task:50", "intent:i-1", "finding:f-9", "finding:49", "tool_activity:ta-7", "llm_usage:lu-3"}
	if len(refs) != len(want) {
		t.Fatalf("应收集 %d 条: %v", len(want), refs)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Fatalf("第 %d 条应为 %q: %v", i, want[i], refs)
		}
	}
	if err := ValidEvidenceRefs(refs); err != nil {
		t.Fatalf("六源引用应全过闸: %v", err)
	}
}

// TestEvidenceRefGates 钉住引用闸：六源前缀全形态过；越六源/空 ID/裸 ID 拒
// （SIM 记录可追溯）。
func TestEvidenceRefGates(t *testing.T) {
	for _, k := range EvidenceSourceKinds() {
		if err := ValidEvidenceRef(k + "x-1"); err != nil {
			t.Fatalf("六源 %s 引用应过: %v", k, err)
		}
	}
	for _, bad := range []string{"trace:x", "eval:x", "task:", "intent:  ", "49", ""} {
		if err := ValidEvidenceRef(bad); err == nil {
			t.Fatalf("越六源/空 ID/裸 ID 应拒: %q", bad)
		}
	}
	if err := ValidEvidenceRefs([]string{"task:1", "bad:x"}); err == nil {
		t.Fatalf("批量含坏引用应拒")
	}
}

// TestPhase1Acceptance 钉住卡面验收三句：①同一问题连续多次失败只产生稳定
// problem key；②不同模型/不同 task distribution/不同 AUTO task profile 的尝试
// 保留各自环境上下文；③SIM 导出/导入后 lineage 不丢。
func TestPhase1Acceptance(t *testing.T) {
	// ① 稳定 problem key：同症状签名三次失败 → 同一 canonical key。
	sig := map[string]string{"error": "eof", "tool": "http", "phase": "exploit"}
	k1 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig)
	k2 := CanonicalProblemKey("loop_efficiency", "tool_selection", map[string]string{"phase": "exploit", "tool": "http", "error": "eof"})
	k3 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig)
	if k1 == "" || k1 != k2 || k2 != k3 {
		t.Fatalf("连续失败应产稳定 problem key: %q %q %q", k1, k2, k3)
	}
	// ② 各自环境上下文：五维（模型/任务分布/工具 schema/harness/AUTO task
	//    profile）任一不同 → 指纹不同=环境上下文分离保留。
	envA := ContextFingerprint("glm:m1", "web", "ts-1", "h0", "depth=standard/topo=single")
	envB := ContextFingerprint("glm:m2", "web", "ts-1", "h0", "depth=standard/topo=single")
	envC := ContextFingerprint("glm:m1", "api", "ts-1", "h0", "depth=standard/topo=single")
	envD := ContextFingerprint("glm:m1", "web", "ts-1", "h0", "depth=deep/topo=multi")
	if envA == envB || envA == envC || envA == envD {
		t.Fatalf("不同模型/任务分布/AUTO profile 应保留各自环境上下文")
	}
	if !SameContextFingerprint(envA, envA) {
		t.Fatalf("同环境对照")
	}
	// ③ 导出/导入 lineage 不丢（CRSI-06 往返同闸）。
	lineage := SIMLineage{SourceRun: "run-src", TargetRun: "run-tgt", SourceHarnessSHA: "h0", TargetBaseSHA: "c1", ContractVersion: "reartex-agent-contract.v1"}
	problems := []SIMProblemExport{{ID: "P-1", RootCause: "上下文摘要丢失", Category: "context", Attempts: []SIMAttemptExport{{Round: 1, What: "补分段摘要", Passed: 1, Total: 2}}}}
	data, err := ExportSIM(lineage, problems)
	if err != nil {
		t.Fatalf("导出应成: %v", err)
	}
	back, err := ImportSIM(data)
	if err != nil {
		t.Fatalf("导入应成: %v", err)
	}
	if back.Lineage != lineage {
		t.Fatalf("lineage 不丢: %+v", back.Lineage)
	}
	if len(back.Problems) != 1 || back.Problems[0].ID != "P-1" {
		t.Fatalf("条目不丢: %+v", back.Problems)
	}
	if err := EvidenceSelfCheck(); err != nil {
		t.Fatalf("evidence 自检: %v", err)
	}
}
