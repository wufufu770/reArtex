package agent

// subagent_gate（H-10，0.15.206；AUTO-17 §6.2 改造成全任务通用）—— 三门
// 子 agent 规则：可度量、或关系。
//
// 卡面原话：三门是「或」关系，任一成立即可派生，但每门都要有度量、不凭感觉；
// 其余情况一律单循环。人点 Promote to Task 是人工决策，不走本函数（人工决策
// 高于确定性门）。
//
// AUTO-17 改造（全任务通用）：新增 SpawnDecision 结构 + ShouldDelegate 入口
// （每门 specialist 配额：上下文压力 1/独立并行 2/独立验证 1，总上限
// db.AutoMaxSpecialists=2，不含主 agent）；三门语义与 H-10 完全同源
// （ShouldSpawn 是唯一事实源，不复制第二份规则面）。卡面门名
// context_pressure/independent_parallel/isolated_verification 与仓内既有
// 常量 context_blowup/parallel_branches/independent_verify 语义一一对应，
// 按不删现有能力/不破已发布审计留痕保留仓内命名（差异登记）。
//
// 本仓落点（与卡面的映射，裁决修正登记）：
//   - 单循环向外的派生通道已被 H-01 结构性收口（spawn_task 物理剥离+分发器拒）
//     ——「三门不成立 ⇒ 不派生」在单循环侧是结构性真，不需要运行时判定；
//   - propose_task_escalation（人工升级提议）：ShouldSpawn 的裁决作为【 advisory
//     依据】随提议留痕（govRecord + payload），给人工的 Promote 决策参考——
//     人工路径永不被门阻断（卡面明示）；AUTO-20 拓扑路由（delegated/auto
//     解析）是第二个消费方；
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

import (
	"fmt"

	"github.com/Autumn-27/artex/db"
)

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

// SpawnDecision 是派生决策的结构化形态（AUTO-17，§6.2 三门改成全任务通用）
// ——三门语义与 H-10 完全同源（ShouldSpawn 是唯一事实源），只把布尔三元组
// 收成决策结构并补上每门的 specialist 配额。
type SpawnDecision struct {
	Spawn     bool      // 是否允许派生
	Gate      SpawnGate // 命中的门（不派生为空）
	MaxAgents int       // 本门允许的 specialist 数（不派生为 0；总上限 AutoMaxSpecialists）
	Reason    string    // 判定理由（留痕面）
}

// delegateGateCap 是每门的 specialist 配额（AUTO-16 契约上限内）：上下文
// 压力/独立验证各 1 个（隔离/收尾型），独立并行分支 2 个（并行型）。
func delegateGateCap(gate SpawnGate) int {
	switch gate {
	case GateParallelBranches:
		return 2
	case GateContextBlowup, GateIndependentVerify:
		return 1
	}
	return 0
}

// ShouldDelegate 是全任务通用的三门派生判定（AUTO-17 入口）：内部直接复用
// H-10 的 ShouldSpawn（同一套度量、同一套阈值、同一套理由文本——不复制第
// 二份规则面），把结果收成 SpawnDecision。拓扑/难度不是输入：派生只由三个
// 客观信号决定（AUTO-16：hard/expert 不自动等于 delegated）。
// AUTO-37（12.2）：ARTEX_AUTO_TOPOLOGY_ENABLED=false ⇒ 三门派生整体禁用，
// 全部落 single（12.3 回滚旋钮）；ARTEX_MAX_SPECIALISTS 只能下调派生配额。
func ShouldDelegate(s SpawnSignals) SpawnDecision {
	if !db.AutoTopologyEnabled() {
		return SpawnDecision{Spawn: false, MaxAgents: 0,
			Reason: "AUTO 拓扑开关关闭（ARTEX_AUTO_TOPOLOGY_ENABLED=false）"}
	}
	spawn, gate, reason := ShouldSpawn(s)
	if !spawn {
		return SpawnDecision{Spawn: false, MaxAgents: 0, Reason: reason}
	}
	quota := delegateGateCap(gate)
	// 契约硬上限兜底 + env 下调（MaxSpecialistsCap 已钳 [1, AutoMaxSpecialists]，
	// 未设置=契约值——正常映射到不了契约这条线）。
	if limit := db.MaxSpecialistsCap(); quota > limit {
		quota = limit
	}
	return SpawnDecision{Spawn: true, Gate: gate, MaxAgents: quota, Reason: reason}
}
