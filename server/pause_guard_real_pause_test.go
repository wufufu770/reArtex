package server

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// v0.18.76（PAUSE-GUARD-REAL-1）：v0.11.1 门5 零产出守卫「转 paused 等人工确认」
// 的现场缺陷回归。原实现只写 tasks.status='paused'，既不置 paused 布尔列也不置
// 引擎暂停位，任务实际上仍在跑（UI 显 running、异常中心仍当运行中扫、goalless
// 分支重入守卫重复播报）。本用例钉住修复后的真暂停边界。
func TestPauseGuardRealPause(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "零产出守卫真暂停测试")

	if !s.engine.refuseDoneIfNoOutput(task, "测试") {
		t.Fatal("零产出应被守卫拦下（返回 true）")
	}

	// ① 回归：既有语义钉住 DB 原始 status 列必须仍是 'paused'。
	var status string
	if err := pg.QueryRow(`SELECT status FROM tasks WHERE id=$1`, task.ID).Scan(&status); err != nil {
		t.Fatalf("读 tasks.status 失败: %v", err)
	}
	if status != "paused" {
		t.Fatalf("零产出守卫应保留 tasks.status='paused'（既有 goalless_no_output_guard_test 钉住的语义；漂移会让 UI/收尾路径误判）: got %q", status)
	}

	// ② 安全边界：tasks.paused 布尔列必须落库为 true；缺了它 UI resolvedTaskStatus
	// 与异常中心 runningTasks 仍把任务当运行中，异常中心可能对其自动恢复/收尾结算。
	var paused bool
	if err := pg.QueryRow(`SELECT paused FROM tasks WHERE id=$1`, task.ID).Scan(&paused); err != nil {
		t.Fatalf("读 tasks.paused 失败: %v", err)
	}
	if !paused {
		t.Fatal("零产出守卫必须把 tasks.paused 落库为 true；缺了它 UI 会显示 running、异常中心仍把任务当运行中扫（可能自动恢复/收尾结算）")
	}

	// ③ 安全边界：引擎暂停位必须为 true 并取消在飞运行；缺了它 planner 循环的
	// IsPaused 闸不拦，goalless 分支会反复重入守卫重播【自动暂停】。
	if !s.engine.IsPaused(task.ID) {
		t.Fatal("零产出守卫必须置引擎暂停位（e.Pause）；缺了它下一轮 planner 不会被 IsPaused 闸拦住，任务可能继续执行并反复重播【自动暂停】")
	}

	// ④ 安全边界：真暂停后任务不再属于异常中心「运行中」集合（非终态、非暂停、
	// 非排队）；缺了它异常中心仍会扫描该任务并可能自动恢复/收尾结算。同时钉住
	// resolvedTaskStatus 解析为 paused（而非 running）。
	center := NewExceptionCenter(s)
	for _, rt := range center.runningTasks() {
		if rt != nil && rt.ID == task.ID {
			t.Fatal("零产出守卫真暂停后任务不应出现在 ExceptionCenter.runningTasks()；缺了它异常中心仍把任务当运行中扫，可能对其自动恢复/收尾结算")
		}
	}
	if got := s.resolvedTaskStatus(task); got != "paused" {
		t.Fatalf("零产出守卫真暂停后 resolvedTaskStatus 应为 paused（不得显示 running）: got %q", got)
	}

	// ⑤ 回归：有 fact 产出时守卫仍不拦（判定逻辑不变）。
	exp := pg.Exploration(task.ExpID)
	if _, err := exp.AddNode(db.KindFact, map[string]any{"summary": "真实写回的一条事实"}, 0, "confirmed", "work#1", nil); err != nil {
		t.Fatalf("建 fact: %v", err)
	}
	if s.engine.refuseDoneIfNoOutput(task, "测试") {
		t.Fatal("有 fact 产出不应拦（零产出守卫判定逻辑回归）")
	}

	// ⑥ 回归：只有 finding 也算产出，守卫仍不拦。
	task2 := wiringTask(t, s, "零产出守卫真暂停测试·finding")
	exp2 := pg.Exploration(task2.ExpID)
	if _, err := exp2.AddNode(db.KindFinding, map[string]any{"name": "x", "summary": "y"}, 0, "pending", "work#1", nil); err != nil {
		t.Fatalf("建 finding: %v", err)
	}
	if s.engine.refuseDoneIfNoOutput(task2, "测试") {
		t.Fatal("有 finding 产出不应拦（零产出守卫判定逻辑回归）")
	}
}
