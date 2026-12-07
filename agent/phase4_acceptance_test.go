package agent

// AUTO-43（Phase 4：AUTO Topology + 少量 Specialist）收口验收层。
//
// 卡面四条的承载面（现状盘点，引用不重复）：
//  1. agent/subagent_gate.go + agent/topology_router.go 已在（AUTO-17/20 交付，
//     ShouldSpawn 是三门唯一事实源，ShouldDelegate 全任务通用入口）；
//  2. 三门推广到所有 Task = ShouldDelegate「拓扑/难度不是输入：派生只由三个
//     客观信号决定」（AUTO-16：hard/expert 不自动等于 delegated）；
//  3. 默认 1 agent 最多 2 specialist = db.AutoMaxSpecialists=2/AutoMaxTotalAgents=3
//     （AUTO-16）+ 每门配额 delegateGateCap（上下文/验证 1、并行 2）+
//     SpecialistFirstBatchMax=1 首版收紧（AUTO-18）+ AUTO-37 env 只能下调；
//  4. delegated 记录链五件：派生原因=SpawnDecision.Reason/VerdictSummary 留痕
//     文本；上下文=SpawnSignals 度量值随 verdict 一次成形；输入摘要=escalation
//     payload 的 description/goal（与 orchestration.go 生产同键 spawn_gate/
//     spawn_gate_verdict）；返回结果=SpecialistReport 结构化报告
//     （ValidSpecialistReport 采信闸）；工具调用审计=specialist 契约第 5/6 条
//     ——同一装饰链（enforceToolPolicy→guardPanic→sod.WrapExecutor→GatedTool，
//     编译期锚点）+ transcript/SoD 审计链，SpecialistContractSelfCheck 钉面。
//
// 既有专测各钉单面（TestShouldSpawn* 三门/TestShouldSpawnNoneFailsClosed/
// TestVerdictSummaryFormat/TestShouldDelegate/TestValidSpecialistReport/
// TestSpecialistContractSelfCheck）——本腿补「决策→留痕→落库→读回→报告→
// 审计」跨面组合：完成条件「常规任务 agent_count=1；只有三门触发才短期派生；
// 主 agent 仍是最终合成者」的组合验证（最终合成者=AUTO-14 主循环 settle
// FinalSynthesis 收口，既有专测承载，本腿引用不重复）。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestPhaseFourDelegatedRecordChain(t *testing.T) {
	// ① 常规任务不派生（agent_count=1 组合腿）：零值信号三门全不成立，
	// ShouldDelegate 返回不派生+0 个 specialist（单循环排队执行）。
	dec := ShouldDelegate(SpawnSignals{})
	if dec.Spawn || dec.MaxAgents != 0 || dec.Gate != "" {
		t.Fatalf("零信号应不派生（agent_count=1）: %+v", dec)
	}

	// ② 三门逐门触发才派生+配额≤契约：每门 SpawnDecision 与 VerdictSummary
	// 留痕一次成形（派生原因+上下文度量值+结论同串）。
	cases := []struct {
		name    string
		signals SpawnSignals
		gate    SpawnGate
	}{
		{"context_blowup", SpawnSignals{ContextRatio: .80, ContextAfterCompact: .80}, GateContextBlowup},
		{"parallel_branches", SpawnSignals{BranchCount: 2}, GateParallelBranches},
		{"independent_verify", SpawnSignals{NeedsIsolatedVerify: true}, GateIndependentVerify},
	}
	for _, tc := range cases {
		dec := ShouldDelegate(tc.signals)
		if !dec.Spawn || dec.Gate != tc.gate {
			t.Fatalf("%s 门应派生: %+v", tc.name, dec)
		}
		if dec.MaxAgents < 1 || dec.MaxAgents > db.AutoMaxSpecialists {
			t.Fatalf("%s 门配额越契约 [1,%d]: %d", tc.name, db.AutoMaxSpecialists, dec.MaxAgents)
		}
		verdict := VerdictSummary(dec.Spawn, dec.Gate, dec.Reason, tc.signals)
		if !strings.Contains(verdict, string(dec.Gate)) || !strings.Contains(verdict, dec.Reason) ||
			!strings.Contains(verdict, "允许派生") {
			t.Fatalf("%s 门留痕应含门名+原因+结论: %s", tc.name, verdict)
		}
	}

	// ③ 记录链落库读回真面（delegated 记录第 1..3 件：派生原因/上下文度量/
	// 输入摘要）：payload 与 orchestration.go 生产同键（spawn_gate+
	// spawn_gate_verdict+输入摘要 description/goal），落库→读回逐字段一致。
	d := openPentestLoopDB(t)
	gateDec := ShouldDelegate(cases[0].signals)
	verdict := VerdictSummary(gateDec.Spawn, gateDec.Gate, gateDec.Reason, cases[0].signals)
	desc, goal := "phase4 记录链输入摘要", "delegated 记录五件套组合腿"
	payload, err := json.Marshal(map[string]any{
		"description":        desc,
		"goal":               goal,
		"spawn_gate":         string(gateDec.Gate),
		"spawn_gate_verdict": verdict,
	})
	if err != nil {
		t.Fatalf("payload 编码: %v", err)
	}
	id, err := d.CreateTaskEscalationProposal(0, "phase4-chain", "", desc, goal, "记录链组合腿", "phase4-chain", payload)
	if err != nil {
		t.Fatalf("提案落库: %v", err)
	}
	t.Cleanup(func() { _, _ = d.DecideTaskEscalationProposal(id, "rejected", "") })
	prop, err := d.GetTaskEscalationProposal(id)
	if err != nil {
		t.Fatalf("提案读回: %v", err)
	}
	var round map[string]any
	if err := json.Unmarshal(prop.Payload, &round); err != nil {
		t.Fatalf("payload 解码: %v", err)
	}
	if round["spawn_gate"] != string(GateContextBlowup) {
		t.Fatalf("读回 spawn_gate = %v, want context_blowup", round["spawn_gate"])
	}
	if round["spawn_gate_verdict"] != verdict {
		t.Fatalf("读回 verdict 应与决策留痕逐字节一致: %v != %s", round["spawn_gate_verdict"], verdict)
	}
	if round["description"] != desc || round["goal"] != goal {
		t.Fatalf("输入摘要应完整回读: %v/%v", round["description"], round["goal"])
	}

	// ④ 返回结果面（记录第 4 件）：specialist 报告三态——合格采信/黑箱结论
	// 拒/置信越界拒（空报告拒由既有专测钉，引用不重复）。
	valid := SpecialistReport{EvidenceRefs: []string{"finding-1"}, Conclusion: "SQL 注入已复现", Confidence: .8}
	if err := ValidSpecialistReport(valid); err != nil {
		t.Fatalf("合格报告应采信: %v", err)
	}
	if err := ValidSpecialistReport(SpecialistReport{Confidence: .5}); err == nil {
		t.Fatalf("黑箱结论（空白）应拒")
	}
	if err := ValidSpecialistReport(SpecialistReport{Conclusion: "x", Confidence: 1.5, EvidenceRefs: []string{"e"}}); err == nil {
		t.Fatalf("置信越界应拒")
	}

	// ⑤ 工具调用审计面（记录第 5 件）：specialist 契约自检——五面禁写清单+
	// 首版配额≤契约（装饰链四符号编译期锚点缺席即编译红，transcript/SoD
	// 审计链是结构事实）。
	if err := SpecialistContractSelfCheck(); err != nil {
		t.Fatalf("specialist 契约自检: %v", err)
	}
	if SpecialistFirstBatchMax > db.AutoMaxSpecialists {
		t.Fatalf("首版配额越契约")
	}
}
