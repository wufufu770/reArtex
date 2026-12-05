package db

import (
	"context"
	"errors"
	"testing"
)

func TestSupervisorSchemaRoundTrip(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	ctx := context.Background()
	if err := d.EnsureSupervisorSchema(); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureSupervisorSchema(); err != nil {
		t.Fatal(err)
	}

	created, err := d.CreateTask("监督器落库", "确认状态不丢", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(created.ID) })

	state, _, err := d.SupervisorSnapshot(ctx, created.ID)
	if err != nil || state != "PREPARING" {
		t.Fatalf("新建任务应为 PREPARING，得到 %s %v", state, err)
	}
	on, err := d.TaskSupervisorEnabled(ctx, created.ID)
	if err != nil || on {
		t.Fatalf("监督器默认应关闭，得到 %v %v", on, err)
	}
	hist, err := d.ListSupervisorHistory(ctx, created.ID)
	if err != nil || len(hist) != 0 {
		t.Fatalf("还没有迁移，历史应为空: %+v %v", hist, err)
	}

	from, to, applied, err := d.MutateSupervisor(ctx, created.ID, func(current string) (string, string, string, string, bool) {
		if current != "PREPARING" {
			return current, "", "", "", false
		}
		return "PLANNING", "plan_round_done", "system", "一轮规划", true
	})
	if err != nil || !applied || from != "PREPARING" || to != "PLANNING" {
		t.Fatalf("应写成 PLANNING，得到 from=%s to=%s applied=%v err=%v", from, to, applied, err)
	}
	_, _, applied, err = d.MutateSupervisor(ctx, created.ID, func(current string) (string, string, string, string, bool) {
		return "DONE", "goal_gate", "llm-proposal", "宣布完成", false
	})
	if err != nil || applied {
		t.Fatalf("拒绝的迁移不应落库: applied=%v err=%v", applied, err)
	}
	state, _, err = d.SupervisorSnapshot(ctx, created.ID)
	if err != nil || state != "PLANNING" {
		t.Fatalf("拒绝后应仍是 PLANNING，得到 %s %v", state, err)
	}
	hist, err = d.ListSupervisorHistory(ctx, created.ID)
	if err != nil || len(hist) != 1 || hist[0].From != "PREPARING" || hist[0].To != "PLANNING" || hist[0].ExplorationID != created.ExplorationID {
		t.Fatalf("历史应只有一条且 task_id 是探索 id: %+v %v", hist, err)
	}

	other, err := d.CreateTask("另一任务", "隔离", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(other.ID) })
	otherHist, err := d.ListSupervisorHistory(ctx, other.ID)
	if err != nil || len(otherHist) != 0 {
		t.Fatalf("别的任务不应看到这条历史: %+v %v", otherHist, err)
	}

	if _, err := d.Exec(`UPDATE explorations SET supervisor_state='NOPE' WHERE id=$1`, created.ExplorationID); err == nil {
		t.Fatal("非法状态应被 CHECK 拒绝")
	}

	if _, _, err := d.SupervisorSnapshot(ctx, -1); !errors.Is(err, ErrSupervisorNotFound) {
		t.Fatalf("不存在的任务应返回 ErrSupervisorNotFound，得到 %v", err)
	}

	if err := d.SetTaskSupervisorEnabled(ctx, created.ID, true); err != nil {
		t.Fatal(err)
	}
	on, err = d.TaskSupervisorEnabled(ctx, created.ID)
	if err != nil || !on {
		t.Fatalf("打开后应为 true，得到 %v %v", on, err)
	}
	state, _, err = d.SupervisorSnapshot(ctx, created.ID)
	if err != nil || state != "PLANNING" {
		t.Fatalf("打开开关不应改掉已经离开 PREPARING 的状态，得到 %s %v", state, err)
	}
}

func TestSupervisorStateSurvivesReopen(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	created, err := d.CreateTask("监督器重启", "状态还在", nil, 0, 0)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	if _, _, _, err := d.MutateSupervisor(ctx, created.ID, func(string) (string, string, string, string, bool) {
		return "EXECUTING", "intent_claimed", "system", "认领", true
	}); err != nil {
		d.Close()
		t.Fatal(err)
	}
	id := created.ID
	d.Close()

	d2 := openTestDB(t)
	defer d2.Close()
	t.Cleanup(func() { _ = d2.DeleteTask(id) })
	state, entered, err := d2.SupervisorSnapshot(ctx, id)
	if err != nil || state != "EXECUTING" || entered.IsZero() {
		t.Fatalf("重开连接后应为 EXECUTING 且有进入时间，得到 %s %v %v", state, entered, err)
	}
	hist, err := d2.ListSupervisorHistory(ctx, id)
	if err != nil || len(hist) != 1 || hist[0].To != "EXECUTING" || hist[0].Event != "intent_claimed" {
		t.Fatalf("重开后历史应还在: %+v %v", hist, err)
	}
}
