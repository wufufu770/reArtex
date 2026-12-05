package server

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestSupervisorDisabledDoesNotChangeClaimOrStatus(t *testing.T) {
	m, task := supervisorWireTask(t, "监督器关闭时认领照旧")
	e := &Engine{m: m}
	if e.supervisorEnabled(task) {
		t.Fatal("新建任务的监督器应默认关闭")
	}
	id, err := task.Store.AddIntent(map[string]any{"text": "照旧认领"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	got := e.claimNext(task, "work")
	if got == nil || got.ID != id {
		t.Fatalf("关闭时应能认领，得到 %#v", got)
	}
	e.noteSupervisorPlanRound(context.Background(), task, "不该写下")
	cur, err := e.supervisor().Current(context.Background(), task.ID)
	if err != nil || cur != SupPreparing {
		t.Fatalf("关闭时规划轮不应迁移，得到 %s %v", cur, err)
	}
	if st := m.TaskStatus(task.ID); st == "done" || st == "failed" {
		t.Fatalf("关闭时任务状态不应被监督器改掉，得到 %s", st)
	}
}

func TestSupervisorWireChainAndRejectsAnnouncedDone(t *testing.T) {
	m, task := supervisorWireTask(t, "监督器打开后的迁移链")
	ctx := context.Background()
	n, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetTaskSupervisorEnabled(ctx, n, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO exploration_nodes (exploration_id, kind, payload, state) VALUES ($1,'goal',$2,'open')`, task.ExpID, `{"text":"还没达成","criteria":"读到 flag"}`); err != nil {
		t.Fatal(err)
	}
	e := &Engine{m: m}
	intentID, err := task.Store.AddIntent(map[string]any{"text": "先执行"}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.claimNext(task, "work"); got != nil {
		t.Fatalf("PREPARING 不应认领，得到 #%d", got.ID)
	}
	e.noteSupervisorPlanRound(ctx, task, "一轮规划")
	got := e.claimNext(task, "work")
	if got == nil || got.ID != intentID {
		t.Fatalf("PLANNING 应认领这条意图，得到 %#v", got)
	}
	cur, err := e.supervisor().Current(ctx, task.ID)
	if err != nil || cur != SupExecuting {
		t.Fatalf("认领后应为 EXECUTING，得到 %s %v", cur, err)
	}
	hist, err := e.supervisor().History(ctx, task.ID)
	if err != nil || len(hist) < 2 || hist[0].From != SupPreparing || hist[0].To != SupPlanning || hist[1].To != SupExecuting {
		t.Fatalf("迁移链应为 PREPARING→PLANNING→EXECUTING: %+v %v", hist, err)
	}
	if e.noteSupervisorPlannerMet(ctx, task, "我宣布任务完成") {
		t.Fatal("还有未达成目标时不应进入 DONE")
	}
	if cur, _ = e.supervisor().Current(ctx, task.ID); cur == SupDone {
		t.Fatal("监督器不应进入 DONE")
	}
	if st := m.TaskStatus(task.ID); st == "done" {
		t.Fatalf("任务状态不应是 done，得到 %s", st)
	}
	var audits int
	if err := m.pg.QueryRow(`SELECT count(*) FROM audit_events WHERE action='supervisor.transition.reject' AND reason LIKE $1`, "%"+task.ID+"%").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits == 0 {
		t.Fatal("非法完成提议应写入审计")
	}
}

func TestSupervisorTimeoutFailClosedOnlyWhenEnabled(t *testing.T) {
	m, task := supervisorWireTask(t, "监督器超时")
	ctx := context.Background()
	n, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	off, offTask := supervisorWireTask(t, "监督器超时但关闭")
	if _, err := m.pg.Exec(`UPDATE explorations SET supervisor_entered_at = now() - interval '31 minutes' WHERE id=$1`, offTask.ExpID); err != nil {
		t.Fatal(err)
	}
	e := &Engine{m: m}
	e.scanSupervisorTimeouts(time.Now())
	if cur, err := e.supervisor().Current(ctx, offTask.ID); err != nil || cur != SupPreparing {
		t.Fatalf("关闭的任务超时应保持 PREPARING，得到 %s %v", cur, err)
	}
	if st := off.TaskStatus(offTask.ID); st == "failed" || st == "done" {
		t.Fatalf("关闭的任务不应被扫成终态，得到 %s", st)
	}

	if err := m.pg.SetTaskSupervisorEnabled(ctx, n, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`UPDATE explorations SET supervisor_entered_at = now() - interval '31 minutes' WHERE id=$1`, task.ExpID); err != nil {
		t.Fatal(err)
	}
	e.scanSupervisorTimeouts(time.Now())
	cur, err := e.supervisor().Current(ctx, task.ID)
	if err != nil || cur != SupFailed {
		t.Fatalf("PREPARING 超时只能进 FAILED，得到 %s %v", cur, err)
	}
	if st := m.TaskStatus(task.ID); st != "failed" {
		t.Fatalf("超时后任务应为 failed，得到 %s", st)
	}
}

func TestSupervisorDeadlineDoesNotMarkDoneWhenUnmet(t *testing.T) {
	m, task := supervisorWireTask(t, "监督器到点不许记 done")
	ctx := context.Background()
	n, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetTaskSupervisorEnabled(ctx, n, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO exploration_nodes (exploration_id, kind, payload, state) VALUES ($1,'goal',$2,'open')`, task.ExpID, `{"text":"还没达成","criteria":"读到 flag"}`); err != nil {
		t.Fatal(err)
	}
	e := &Engine{m: m}
	e.settleViaSupervisor(ctx, task, true)
	if st := m.TaskStatus(task.ID); st == "done" {
		t.Fatalf("到点且目标未达成时任务不应是 done，得到 %s", st)
	}
	cur, err := e.supervisor().Current(ctx, task.ID)
	if err != nil || cur == SupDone {
		t.Fatalf("监督器不应是 DONE，得到 %s %v", cur, err)
	}
	if cur != SupPaused && cur != SupFailed && cur != SupPlanning && cur != SupPreparing {
		t.Fatalf("到点后的监督器状态应是暂停、失败或尚未完成的阶段，得到 %s", cur)
	}
}

func TestPlannerAndMainAgentDoNotSetTaskStatus(t *testing.T) {
	for _, path := range []string{"../agent/planner.go", "../agent/mainagent.go"} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "SetTaskStatus(") || strings.Contains(string(body), "SetTaskStatusGuarded(") {
			t.Fatalf("%s 直接写任务终态", path)
		}
	}
}

func supervisorWireTask(t *testing.T, desc string) (*Manager, *Task) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	task, err := m.CreateTaskWithOptions(desc, "确认监督器", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteTask(n) })
	return m, task
}
