package agent

// subagent_gate（H-10，0.15.206）—— 三门子 agent 规则：可度量、或关系。
//
// 卡面原话：三门是「或」关系，任一成立即可派生，但每门都要有度量、不凭感觉；
// 其余情况一律单循环。人点 Promote to Task 是人工决策，不走本函数（人工决策
// 高于确定性门）。
//
// 本仓落点（与卡面的映射，裁决修正登记）：
//   - 单循环向外的派生通道已被 H-01 结构性收口（spawn_task 物理剥离+分发器拒）
//     ——「三门不成立 ⇒ 不派生」在单循环侧是结构性真，不需要运行时判定；
//   - propose_task_escalation（人工升级提议）：ShouldSpawn 的裁决作为【 advisory
//     依据】随提议留痕（govRecord + payload），给人工的 Promote 决策参考——
//     人工路径永不被门阻断（卡面明示）；
//   - Tasks/Group Chat 内部的派发（claimNext/add_intent 主路线/member 提议）：
//     卡面第 4 点明令不动——member 的 propose_intent 只是「进 frontier 待规划者
//     裁决」的提议，不是派生决策本身，故不作为门的调用点（本文件头部即裁决
//     修正记录：此前批次裁决曾拟加第六道闸，细读卡面后修正）；
//   - D-01 Supervisor（默认关、接线待后续批次）：接线时其派发决策必须调用本
//     函数——这是预留的集成点。
//
// 信号口径：全部可度量。ContextRatio/ContextAfterCompact 用 H-07 的占用口径
// （norma count：lastInputTokens 优先、估算兜底，窗口=compactionConfig）；分支
// 共享写依赖以「分支写入目标集合无交集」的静态判定为准（卡面：D-02 DAG 落库前
// 的临时口径；锚点资产无交集 ⇒ 独立）。

import "fmt"

// SpawnGate 是三门之一（或关系，任一成立即可派生）。
type SpawnGate string

const (
	// GateContextBlowup 可度量的上下文膨胀（≥75% 且压缩后仍 ≥75%）。
	GateContextBlowup SpawnGate = "context_blowup"
	// GateParallelBranches 并行独立分支（≥2 个且无共享写依赖）。
	GateParallelBranches SpawnGate = "parallel_branches"
	// GateIndependentVerify 独立验证 / SoD（需要与主循环隔离的上下文裁决）。
	GateIndependentVerify SpawnGate = "independent_verify"
)

// spawnGateThreshold 与 H-07 的触发线同口径（75%）。
const spawnGateThreshold = 0.75

// SpawnSignals 是三门的度量输入（全部可度量，不凭感觉）。未知/不可测的信号
// 填零值——零值永远不满足对应门（fail-closed：拿不出度量就不拿门当理由）。
type SpawnSignals struct {
	ContextRatio        float64 `json:"context_ratio"`         // 当前上下文占用（H-07 口径）
	ContextAfterCompact float64 `json:"context_after_compact"` // H-07 压缩后仍占多少
	BranchCount         int     `json:"branch_count"`          // 待办分支数
	BranchesShareWrites bool    `json:"branches_share_writes"` // 分支间是否有共享写依赖
	NeedsIsolatedVerify bool    `json:"needs_isolated_verify"` // 是否需要隔离上下文验证/裁决
}

// ShouldSpawn 判定三门：任一成立返回 (true, 门名, 原因)；否则 (false, "", 原因)。
// 每次调用（无论成否）都应留痕（门名、度量值、结论）——见 VerdictSummary。
func ShouldSpawn(s SpawnSignals) (bool, SpawnGate, string) {
	if s.ContextRatio >= spawnGateThreshold && s.ContextAfterCompact >= spawnGateThreshold {
		return true, GateContextBlowup,
			fmt.Sprintf("上下文占用 %.0f%% 且压缩后仍 %.0f%%（≥%.0f%%），需拆分上下文",
				s.ContextRatio*100, s.ContextAfterCompact*100, spawnGateThreshold*100)
	}
	if s.BranchCount >= 2 && !s.BranchesShareWrites {
		return true, GateParallelBranches,
			fmt.Sprintf("存在 %d 个无共享写依赖的并行独立分支", s.BranchCount)
	}
	if s.NeedsIsolatedVerify {
		return true, GateIndependentVerify, "需要与主循环隔离的上下文做独立验证/SoD 裁决"
	}
	return false, "",
		"三门均不成立：单循环内排队执行，不派生子 agent"
}

// VerdictSummary 是判定结果的留痕形态（门名、度量值、结论一次成形——govRecord/
// activity/meter 都吃这一段）。
func VerdictSummary(spawn bool, gate SpawnGate, reason string, s SpawnSignals) string {
	verdict := "不派生"
	if spawn {
		verdict = "允许派生"
	}
	return fmt.Sprintf("subagent_gate[%s] %s：context=%.2f after_compact=%.2f branches=%d shared_writes=%v isolated_verify=%v —— %s",
		gateLabel(gate, spawn), verdict, s.ContextRatio, s.ContextAfterCompact,
		s.BranchCount, s.BranchesShareWrites, s.NeedsIsolatedVerify, reason)
}

func gateLabel(gate SpawnGate, spawn bool) string {
	if !spawn || gate == "" {
		return "none"
	}
	return string(gate)
}
