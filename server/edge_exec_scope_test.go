package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// 红断言：edge_exec 全套工具仅以服务端 RunInfo.TaskID 为目标，
// 拒绝模型自报跨任务 task_id 与任意 stop_reason。
func TestEdgeExecToolsRejectCrossTaskAnchor(t *testing.T) {
	s, pg := taskHallTestServer(t)
	taskA := taskHallCreateTask(t, pg, "edge-exec-a")
	taskB := taskHallCreateTask(t, pg, "edge-exec-b")
	ctxB := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskB.ID})

	for _, tc := range []struct {
		name string
		call func(context.Context, json.RawMessage) (string, bool)
		in   string
	}{
		{"edge_init_cells", func(c context.Context, in json.RawMessage) (string, bool) {
			r, e := s.toolEdgeInitCells().Call(c, in, nil)
			if e != nil { t.Fatal(e) }
			return r.Flatten(), !r.IsError
		}, `{"task_id":` + itoa(taskA.ID) + `,"cells":["neg:1"]}`},
		{"edge_dispatch", func(c context.Context, in json.RawMessage) (string, bool) {
			r, e := s.toolEdgeDispatch().Call(c, in, nil)
			if e != nil { t.Fatal(e) }
			return r.Flatten(), !r.IsError
		}, `{"task_id":` + itoa(taskA.ID) + `,"cell_id":"neg:1","summary":"x","observation_basis":"y","predicted_vulnclass":"info_disclosure","prediction":"p","falsifier":"f"}`},
		{"edge_conclude", func(c context.Context, in json.RawMessage) (string, bool) {
			r, e := s.toolEdgeConclude().Call(c, in, nil)
			if e != nil { t.Fatal(e) }
			return r.Flatten(), !r.IsError
		}, `{"task_id":` + itoa(taskA.ID) + `,"summary":"x","stop_reason":"criterion_stalled"}`},
		{"edge_switch", func(c context.Context, in json.RawMessage) (string, bool) {
			r, e := s.toolEdgeSwitch().Call(c, in, nil)
			if e != nil { t.Fatal(e) }
			return r.Flatten(), !r.IsError
		}, `{"task_id":` + itoa(taskA.ID) + `,"reason":"x"}`},
	} {
		if out, ok := tc.call(ctxB, json.RawMessage(tc.in)); ok || !strings.Contains(out, "拒绝跨任务") {
			t.Fatalf("%s 必须拒绝跨任务 task_id: ok=%v out=%s", tc.name, ok, out)
		}
	}
	// 无 RunInfo 上下文同样 fail-closed。
	if r, e := s.toolEdgeConclude().Call(context.Background(), json.RawMessage(`{"task_id":`+itoa(taskB.ID)+`,"summary":"x"}`), nil); e != nil || !r.IsError {
		t.Fatalf("无运行上下文的 edge_conclude 必须 fail-closed: err=%v res=%v", e, r)
	}
	// 任意 stop_reason 拒绝。
	if r, e := s.toolEdgeConclude().Call(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskB.ID}),
		json.RawMessage(`{"task_id":`+itoa(taskB.ID)+`,"summary":"x","stop_reason":"custom_free_text"}`), nil); e != nil || !r.IsError || !strings.Contains(r.Flatten(), "白名单") {
		t.Fatalf("自由 stop_reason 必须拒绝: err=%v res=%v", e, r)
	}
}
