package server

// actiongate_taskof.go —— 删除闸的任务身份解析（AUTO-55，0.18.22）。
//
// 背景：AUTO-24 装闸时 ActionGateDeps.TaskOf 留空（server/assembly.go），于是
// agent/actiongate_wiring.go 的 checkActionGate 拿到 (taskID=0, sessionID="")，
// 每一次删除请求都在 db 台账处 fail-closed —— 方向安全，但生产环境**建不出任何
// 删除审批单**，审批闭环在生产上不可达。
//
// 本文件只做一件事：把 TaskOf 接到宿主**已有**的运行上下文上，不发明新的上下文
// 传递机制（那会跨子系统，超出本卡范围）。
//
// 为什么 agent.RunInfo 是可靠来源（不是 agent 可控字段）：
//   - RunInfo 由宿主在各条 run 入口用自己手里的参数挂上 ctx，模型输入碰不到：
//     agent/planner.go:748、agent/mainagent.go:156、agent/worker.go:518
//     （均为 WithAgentKey(WithRunInfo(ctx, ...), key)）、agent/chat.go:196（合并式）。
//   - 工具调用的权限判定用的是同一个 run ctx：norma 在
//     third_party/norma/harness/tools.go:61 以 l.ctx 调 t.CheckPermissions，
//     而 l.ctx 就是本次 Query 的 run ctx（third_party/norma/harness/query.go:210）。
//     agent/toolpolicy.go:28 的角色边界副闸读 AgentKeyFrom(ctx) 依赖的正是同一条
//     链——它在生产上生效，即证明该 ctx 带着运行身份。
//   - ctx 传递链上属于 agent 包的两处派生（intercept 审阅上下文、side question
//     挂载）不丢 RunInfo，已由 agent/sod_ctx_propagation_test.go 钉住。
//
// fail-closed 如何保持：解析不出任务身份时**原样返回 (0, "")**——不伪造、不回落
// 默认值。db.CreateDeleteApproval 对 task_id<=0 直接报错（db/delete_approvals.go），
// 闸核把建单错误当基础设施故障上抛（internal/actionpolicy/gate.go 第 3 步），
// checkActionGate 转成拒绝理由 ⇒ 不建 task_id=0 的单、不静默放行。纯 chat 会话
// （RunInfo.TaskID=0）落到的正是这条腿。
//
// session_id 取 RunInfo.SessionID：任务内运行该字段为空（agent/runinfo.go 口径
// 「chat conversation id; empty for task runs」），台账列 NOT NULL DEFAULT ''
// 接受空串——如实记录，不编造会话身份。
//
// 边界：任务行是否真实存在由台账外键兜底（delete_approvals.task_id REFERENCES
// tasks(id)），伪造/已删任务号在 INSERT 处失败 ⇒ 同样 fail-closed。本卡不做额外的
// 存在性查询（不引入第二次判定面）。

import (
	"context"

	"github.com/Autumn-27/artex/agent"
)

// actionGateTaskOf 从调用上下文解析本次工具调用所属的任务身份 (taskID, sessionID)，
// 供 agent.ActionGateDeps.TaskOf 使用。ctx 上没有运行上下文时返回 (0, "")，
// 由台账 fail-closed 接管。
func actionGateTaskOf(ctx context.Context) (int64, string) {
	if ctx == nil {
		return 0, ""
	}
	ri := agent.RunInfoFrom(ctx)
	return ri.TaskID, ri.SessionID
}
