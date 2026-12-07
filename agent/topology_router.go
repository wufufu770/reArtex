package agent

// 拓扑路由统一接口（任务包 reartex-agent-task-pack-v1 §6.5 / 卡 AUTO-20）。
//
// TopologyRouter.Resolve 把「任务请求的拓扑（auto/single/delegated）」与
// 「运行时三门信号（SpawnSignals，AUTO-17）」收口成「最终生效拓扑
// （single/delegated）+ SpawnDecision」：
//   - single：用户锁定 single，即便三门全满足也不派生；
//   - delegated：用户允许 delegated 不是无限派生，仍受三门条件与契约上限
//     （db.AutoMaxSpecialists=2，不含主 agent）约束；三门不满足仍落 single；
//   - auto / 空 / 带外（旧任务兼容）：交三门判定，默认解析结果 = single
//     （AUTO-16 契约）。
//
// 纪律（卡面原文，结构性满足）：拓扑判定只决定 agent 数和工作拆分，不得
// 修改授权 scope、ActionGate、删除闸、预算硬上限——本路由是纯函数，无任何
// 权限/scope/预算写触点。
//
// 卡面差异登记：骨架使用本地 ExecutionTopology 类型，本仓复用 db 包统一
// 常量（db.TaskExecutionTopologyAuto/Single/Delegated），不重建第二套
// 枚举（与 AUTO-08 同口径）。

import (
	"strings"

	"github.com/Autumn-27/artex/db"
)

// TopologyRouter 是拓扑路由统一入口。MaxSpecialists 允许宿主按阶段收紧
// 配额（如 AUTO-18 首版 SpecialistFirstBatchMax=1）；0 或超上限时均按
// db.AutoMaxSpecialists（2）封顶——路由层永不放大契约硬上限。
type TopologyRouter struct {
	MaxSpecialists int
}

// NewTopologyRouter 构造默认拓扑路由器（上限 = db.AutoMaxSpecialists）。
func NewTopologyRouter() *TopologyRouter {
	return &TopologyRouter{MaxSpecialists: db.AutoMaxSpecialists}
}

// effectiveCap 返回本路由生效的 specialist 硬上限，恒在 [1, AutoMaxSpecialists]。
func (r *TopologyRouter) effectiveCap() int {
	if r == nil || r.MaxSpecialists <= 0 || r.MaxSpecialists > db.AutoMaxSpecialists {
		return db.AutoMaxSpecialists
	}
	return r.MaxSpecialists
}

// Resolve 解析最终生效拓扑（永只返回 single 或 delegated）与派生决策。
// nil receiver 安全（按默认上限路由）。
func (r *TopologyRouter) Resolve(requested string, signals SpawnSignals) (string, SpawnDecision) {
	switch strings.TrimSpace(requested) {
	case db.TaskExecutionTopologySingle:
		return db.TaskExecutionTopologySingle, SpawnDecision{
			Spawn:     false,
			MaxAgents: 0,
			Reason:    "用户锁定 single",
		}
	case db.TaskExecutionTopologyDelegated:
		// 用户允许 delegated 不是无限派生；仍受 max 2 和三门条件约束。
		return r.resolveByGates(signals)
	default:
		// auto、空串（存量旧任务兼容）或未知值：一律交三门判定，默认 single。
		return r.resolveByGates(signals)
	}
}

func (r *TopologyRouter) resolveByGates(signals SpawnSignals) (string, SpawnDecision) {
	d := ShouldDelegate(signals)
	if !d.Spawn {
		return db.TaskExecutionTopologySingle, d
	}
	cap := r.effectiveCap()
	if d.MaxAgents > cap {
		d.MaxAgents = cap
	}
	return db.TaskExecutionTopologyDelegated, d
}
