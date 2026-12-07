package agent

// AUTO-40（Phase 1 统一任务入口+Single-Agent 主循环）收口验收层。
//
// 完成条件的组合腿：写计划→关池重开（进程重启语义）→LoadPlan 节点与状态
// 齐（D-02 权威持久化恢复）→MainPentestAgent 在重开池上继续跑→节点写回
// 落库→模型宣告收尾结算→终局事件——「重启后 Plan DAG 可恢复」与「一个
// Task 由主 agent 闭环到报告」在同一测试里跨重启边界复合钉住（既有专测
// 各自单面：TestPlanDagRebuildAfterRestart 钉 rebuild 语义、
// TestMainPentestAgentRunTask 钉循环状态流——本腿补的是跨重启组合）。
//
// 卡面五条对账（引用不重复）：
//  ① server/task_intake.go 自动 Task binding = AUTO-13（server
//     TestTaskIntakeEnsureTask：创建+绑定+AUTO 判定+复用腿）。
//  ② MainPentestAgent 唯一主循环 = AUTO-11 契约（mainloop_contract.go 八项
//     职责锚点+契约测试）+AUTO-14 骨架（pentest_loop.go RunTask）。本仓双
//     面如实登记：legacy 人机接口 MainAgent（mainagent.go，人类对话）与
//     单循环 MainPentestAgent 分立；engine 常驻 worker 池接线按 AUTO-12
//     插入点表挂账 AUTO-19 不预改（live 主循环接管随 Phase 验收）。
//  ③ Planner 降级 persistence/rendering = AUTO-11 ⑥ 渐进收敛（计划读写
//     期间保留 planner.go，插入点表登记收敛路径；循环层已按原始结果自更新
//     计划节点——applyNodeUpdates）。
//  ④ D-01 Supervisor 状态机/D-02 Plan DAG 服务主 agent = MainLoopSupervisor
//     窄接口（只发事件不改 task 状态）+db.PlanStore 权威持久化。
//  ⑤ 默认不启动 worker pool/Worker 为可选 specialist = AUTO-18 配额契约+
//     AUTO-20 拓扑路由（三门不满足落 single；specialist 仅派生时出现）。
// 上下文快照恢复 = snapshot_test.go 四测（保存/裁剪/失败拒绝压缩/自动裁剪）
// +mainagent.go Chat 的 transcript Resume——引用不重复。

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestPhaseOneClosedLoopAcrossRestart(t *testing.T) {
	d := openPentestLoopDB(t)
	expID, err := d.CreateExploration("phase1 重启闭环", "验证重启后 DAG 恢复+闭环结算")
	if err != nil {
		t.Fatalf("建探索失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})
	plans := d.Plan(expID)
	mkNode := func(summary string) int64 {
		t.Helper()
		var nid int64
		if err := d.QueryRow(`INSERT INTO exploration_nodes (exploration_id, kind, payload, state)
VALUES ($1,'intent',$2,'open') RETURNING id`, expID,
			`{"summary":"`+summary+`"}`).Scan(&nid); err != nil {
			t.Fatalf("建探索节点失败: %v", err)
		}
		return nid
	}
	nodeA, nodeB := mkNode("重启腿 A"), mkNode("重启腿 B")
	for _, nid := range []int64{nodeA, nodeB} {
		if err := plans.UpsertNode(&db.PlanNode{NodeID: nid, Kind: "step"}); err != nil {
			t.Fatalf("建计划节点失败: %v", err)
		}
	}
	// 重启前的权威面：A 在跑（in_progress）、B 未动（pending 默认）。
	if err := plans.SetNodeStatus(nodeA, db.PlanNodeInProgress, -1, false); err != nil {
		t.Fatalf("置重启前状态: %v", err)
	}

	// —— 重启边界：连接池关闭重开（数据在库，D-02 权威持久化语义）。——
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no test database configured (%v)", err)
	}
	d.Close()
	d2, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("重启重开失败: %v", err)
	}
	t.Cleanup(func() { _ = d2.Close() })

	// 恢复腿：重开池上 LoadPlan 节点与状态齐（恢复的正是重启前权威态）。
	nodes, _, _, err := d2.Plan(expID).LoadPlan()
	if err != nil {
		t.Fatalf("重启后装载计划: %v", err)
	}
	byNode := map[int64]string{}
	for _, n := range nodes {
		byNode[n.NodeID] = n.Status
	}
	if len(byNode) != 2 {
		t.Fatalf("重启后应恢复 2 个计划节点, got %d (%v)", len(byNode), byNode)
	}
	if byNode[nodeA] != db.PlanNodeInProgress || byNode[nodeB] != db.PlanNodePending {
		t.Fatalf("重启后状态不符: A=%s B=%s, want in_progress/pending", byNode[nodeA], byNode[nodeB])
	}

	// —— 跨重启闭环：重开池上主循环继续跑到结算，写回落在新池。——
	task := &db.Task{ID: expID, Goal: "验证重启后 DAG 恢复+闭环结算", ExplorationID: expID}
	rt := &fakeLoopRuntime{
		turns: []MainLoopTurn{
			{NodeUpdates: []MainLoopNodeUpdate{{NodeID: nodeA, Status: db.PlanNodeCompleted}}},
			{Final: "重启后闭环：A 完成，综合报告就绪"},
		},
		finalText: "不应走到（模型已自带综合文本）",
	}
	sup := &fakeLoopSupervisor{}
	a := NewMainPentestAgent(d2.Plan(expID), rt)
	a.supervisor = sup
	text, err := a.RunTask(context.Background(), task)
	if err != nil {
		t.Fatalf("跨重启闭环 error: %v", err)
	}
	if text != "重启后闭环：A 完成，综合报告就绪" {
		t.Fatalf("最终综合文本不符: %q", text)
	}
	if len(rt.steps) != 2 || rt.steps[0].TurnNo != 1 || rt.steps[1].TurnNo != 2 {
		t.Fatalf("回合序列不符: %d 步", len(rt.steps))
	}
	if !strings.Contains(rt.steps[0].PlanSnapshot, strconv.FormatInt(nodeA, 10)) {
		t.Fatalf("重启后计划快照缺节点 %d: %s", nodeA, rt.steps[0].PlanSnapshot)
	}
	// 事件序列：非终局+终局（D-01 事件出口照常）。
	if len(sup.events) != 2 || sup.events[0] != "t1/final=false" || sup.events[1] != "t2/final=true" {
		t.Fatalf("结算事件序列不符: %v", sup.events)
	}
	// 写回腿：重启后的节点写回落在新池（A → completed）。
	nodes2, _, _, err := d2.Plan(expID).LoadPlan()
	if err != nil {
		t.Fatalf("终态装载: %v", err)
	}
	for _, n := range nodes2 {
		if n.NodeID == nodeA && n.Status != db.PlanNodeCompleted {
			t.Fatalf("重启后写回未落: A=%s, want completed", n.Status)
		}
	}
}
