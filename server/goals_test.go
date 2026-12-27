package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func TestCreateGoalsNilTask(t *testing.T) {
	if got := (&Server{}).createGoals(context.Background(), nil, nil); len(got) != 0 {
		t.Fatalf("nil task produced goals: %+v", got)
	}
}

// F2A-2：目标落库失败（或零目标）必须阻断引擎启动并把任务落 failed，
// 清 inflight/settling 释放并发槽；绝不留 running 占槽，也绝不放行零目标 Run 出假完成。
func TestStartTaskEngineGoalFailureReleasesSlot(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"write_error", errors.New("injected goal write failure")},
		{"zero_goals", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := taskHallTestServer(t)
			s.engine.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) {
				return &agent.Planner{}, &agent.Worker{}
			})
			created, err := s.m.CreateTaskWithOptions(fmt.Sprintf("f2a goal failure %s %s", tc.name, rngSuffix()),
				"测试目标", db.TaskCreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			taskID := created.ID
			t.Cleanup(func() { _, _ = s.m.DeleteTask(taskID, DeleteTaskOptions{}) })
			tsk, ok := s.m.Task(taskID)
			if !ok || tsk == nil {
				t.Fatal("新建任务不在内存注册表")
			}
			// 模拟 startAdmittedTask(bootstrap) 已占 inflight，并预置别的收尾方拥有的 settling：
			// bootstrap 目标落库失败不得抢先清掉该门（owner 条件由 settleTask 退出时自行清）。
			if !s.engine.beginTaskOperation(taskID) {
				t.Fatal("无法注册 inflight")
			}
			s.engine.settling.Store(taskID, true)
			if !s.occupiesConcurrencySlot(tsk) {
				t.Fatal("前置条件：running 且 ready 的任务应占并发槽")
			}

			orig := createGoalsWithErrorFn
			createGoalsWithErrorFn = func(_ *Server, _ context.Context, _ *Task, _ func(db.Activity)) ([]goalSpec, error) {
				return nil, tc.err
			}
			t.Cleanup(func() { createGoalsWithErrorFn = orig })

			// startAdmittedTask(bootstrap) 在 goroutine 中 defer decInflight 后调用 startTaskEngine。
			func() {
				defer s.engine.decInflight(taskID)
				s.startTaskEngine(tsk)
			}()

			if status := s.m.TaskStatus(taskID); status != "failed" {
				t.Fatalf("目标落库失败/零目标应落 failed，got %q", status)
			}
			if s.occupiesConcurrencySlot(tsk) {
				t.Fatal("失败任务不得再占并发槽")
			}
			if n := s.engine.inflightCount(taskID); n != 0 {
				t.Fatalf("inflight 未清零: %d", n)
			}
			if !s.engine.isSettling(taskID) {
				t.Fatal("bootstrap 失败不得抢清其它收尾 owner 的 settling 门")
			}
			// 收尾 owner 退出时自行清门。
			s.engine.settling.Delete(taskID)
			if s.engine.isSettling(taskID) {
				t.Fatal("收尾 owner 清门失败")
			}
			if s.engine.Started(taskID) {
				t.Fatal("目标阻断后不得启动引擎 Run（零产出假完成风险）")
			}
			acts, _, err := tsk.Store.ActivityList(nil, 0, 50)
			if err != nil {
				t.Fatal(err)
			}
			if tc.err != nil {
				found := false
				for _, a := range acts {
					if a.IsError && strings.Contains(a.Summary, "目标落库失败") {
						found = true
						break
					}
				}
				if !found {
					t.Fatal("目标落库失败应留 IsError 活动记录")
				}
			}
		})
	}
}
