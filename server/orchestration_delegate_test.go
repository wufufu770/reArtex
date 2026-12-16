package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

func newDelegateTestServer(t *testing.T) (*Server, *Manager) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return &Server{m: m}, m
}

func newDelegateTask(t *testing.T, m *Manager, domain string, coverage bool) (*Task, int64) {
	t.Helper()
	enabled := coverage
	task, err := m.CreateTaskWithOptions("delegate task", "delegate coverage test", db.TaskCreateOptions{CoverageEnabled: &enabled})
	if err != nil {
		t.Fatal(err)
	}
	tid, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil || tid <= 0 {
		t.Fatalf("bad task id %q: %v", task.ID, err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM graph_snapshots WHERE task_id=$1`, task.ExpID)
		_ = m.pg.DeleteTask(tid)
	})
	if _, err := m.Assets().UpsertRootDomain(db.UpsertRootDomainReq{Domain: domain}); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := m.pg.Exec(`INSERT INTO task_scope(task_id, kind, domain, source) VALUES ($1,'root_domain',$2,'manual')`, tid, domain); err != nil {
		t.Fatalf("seed task scope: %v", err)
	}
	return task, tid
}

func assertDelegateCoverageShape(t *testing.T, out map[string]any, coverage bool) {
	t.Helper()
	rawCoverage, ok := out["coverage"].(map[string]any)
	if !ok {
		t.Fatalf("coverage block missing: %#v", out["coverage"])
	}
	scope, ok := rawCoverage["scope"].([]any)
	if !ok || len(scope) == 0 {
		t.Fatalf("coverage.scope missing: %#v", rawCoverage["scope"])
	}
	row, ok := scope[0].(map[string]any)
	if !ok || row["kind"] != "root_domain" {
		t.Fatalf("unexpected scope row: %#v", scope[0])
	}
	if hc, ok := rawCoverage["host_count"].(float64); !ok || hc < 1 {
		t.Fatalf("coverage host_count missing: %#v", rawCoverage["host_count"])
	}
	_, hasDenominator := rawCoverage["denominator"]
	if coverage && !hasDenominator {
		t.Fatalf("coverage-enabled task lost denominator: %#v", rawCoverage)
	}
	if !coverage && hasDenominator {
		t.Fatalf("coverage-disabled task leaked denominator: %#v", rawCoverage)
	}
}

func TestDelegateToTaskInjectsTaskIDAndCoveragePaired(t *testing.T) {
	s, m := newDelegateTestServer(t)
	for _, tc := range []struct {
		name     string
		coverage bool
	}{
		{name: "coverage enabled", coverage: true},
		{name: "coverage disabled", coverage: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			domain := fmt.Sprintf("delegate-%t-%d.invalid", tc.coverage, time.Now().UnixNano())
			task, tid := newDelegateTask(t, m, domain, tc.coverage)
			in, err := json.Marshal(map[string]any{"task_id": task.ID})
			if err != nil {
				t.Fatal(err)
			}
			var captured *agent.ToolSet
			res, err := s.delegateToTask(context.Background(), in, func(tsx *agent.ToolSet) actool.CoreTool {
				captured = tsx
				return tsx.GraphOverviewTool()
			})
			if err != nil || res.IsError {
				t.Fatalf("delegate: err=%v result=%s", err, res.Flatten())
			}
			if captured == nil {
				t.Fatal("delegate pick callback was not called")
			}
			if got := captured.TaskID(); got == 0 || got != tid {
				t.Fatalf("delegated ToolSet taskID=%d want %d", got, tid)
			}
			if got := captured.CoverageDisabled(); got != !tc.coverage {
				t.Fatalf("delegated ToolSet coverageDisabled=%t want %t", got, !tc.coverage)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
				t.Fatalf("decode delegated graph: %v; raw=%s", err, res.Flatten())
			}
			assertDelegateCoverageShape(t, out, tc.coverage)

			graph := workflowCall(t, context.Background(), s.toolGetTaskGraph(), map[string]any{"task_id": task.ID}, false)
			var viaTool map[string]any
			if err := json.Unmarshal([]byte(graph), &viaTool); err != nil {
				t.Fatalf("decode get_task_graph: %v; raw=%s", err, graph)
			}
			assertDelegateCoverageShape(t, viaTool, tc.coverage)
		})
	}
}

func TestDelegateGraphOverviewDoesNotPolluteSharedSnapshot(t *testing.T) {
	s, m := newDelegateTestServer(t)
	for _, tc := range []struct {
		name     string
		coverage bool
	}{
		{name: "coverage enabled", coverage: true},
		{name: "coverage disabled", coverage: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			domain := fmt.Sprintf("delegate-cache-%t-%d.invalid", tc.coverage, time.Now().UnixNano())
			task, tid := newDelegateTask(t, m, domain, tc.coverage)
			// 先委派：会计算并写回该任务的共享快照缓存。
			graph := workflowCall(t, context.Background(), s.toolGetTaskGraph(), map[string]any{"task_id": task.ID}, false)
			var delegated map[string]any
			if err := json.Unmarshal([]byte(graph), &delegated); err != nil {
				t.Fatalf("decode delegated graph: %v; raw=%s", err, graph)
			}
			assertDelegateCoverageShape(t, delegated, tc.coverage)
			// 缓存里落下的快照必须与主路径同口径（含 coverage/scope；关闭态不带 denominator）。
			v, err := task.Store.SnapshotVersion()
			if err != nil {
				t.Fatalf("snapshot version: %v", err)
			}
			snap, err := task.Store.LoadSnapshot(task.Store.ID(), v)
			if err != nil || snap == nil {
				t.Fatalf("delegated call did not store task snapshot: snap=%v err=%v", snap, err)
			}
			var cached map[string]any
			if err := json.Unmarshal(snap.Snapshot, &cached); err != nil {
				t.Fatalf("decode cached snapshot: %v", err)
			}
			assertDelegateCoverageShape(t, cached, tc.coverage)
			// 主路径（同任务 planner）读共享快照，不得被委派的无 coverage 态势污染。
			main := agent.NewToolSet(task.Store, "planner")
			main.SetTaskID(tid)
			main.SetCoverageEnabled(tc.coverage)
			main.SetAssetStore(m.Assets(), m.Assets().Companies())
			mainRes, err := main.GraphOverviewTool().Call(context.Background(), json.RawMessage(`{}`), nil)
			if err != nil || mainRes.IsError {
				t.Fatalf("main path graph_overview: err=%v result=%s", err, mainRes.Flatten())
			}
			var mainOut map[string]any
			if err := json.Unmarshal([]byte(mainRes.Flatten()), &mainOut); err != nil {
				t.Fatalf("decode main path graph: %v; raw=%s", err, mainRes.Flatten())
			}
			assertDelegateCoverageShape(t, mainOut, tc.coverage)
		})
	}
}
