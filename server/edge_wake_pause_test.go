package server

// LOOP-EDGE-1（0.18.89）：任务暂停时 fireEdgeWake 不得唤醒 LLM 控制轮，
// 也不得推进水位；恢复后下一 tick 立即续跑。独立新测试文件，不改既有测试。

import (
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestEdgeWakeSkipsPausedTask(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	d := m.pg
	sc := newScheduler(&Server{m: m})
	now := time.Unix(1797900000, 0)
	sc.now = func() time.Time { return now }

	task, err := m.CreateTaskWithOptions("edge pause test", "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	idStr := task.ID
	taskID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.StartEdgeRun(taskID, "default")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM scheduler_state WHERE key=$1`, edgeWakeKey(taskID))
		_, _ = d.Exec(`DELETE FROM edge_runs WHERE task_id=$1`, taskID)
		_, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)
	})
	_ = runID

	// 暂停态：不唤醒、不写水位、pausedSkips 计数。
	if err := m.SetTaskPaused(idStr, true); err != nil {
		t.Fatal(err)
	}
	wakeBefore := schedCounters.wakeFired.Load()
	pausedBefore := schedCounters.pausedSkips.Load()
	sc.fireEdgeWake()
	if got := schedCounters.wakeFired.Load(); got != wakeBefore {
		t.Fatalf("暂停任务不得唤醒 edge_exec：wakeFired %d → %d", wakeBefore, got)
	}
	if got := schedCounters.pausedSkips.Load(); got <= pausedBefore {
		t.Fatal("暂停跳过必须有计数（可观测性）")
	}
	if raw, _ := d.GetSchedState(edgeWakeKey(taskID)); raw != "" {
		t.Fatalf("暂停时不得推进水位，实际 %q", raw)
	}

	// 恢复后（水位未推进）下一 tick 立即续跑。
	if err := m.SetTaskPaused(idStr, false); err != nil {
		t.Fatal(err)
	}
	wakeBefore = schedCounters.wakeFired.Load()
	sc.fireEdgeWake()
	if got := schedCounters.wakeFired.Load(); got != wakeBefore+1 {
		t.Fatalf("恢复后应立即唤醒：wakeFired %d → %d", wakeBefore, got)
	}
	if raw, _ := d.GetSchedState(edgeWakeKey(taskID)); raw == "" {
		t.Fatal("恢复唤醒后必须推进水位")
	}
}
