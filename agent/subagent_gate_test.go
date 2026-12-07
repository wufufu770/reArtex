package agent

// H-10 三门子 agent 规则测试（卡面验收 1 全矩阵）：三门各构造成立/不成立
// 用例；上下文 70% 不派生、80% 但压缩后回落 60% 不派生、压缩后仍 80% 派生；
// ≥2 独立分支派生、共享写不派生；隔离验证派生；全不成立 false。
// 另钉 ≥ 语义（恰好 75% 成立）与 VerdictSummary 留痕形态。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestShouldSpawnContextBlowupGate(t *testing.T) {
	// 70%：门 ① 不成立 → 不派生。
	spawn, gate, _ := ShouldSpawn(SpawnSignals{ContextRatio: 0.70, ContextAfterCompact: 0.70})
	if spawn || gate != "" {
		t.Fatalf("上下文 70%% 应不派生: spawn=%v gate=%s", spawn, gate)
	}
	// 80% 但 H-07 压缩后回落到 60%：门 ① 仍不成立（压缩能装下 ⇒ 单循环排队）。
	spawn, gate, _ = ShouldSpawn(SpawnSignals{ContextRatio: 0.80, ContextAfterCompact: 0.60})
	if spawn || gate != "" {
		t.Fatalf("80%% 但压缩后 60%% 应不派生: spawn=%v gate=%s", spawn, gate)
	}
	// 压缩后仍 80%：门 ① 成立。
	spawn, gate, reason := ShouldSpawn(SpawnSignals{ContextRatio: 0.80, ContextAfterCompact: 0.80})
	if !spawn || gate != GateContextBlowup {
		t.Fatalf("压缩后仍 80%% 应派生(context_blowup): spawn=%v gate=%s", spawn, gate)
	}
	if !strings.Contains(reason, "75%") {
		t.Fatalf("原因应带阈值口径: %q", reason)
	}
	// 恰好 75%：≥ 语义，成立。
	spawn, gate, _ = ShouldSpawn(SpawnSignals{ContextRatio: 0.75, ContextAfterCompact: 0.75})
	if !spawn || gate != GateContextBlowup {
		t.Fatalf("恰好 75%% 应成立(≥语义): spawn=%v gate=%s", spawn, gate)
	}
}

func TestShouldSpawnParallelBranchesGate(t *testing.T) {
	// ≥2 个无共享写依赖的独立分支：门 ② 成立。
	spawn, gate, reason := ShouldSpawn(SpawnSignals{BranchCount: 2, BranchesShareWrites: false})
	if !spawn || gate != GateParallelBranches {
		t.Fatalf("2 独立分支应派生(parallel_branches): spawn=%v gate=%s", spawn, gate)
	}
	if !strings.Contains(reason, "2") {
		t.Fatalf("原因应带分支数: %q", reason)
	}
	// 分支间共享写依赖：不派生（串行执行，避免写冲突）。
	spawn, gate, _ = ShouldSpawn(SpawnSignals{BranchCount: 3, BranchesShareWrites: true})
	if spawn || gate != "" {
		t.Fatalf("共享写分支应不派生: spawn=%v gate=%s", spawn, gate)
	}
	// 单分支（<2）：不派生。
	if spawn, _, _ := ShouldSpawn(SpawnSignals{BranchCount: 1}); spawn {
		t.Fatal("单分支应不派生")
	}
}

func TestShouldSpawnIndependentVerifyGate(t *testing.T) {
	spawn, gate, reason := ShouldSpawn(SpawnSignals{NeedsIsolatedVerify: true})
	if !spawn || gate != GateIndependentVerify {
		t.Fatalf("隔离验证应派生(independent_verify): spawn=%v gate=%s", spawn, gate)
	}
	if !strings.Contains(reason, "隔离") {
		t.Fatalf("原因应说明隔离验证: %q", reason)
	}
	// 不成立用例：声明为 false 时不派生。
	if spawn, _, _ := ShouldSpawn(SpawnSignals{NeedsIsolatedVerify: false}); spawn {
		t.Fatal("未声明隔离验证应不派生")
	}
}

func TestShouldSpawnNoneFailsClosed(t *testing.T) {
	// 全不成立（含零值 fail-closed：拿不出度量就不拿门当理由）。
	spawn, gate, reason := ShouldSpawn(SpawnSignals{})
	if spawn || gate != "" {
		t.Fatalf("零值信号应不派生: spawn=%v gate=%s", spawn, gate)
	}
	if reason != "三门均不成立：单循环内排队执行，不派生子 agent" {
		t.Fatalf("不派生原因应与卡面一致: %q", reason)
	}
}

func TestVerdictSummaryFormat(t *testing.T) {
	sig := SpawnSignals{ContextRatio: 0.8, ContextAfterCompact: 0.8}
	spawn, gate, reason := ShouldSpawn(sig)
	s := VerdictSummary(spawn, gate, reason, sig)
	for _, want := range []string{"subagent_gate[context_blowup]", "允许派生", "context=0.80", "after_compact=0.80", reason} {
		if !strings.Contains(s, want) {
			t.Fatalf("裁决留痕缺 %q:\n%s", want, s)
		}
	}
	// 不派生形态：门名 none、结论不派生。
	s2 := VerdictSummary(false, "", "三门均不成立", SpawnSignals{BranchCount: 1})
	if !strings.Contains(s2, "subagent_gate[none] 不派生") || !strings.Contains(s2, "branches=1") {
		t.Fatalf("不派生留痕形态不对:\n%s", s2)
	}
}

// TestShouldDelegate 钉住 AUTO-17 全任务通用三门：SpawnDecision 结构化决策
// + 每门 specialist 配额（上下文压力 1/独立并行 2/独立验证 1）+ 总上限
// AutoMaxSpecialists=2 + 不派生 MaxAgents=0。ShouldSpawn 与 ShouldDelegate
// 同源（同一信号同一结论），难度不是输入（零值难度信号不影响判定面）。
func TestShouldDelegate(t *testing.T) {
	// 门 ① 上下文压力：配额 1（隔离/收尾型）。
	d := ShouldDelegate(SpawnSignals{ContextRatio: 0.80, ContextAfterCompact: 0.80})
	if !d.Spawn || d.Gate != GateContextBlowup || d.MaxAgents != 1 {
		t.Fatalf("上下文压力门应派生 1 个: %+v", d)
	}
	// 门 ② 独立并行分支：配额 2（并行型，硬上限内）。
	d = ShouldDelegate(SpawnSignals{BranchCount: 3})
	if !d.Spawn || d.Gate != GateParallelBranches || d.MaxAgents != 2 {
		t.Fatalf("并行分支门应派生 2 个: %+v", d)
	}
	// 门 ③ 独立验证：配额 1。
	d = ShouldDelegate(SpawnSignals{NeedsIsolatedVerify: true})
	if !d.Spawn || d.Gate != GateIndependentVerify || d.MaxAgents != 1 {
		t.Fatalf("独立验证门应派生 1 个: %+v", d)
	}
	// 三门均不成立：Spawn=false/MaxAgents=0，理由留痕。
	d = ShouldDelegate(SpawnSignals{BranchCount: 1, ContextRatio: 0.5, ContextAfterCompact: 0.5})
	if d.Spawn || d.MaxAgents != 0 || d.Gate != "" || d.Reason == "" {
		t.Fatalf("三门不成立应不派生: %+v", d)
	}
	// 共享写依赖压过并行门（或关系门内仍要过独立性度量）。
	d = ShouldDelegate(SpawnSignals{BranchCount: 4, BranchesShareWrites: true})
	if d.Spawn {
		t.Fatalf("共享写依赖不应派生: %+v", d)
	}
	// 每个 Spawn 决策的配额都不得突破契约硬上限。
	for _, sig := range []SpawnSignals{
		{ContextRatio: 0.9, ContextAfterCompact: 0.9},
		{BranchCount: 9},
		{NeedsIsolatedVerify: true},
	} {
		if got := ShouldDelegate(sig); got.Spawn && got.MaxAgents > db.AutoMaxSpecialists {
			t.Fatalf("配额突破契约上限 %d: %+v", db.AutoMaxSpecialists, got)
		}
	}
	// 与 ShouldSpawn 同源：同一信号下判定结论一致（不复制第二份规则面）。
	for _, sig := range []SpawnSignals{
		{ContextRatio: 0.9, ContextAfterCompact: 0.4},
		{BranchCount: 2},
		{},
	} {
		spawn, _, _ := ShouldSpawn(sig)
		if ShouldDelegate(sig).Spawn != spawn {
			t.Fatalf("ShouldDelegate 与 ShouldSpawn 结论漂移: %+v", sig)
		}
	}
}
