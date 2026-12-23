package db

// TASKS-API-PERF-1（0.18.133）：TaskListMetricsFor 只聚合给定任务；nil = 全部。
// 独立新文件，不改既有测试。

import "testing"

func ip(v int) *int { return &v }

func TestTaskListMetricsForScopesToIDs(t *testing.T) {
	d, taskID := valqSetup(t)
	other, err := d.CreateTask("metrics other", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(other.ID) })
	task, err := d.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}

	// 给两个任务各写一条 result 活动（token 统计的来源）。
	if _, err := d.Exploration(task.ExplorationID).AppendActivity(Activity{Worker: "w", Kind: "result", InputTokens: ip(10), OutputTokens: ip(5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exploration(other.ExplorationID).AppendActivity(Activity{Worker: "w", Kind: "result", InputTokens: ip(7), OutputTokens: ip(3)}); err != nil {
		t.Fatal(err)
	}

	got, err := d.TaskListMetricsFor([]int64{task.ExplorationID})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[task.ExplorationID]; !ok {
		t.Fatalf("应包含目标任务: %v", got)
	}
	if _, ok := got[other.ExplorationID]; ok {
		t.Fatalf("不得包含其它任务: %v", got)
	}

	all, err := d.TaskListMetricsAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all[task.ExplorationID]; !ok {
		t.Fatalf("全量应包含目标任务: %v", all)
	}
	if _, ok := all[other.ExplorationID]; !ok {
		t.Fatalf("全量应包含其它任务: %v", all)
	}

	// 空集合：明确不返回任何行（不是全量）。
	empty, err := d.TaskListMetricsFor([]int64{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("空集合应返回空: %v %v", empty, err)
	}
}
