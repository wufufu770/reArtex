package agent

// sessionmode（H-01，0.15.197）—— 单循环会话的工具面硬锁：注册层剥离 + 分发层
// 确定性拒绝 API。
//
// 分层（与 0.15.44 #12 的既有实现衔接，本文件不重做剥离、只收口语义）：
//   ① 注册层：server/assembly.go 的 ToolResolve 在 single_loop 会话上调用
//     StripSpawnTools——spawn 类工具根本不在发给模型的工具清单里（物理剥离）。
//     重放/注入的调用在 norma 分发器（third_party/norma/harness/tools.go execOne）
//     的 Tools.Get 闸就被确定性拒掉（"unknown tool"，先于一切宿主钩子）——
//     这条路径进不了 agent 层，是 Tier-0 边界，卡面骨架的「分发器返回结构化
//     错误码」在该路径不可达，如实登记（差异：错误码落在本文件的
//     CheckSpawnAllowed API + 审计留痕，模型可见文本是 norma 的确定性
//     unknown-tool 拒绝；两者都满足「不执行、无后台任务」）。
//   ② 分发层兜底：ChatAgent 在锁定的会话上把 spawn 类工具名加进
//     agentcore.Options.Disallowed——万一未来任何装配路径漏剥（工具又回到
//     清单里），permission.Evaluate 在钩子之前确定性拒绝，双保险。
//     CheckSpawnAllowed 是该语义的纯函数核（可独立测试），②的拒绝文案由
//     permission 层给出，本错误码供宿主审计/测试断言用。
//
// 工具名以仓内实际注册为准（卡面「以实际注册名为准」条款）：卡面列举的
// create_task / dispatch_task / spawn_agent 在本仓不存在，会话→任务的唯一
// 派生工具是 server/orchestration.go 的 spawn_task；propose_task_escalation
// 是 UI 提案卡（不建任务、不派生），按卡面边界条款不在剥离清单。

import (
	"fmt"
	"sort"

	actool "github.com/Autumn-27/norma/tool"
)

// SessionMode 是会话的执行模式：single_loop 会话被锁定为单循环（不可变——
// 不接受请求参数传入、不接受提示词改写；开关只有人工走 singleloop API）。
// 任务运行面（planner/worker）与本文件无关：意图派生是任务图的正常形态。
type SessionMode string

// SessionModeSingleLoop 是单循环模式（0.15.44 #12：conversations.single_loop）。
// Tasks/Group Chat/任务运行面不经过本文件的分支，不在此枚举多 agent 形态。
const SessionModeSingleLoop SessionMode = "single_loop"

// ErrSingleLoopSpawnForbidden 是单循环下派生类调用的确定性拒绝码。重放/注入
// 的 spawn 类调用不执行、不进 SoD、不进审批（拒绝即终态）；该码出现在宿主侧
// 审计与测试断言里（模型可见文本见文件头 ①② 的两条路径说明）。
const ErrSingleLoopSpawnForbidden = "ERR_SINGLE_LOOP_SPAWN_FORBIDDEN"

// forbiddenSpawnTools 是单循环会话物理剥离的工具名（代码常量，写死，不接受
// 动态传入）。卡面骨架里的 create_task/dispatch_task/spawn_agent 本仓不存在，
// 实名只有一个（登记差异，见文件头）。
var forbiddenSpawnTools = map[string]bool{
	"spawn_task": true, // server/orchestration.go：会话→任务/派生 agent 的唯一入口
}

// SingleLoopForbiddenError 是 CheckSpawnAllowed 的拒绝错误。
type SingleLoopForbiddenError struct {
	Code string // 恒 ErrSingleLoopSpawnForbidden
	Tool string
}

func (e *SingleLoopForbiddenError) Error() string {
	return e.Code + ": tool " + e.Tool + " is forbidden in single_loop sessions"
}

// CheckSpawnAllowed 报告单循环会话能否调用该工具：spawn 类一律拒绝（结构化
// 错误），其余放行。分发层兜底（②）与测试断言共用本核。
func CheckSpawnAllowed(mode SessionMode, toolName string) error {
	if mode == SessionModeSingleLoop && forbiddenSpawnTools[toolName] {
		return &SingleLoopForbiddenError{Code: ErrSingleLoopSpawnForbidden, Tool: toolName}
	}
	return nil
}

// StripSpawnTools 从工具面剥离单循环禁用的 spawn 类工具（物理剥离：模型根本
// 看不到）。mode 非 single_loop 原样返回。server/assembly.go 的 ToolResolve
// 在 0.15.44 #12 的锁定分支调用本函数（行为与原内联循环逐字节一致）。
func StripSpawnTools(tools []actool.CoreTool, mode SessionMode) []actool.CoreTool {
	if mode != SessionModeSingleLoop {
		return tools
	}
	out := tools[:0:0]
	for _, t := range tools {
		if forbiddenSpawnTools[t.Name()] {
			continue
		}
		out = append(out, t)
	}
	return out
}

// SingleLoopForbiddenToolNames 返回剥离清单（排序稳定——测试/审计/Disallowed
// 注入都要求确定性顺序）。
func SingleLoopForbiddenToolNames() []string {
	out := make([]string, 0, len(forbiddenSpawnTools))
	for k := range forbiddenSpawnTools {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DescribeForbidden 拼一条审计/日志用的拒绝说明。
func DescribeForbidden(toolName string) string {
	return fmt.Sprintf("%s: %s 在单循环会话中被硬锁（工具面已剥离；重放/注入调用确定性拒绝，不执行、不建任务）",
		ErrSingleLoopSpawnForbidden, toolName)
}
