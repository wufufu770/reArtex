package agent

import (
	"log"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// planner 硬底线的确定性闸。
//
// 背景：planner 每轮 user input 里有一条「硬底线」（见 planner.go 本轮 input
// 拼装处）——目标尚未达成、且当前没有任何 open/running 意图时，本轮必须产出
// 至少一个向目标推进的意图，产出 0 意图 = 任务停摆。但它此前**只存在于提示
// 词**：模型不照做时没有任何代码级后果，任务静默停摆到下一次心跳唤醒，而
// 「停摆」恰恰是这条底线要防的结果。
//
// 本文件把这条底线变成可判定的代码闸：轮次结束后按图判定是否被违反，违反
// 则起**一次**有界纠正轮，仍违反则留痕（不再重试）。判定只看图，不采信模型
// 任何自述——这正是「确定性」的含义。
//
// 刻意不做的：
//   - 不代替模型派意图（意图必须由模型经 add_intent 落库，宿主不代笔）；
//   - 不无限重试（每轮最多一次纠正轮，避免把停摆变成烧 token 的死循环）；
//   - 不在读不到图时动作（读失败 ⇒ 不可判定 ⇒ 闸不动作；闸是加固，不是
//     新增的 fail-closed 门禁）。

// plannerFloorViolation 判定硬底线是否被违反。
//
// 返回 (violated, ok)：ok=false 表示**不可判定**（无 store / 读失败），调用方
// 必须按「闸不动作」处理。
//
// 判定口径（全部来自图）：
//   - 在途意图：open/running/**paused** 任一存在即不算停摆。paused 计入是
//     刻意比提示词更保守——暂停中的工作不该被逼着另开新方向；提示词那条
//     仍然照旧要求，闸只是不在这种情况下加压。
//   - 未达成且可达的目标：state=open 且 blocked_reason 为空。blocked_reason
//     非空 = 已标不可达（与 unreachableGoalsFloorClause 同一口径，提示词里
//     硬底线对它们让位）；met / abandoned / 其它状态一律不催。
func plannerFloorViolation(ts *db.ExplorationStore) (violated bool, ok bool) {
	if ts == nil {
		return false, false
	}
	active, err := ts.ListActiveIntentSummaries()
	if err != nil {
		log.Printf("[planner-floor] 在途意图读取失败，硬底线闸不动作: %v", err)
		return false, false
	}
	if len(active) > 0 {
		return false, true
	}
	goals, err := ts.ListByKind(db.KindGoal, 100)
	if err != nil {
		log.Printf("[planner-floor] 目标读取失败，硬底线闸不动作: %v", err)
		return false, false
	}
	for _, g := range goals {
		if g == nil || g.State != "open" || strings.TrimSpace(g.BlockedReason) != "" {
			continue
		}
		return true, true
	}
	return false, true
}

// plannerFloorCorrectiveInput 是纠正轮拼在本轮 input 之后的尾段。
//
// canMarkUnreachable=false（宿主未接 mark_goal_unreachable）时不提供「标不可
// 达」这条路——不能给模型指一个它手上没有的工具。
func plannerFloorCorrectiveInput(canMarkUnreachable bool) string {
	var b strings.Builder
	b.WriteString("\n\n【确定性闸·纠正轮（系统强制，不是建议）】：上一轮结束时，本任务仍处于「目标未达成 + 没有任何在途意图（open/running/paused 均为 0）」——硬底线被违反，探索已停摆，没有 worker 在跑也没有排队中的方向。本轮你必须立刻二选一：\n")
	b.WriteString("① 用 add_intent 派出至少一个向**未达成目标**推进、且与图中既有意图**语义不同**的新意图（同一方向针对不同资产/入口时，必须把差异写进 summary）；\n")
	if canMarkUnreachable {
		b.WriteString("② 若你判定剩余目标在当前条件下确实无法达成，用 mark_goal_unreachable 写清具体原因（标记为不可达并挂起等人工裁定，不是放弃或了结）。\n")
	}
	b.WriteString("不得以「等 worker 产出」「再观察一轮」为由既不派意图也不标记——此刻没有任何在途工作可等。")
	return b.String()
}
