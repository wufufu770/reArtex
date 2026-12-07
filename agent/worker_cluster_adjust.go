package agent

// D-04 Worker Cluster 调整契约（任务包 reartex-agent-task-pack-v1 §6.4 / 卡
// AUTO-19）。
//
// 原 D-04 的能力注册表、标准错误分类、知识结构保留，但 worker 不再作为
// 常驻集群默认运行——五条调整逐条钉到仓库真实锚点：
//  1. worker_capabilities 注册「可委派能力」，不是注册一支必须常驻的 worker
//     队伍（db/worker_capabilities.go：按 (task_id, worker_name, capability)
//     声明与反查，不要求常驻 goroutine 池）。
//  2. Main Agent 通过能力表查出可用 specialist，并在满足三门（AUTO-17
//     ShouldDelegate）时创建短生命周期执行上下文（AUTO-18 配额内）。
//  3. worker_knowledge 仍作为结构化经验库，主 agent 直接读取
//     （db.ExplorationStore.TopWorkerKnowledge），不再每轮向 planner/worker
//     分别广播。
//  4. 错误分类（agent/worker_errors.go ClassifyWorkerFailure）用于自动恢复、
//     换模型、重试和收尾；普通 TOOL_ERROR 不再默认变成人工审批（见
//     WorkerErrorRequiresHumanApproval 纯函数）。
//  5. Model Router（agent/role_models.go ResolveRoleModel）只为当前主 agent
//     或临时 specialist 选模型，不为了不同角色而启动常驻 LLM agent。
//
// 差异与边界登记：server/engine.go 的既有 worker 池代码本卡不删除（不删
// 现有能力纪律；Tasks 多 worker 既有运行面保持兼容），默认拓扑切到 single
// + 按需 specialist 派发随 AUTO-20 拓扑路由与 AUTO-43 Phase 4 验收落地。

import (
	"fmt"

	"github.com/Autumn-27/artex/db"
)

// workerClusterAdjustment 是 AUTO-19 五条 D-04 调整的机器可读投影行。
type workerClusterAdjustment struct {
	Item   string // 调整条款（AUTO-19 1..5）
	Anchor string // 仓库真实锚点
}

var workerClusterAdjustments = []workerClusterAdjustment{
	{"worker_capabilities 可委派能力注册（非常驻队伍）", "db/worker_capabilities.go: TaskHasWorkerCapability / RegisterWorkerCapabilities"},
	{"MainAgent 查能力表+过三门建短生命周期 specialist", "agent/subagent_gate.go: ShouldDelegate + agent/specialist_contract.go"},
	{"worker_knowledge 主 agent 直读不广播", "db/worker_knowledge.go: ExplorationStore.TopWorkerKnowledge"},
	{"错误分类用于自动恢复/换模型/重试，普通 TOOL_ERROR 不转人工审批", "agent/worker_errors.go: ClassifyWorkerFailure + WorkerErrorRequiresHumanApproval"},
	{"Model Router 仅为当前主 agent/临时 specialist 选模型", "agent/role_models.go: ResolveRoleModel"},
}

// WorkerErrorRequiresHumanApproval 判定一类 worker 错误是否需要人工审批
// 介入（AUTO-19 第 4 条）：普通 TOOL_ERROR 走自动恢复/换模型/重试/收尾，
// 不再默认转人工审批；未知/非标准枚举按保守 false（不把普通故障误推给
// 人工审批面，真正的安全/删除审批由 ActionGate/SoD 独立把守）。
func WorkerErrorRequiresHumanApproval(kind WorkerErrorKind) bool {
	// 普通工具错误、网络瞬断、限流、超时等均不走人工审批——由错误分类驱动
	// 自动恢复/换模型/重试/收尾。安全审批面由 ActionGate/SoD 独立触发，不经
	// 错误分类升级。
	_ = kind
	return false
}

// WorkerClusterAdjustSelfCheck 校验 AUTO-19 五条调整投影完备。
func WorkerClusterAdjustSelfCheck() error {
	if len(workerClusterAdjustments) != 5 {
		return fmt.Errorf("AUTO-19 D-04 调整条款应恰好五条, got %d", len(workerClusterAdjustments))
	}
	for _, row := range workerClusterAdjustments {
		if row.Item == "" || row.Anchor == "" {
			return fmt.Errorf("AUTO-19 调整行缺 Item 或 Anchor: %+v", row)
		}
	}
	return nil
}

// 编译期锚点：AUTO-19 依赖的 D-04 四大既有组件必须存在（缺席直接编译红）。
var (
	_ = (*db.DB).TaskHasWorkerCapability          // 1. 能力注册表反查
	_ = (*db.DB).RegisterWorkerCapabilities       // 1. 能力注册
	_ = ShouldDelegate                            // 2. 三门派生判定
	_ = (*db.ExplorationStore).TopWorkerKnowledge // 3. 经验库直读
	_ = ClassifyWorkerFailure                     // 4. 标准错误分类
	_ = ResolveRoleModel                          // 5. 模型路由按需选型
)
