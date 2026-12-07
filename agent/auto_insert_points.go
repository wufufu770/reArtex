package agent

// AUTO 插入点现状核对（任务包 reartex-agent-task-pack-v1 §5.2 / 卡 AUTO-12）。
//
// 卡面给出九个模块的调整方式与目标（MainPentestAgent 主循环的落位图）。
// 本文件是对该表的仓库现状核对与承接登记：每行标注 已实现/部分实现/待核对
// 与承接卡，auto_insert_points_test.go 按表内路径逐个盘的存在性做磁盘级
// 验证——表里写的模块被改名/移动而表未更新 = 测试红。
//
//	原模块                     现状    调整与承接
//	─────────────────────────────────────────────────────────────────────
//	agent/mainagent.go         部分    唯一 LLM 主循环入口；single_loop 模式
//	                                   已走单循环（sessionmode/chat），任务级
//	                                   RunTask 收口随 AUTO-14。
//	agent/planner.go           部分    plan 结构/意图建议/读写保留；独立
//	                                   planner LLM 回合的移除是渐进迁移面
//	                                   （AUTO-14，不删现有能力）。
//	db/plan_dag.go             已实现  主 agent 所需 read/write 方法齐全
//	                                   （LoadPlan/UpsertNode/SetNodeStatus/
//	                                   ReadyNodes/AddEdge/Checkpoint/Rebuild），
//	                                   无需新增——MainAgent 直接复用。
//	server/supervisor.go       已实现  D-01 确定性任务状态机在位；对 legacy
//	                                   session/task binding 统一生效口径随
//	                                   AUTO-13/40（task_intake 接线时核对）。
//	server/engine.go           待核对  「single 拓扑默认不启常驻 worker 池」
//	                                   的现状核对与调整随 AUTO-19（D-04），
//	                                   本卡不预改 engine 行为。
//	agent/worker.go            已实现  specialist 执行器在位；共享 ToolPolicy/
//	                                   ActionGate/SoD 管道的逐项审计随
//	                                   AUTO-18（设计原则卡）。
//	agent/deferred.go          已实现  渐进披露（H-09/H-11 交付）保留强化；
//	                                   norma 侧 third_party/norma/tool/
//	                                   deferred.go 同状态（Tier-0 面不触碰）。
//	agent/compact.go           已实现  H-07 上下文压缩+活动发现 verbatim
//	                                   保留在位，主循环直接复用。
//	agent/budget.go            已实现  H-05 预算在位；**卡面冲突登记（待作者
//	                                   拍板）**：卡面「按任务 difficulty+depth
//	                                   计算预算」vs 本仓预算=操作员 G-06
//	                                   token_budgets 配置行（任务级优先全局
//	                                   兜底）硬上限——按 AUTO-18/20「预算硬
//	                                   上限不被自动面放大」纪律，AUTO-10 的
//	                                   TokenBudgetFactor 暂不接入 IntentBudget
//	                                   （放大操作员上限属语义变更，须拍板后
//	                                   另行迁移；80% 提示/100% 冻结/最终综合
//	                                   三闸现行行为不变）。
//
// 差异总登记：本卡只做现状核对与承接登记，不改任何运行行为——行为面改动
// 分别由承接卡交付（AUTO-13/14/18/19）。

// autoInsertPoints 是插入点表的机器可读投影（测试按行做磁盘存在性验证；
// 路径相对仓库根，测试内换算）。承接卡列为字符串注记，不做调度用。
type autoInsertPoint struct {
	path     string // 仓库内相对路径（磁盘验证目标）
	status   string // 已实现 / 部分 / 待核对
	nextCard string // 承接卡（AUTO-xx 或「无」= 本卡已闭合）
}

var autoInsertPoints = []autoInsertPoint{
	{"agent/mainagent.go", "部分", "AUTO-14"},
	{"agent/planner.go", "部分", "AUTO-14"},
	{"db/plan_dag.go", "已实现", "无"},
	{"server/supervisor.go", "已实现", "AUTO-13/40"},
	{"server/engine.go", "待核对", "AUTO-19"},
	{"agent/worker.go", "已实现", "AUTO-18"},
	{"agent/deferred.go", "已实现", "无"},
	{"third_party/norma/tool/deferred.go", "已实现", "无"},
	{"agent/compact.go", "已实现", "无"},
	{"agent/budget.go", "已实现", "预算冲突登记（本文件头部）"},
}
