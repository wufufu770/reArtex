package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 0.18.85：验证队列在审期间不得被收尾/暂停饿死。
//
// 钉住四点：
//  1. queued/leased 且 attempts < max_attempts 的在审验证使 maybePauseNoProgress 不暂停；
//  2. 有在审验证时 noteWrapupRoundResult 不递增 wrapupRounds、不落 done、且不遗留锁；
//  3. 在审验证为 0 时行为与改动前一致（回归）；
//  4. attempts >= max_attempts、非在审状态、非本任务的队列行都不计入在审。
//
// 口径红线：新增 InFlightValidation 字段只作闸门，不改变 Count / MaxID / MaxUpdated。

func valstallAddFinding(t *testing.T, pg *db.DB, taskID int64, label string) int64 {
	t.Helper()
	var fid int64
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker, status)
VALUES ($1,'valstall-test',$2,'high',$2,'evidence','valstall-test','pending')
RETURNING id`, taskID, label).Scan(&fid); err != nil {
		t.Fatalf("建 finding %q: %v", label, err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, fid) })
	return fid
}

func valstallQueueRow(t *testing.T, pg *db.DB, findingID int64, status string, attempts, maxAttempts int) int64 {
	t.Helper()
	var qid int64
	if err := pg.QueryRow(`
INSERT INTO finding_validation_queue(finding_id, status, attempts, max_attempts)
VALUES ($1,$2,$3,$4) RETURNING id`, findingID, status, attempts, maxAttempts).Scan(&qid); err != nil {
		t.Fatalf("建验证队列行: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM finding_validation_queue WHERE id=$1`, qid) })
	return qid
}

// 在审验证（queued / leased，attempts < max_attempts）使无进展自动暂停不触发；
// 且快照 Count 仍为 0（在审不是有效产出）。队列行落定后按原逻辑暂停。
func TestProgressStallInFlightValidationBlocksAutoPause(t *testing.T) {
	for _, status := range []string{db.ValidationQueued, db.ValidationLeased} {
		t.Run(status, func(t *testing.T) {
			s, pg := wiringServer(t)
			task := wiringTask(t, s, "在审验证保护-"+status)
			setStallThresholds(t, pg, "1", "1440")
			taskID := wiringTaskID(t, task)

			fid := valstallAddFinding(t, pg, taskID, "在审-"+status)
			qid := valstallQueueRow(t, pg, fid, status, 0, 3)

			snap, err := queryEffectiveOutput(task)
			if err != nil {
				t.Fatalf("查有效产出快照: %v", err)
			}
			if snap.Count != 0 {
				t.Fatalf("在审验证不得计入有效产出 Count，got %d", snap.Count)
			}
			if snap.InFlightValidation != 1 {
				t.Fatalf("在审验证应计 1 条，got %d", snap.InFlightValidation)
			}

			if s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
				t.Fatal("有在审验证时不得触发自动暂停")
			}
			if s.engine.maybePauseNoProgress(task, progressBoundarySettlement) {
				t.Fatal("有在审验证时结算边界也不得触发自动暂停")
			}
			paused, st := stallTaskFlags(t, pg, task.ID)
			if paused || st == "done" || st == "timeout" {
				t.Fatalf("在审验证期间不应暂停/终态：paused=%v status=%q", paused, st)
			}

			// 队列行落定 ⇒ 不再在审，按改动前逻辑达到阈值即暂停（回归）。
			if _, err := pg.Exec(`UPDATE finding_validation_queue SET status='done' WHERE id=$1`, qid); err != nil {
				t.Fatalf("置队列行 done: %v", err)
			}
			snap, err = queryEffectiveOutput(task)
			if err != nil {
				t.Fatalf("重查有效产出快照: %v", err)
			}
			if snap.InFlightValidation != 0 {
				t.Fatalf("队列行落定后不应再计入在审，got %d", snap.InFlightValidation)
			}
			if !s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
				t.Fatal("在审验证清空后达到阈值应恢复触发暂停（回归）")
			}
			paused, st = stallTaskFlags(t, pg, task.ID)
			if !paused {
				t.Fatal("触发后任务应进入 paused")
			}
			if st == "done" || st == "timeout" {
				t.Fatalf("无进展暂停不得写 done/timeout，got %q", st)
			}
		})
	}
}

// 有在审验证时 noteWrapupRoundResult 不递增 wrapupRounds、不落 done、不暂停，
// 且返回前解锁（后续调用/取锁不阻塞）；在审清空后两轮照旧收尾。
func TestWrapupRoundDefersWhileValidationInFlight(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "在审验证推迟收尾")
	// 阈值放宽，避免无进展暂停干扰收尾断言路径。
	setStallThresholds(t, pg, "1440", "1440")
	taskID := wiringTaskID(t, task)

	// 连续零写回意图进入 C4 收尾评估。
	for i := 0; i < stagnationThreshold; i++ {
		addStallIntent(t, task, fmt.Sprintf("零写回意图-%d", i), "open")
		s.engine.noteIntentWriteBack(task, agent.WriteCounts{})
	}
	st := stallSnapshot(t, s.engine, task.ID)
	if !st.wrapup || st.wrapupRounds != 0 {
		t.Fatalf("应进入 wrapup 且 wrapupRounds=0，got wrapup=%v rounds=%d", st.wrapup, st.wrapupRounds)
	}

	fid := valstallAddFinding(t, pg, taskID, "在审验证-finding")
	qid := valstallQueueRow(t, pg, fid, db.ValidationQueued, 0, 3)

	before, _ := task.Store.CountIntents()
	s.engine.noteWrapupRoundResult(task, before)
	st = stallSnapshot(t, s.engine, task.ID)
	if st.wrapupRounds != 0 {
		t.Fatalf("有在审验证时不得递增 wrapupRounds，got %d", st.wrapupRounds)
	}
	if !st.wrapup {
		t.Fatal("有在审验证时 wrapup 态应保持")
	}
	paused, status := stallTaskFlags(t, pg, task.ID)
	if paused || status == "done" || status == "timeout" {
		t.Fatalf("有在审验证时不得暂停/落终态：paused=%v status=%q", paused, status)
	}

	// 不得遗留 stagnationMu：另起 goroutine 取锁，超时即死锁。
	locked := make(chan struct{})
	go func() {
		s.engine.stagnationMu.Lock()
		s.engine.stagnationMu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(3 * time.Second):
		t.Fatal("noteWrapupRoundResult 提前返回后遗留 stagnationMu（死锁）")
	}

	// 后续调用同样不阻塞、仍不递增。
	before, _ = task.Store.CountIntents()
	s.engine.noteWrapupRoundResult(task, before)
	st = stallSnapshot(t, s.engine, task.ID)
	if st.wrapupRounds != 0 {
		t.Fatalf("在审期间重复调用仍不得递增 wrapupRounds，got %d", st.wrapupRounds)
	}

	// 在审清空 ⇒ 行为与改动前一致：两轮后 done(concluded)。
	if _, err := pg.Exec(`UPDATE finding_validation_queue SET status='done' WHERE id=$1`, qid); err != nil {
		t.Fatalf("置队列行 done: %v", err)
	}
	before, _ = task.Store.CountIntents()
	s.engine.noteWrapupRoundResult(task, before)
	st = stallSnapshot(t, s.engine, task.ID)
	if st.wrapupRounds != 1 {
		t.Fatalf("在审清空后第 1 轮应计 wrapupRounds=1，got %d", st.wrapupRounds)
	}
	before, _ = task.Store.CountIntents()
	s.engine.noteWrapupRoundResult(task, before)
	st = stallSnapshot(t, s.engine, task.ID)
	if st.wrapupRounds != wrapupConcludeRounds {
		t.Fatalf("在审清空后第 2 轮应到 %d，got %d", wrapupConcludeRounds, st.wrapupRounds)
	}
	_, status = stallTaskFlags(t, pg, task.ID)
	if status != "done" {
		t.Fatalf("在审清空后收尾应落 done（回归），got %q", status)
	}
}

// attempts >= max_attempts、非 queued/leased 状态、非本任务的队列行都不计入在审；
// 不被计入的队列行不阻止本任务按原逻辑暂停。
func TestValidationInFlightFilteringAndTaskIsolation(t *testing.T) {
	s, pg := wiringServer(t)
	taskA := wiringTask(t, s, "验证过滤-任务A")
	taskB := wiringTask(t, s, "验证过滤-任务B")
	setStallThresholds(t, pg, "1", "1440")
	taskAID := wiringTaskID(t, taskA)
	taskBID := wiringTaskID(t, taskB)

	// 任务A：attempts 已到 max_attempts（不应计入） + 非在审状态 done（不应计入）。
	fidAMax := valstallAddFinding(t, pg, taskAID, "达上限")
	valstallQueueRow(t, pg, fidAMax, db.ValidationQueued, 3, 3)
	fidADone := valstallAddFinding(t, pg, taskAID, "已done")
	valstallQueueRow(t, pg, fidADone, db.ValidationDone, 0, 3)
	// 任务B：queued 且 attempts < max_attempts（属于 B，不应影响 A）。
	fidB := valstallAddFinding(t, pg, taskBID, "任务B在审")
	valstallQueueRow(t, pg, fidB, db.ValidationQueued, 0, 3)

	snapA, err := queryEffectiveOutput(taskA)
	if err != nil {
		t.Fatalf("查任务A快照: %v", err)
	}
	if snapA.InFlightValidation != 0 {
		t.Fatalf("attempts>=max/非在审/非本任务均不应计入任务A在审，got %d", snapA.InFlightValidation)
	}
	if snapA.Count != 0 {
		t.Fatalf("在审队列行不得计入有效产出 Count，got %d", snapA.Count)
	}
	snapB, err := queryEffectiveOutput(taskB)
	if err != nil {
		t.Fatalf("查任务B快照: %v", err)
	}
	if snapB.InFlightValidation != 1 {
		t.Fatalf("任务B应计 1 条在审，got %d", snapB.InFlightValidation)
	}

	// 任务A 无在审 ⇒ 达到阈值应暂停（不被 B 的在审行误保护）。
	if !s.engine.maybePauseNoProgress(taskA, progressBoundaryPlanning) {
		t.Fatal("任务A 无在审验证时应按原逻辑触发暂停")
	}
	pausedB, statusB := stallTaskFlags(t, pg, taskB.ID)
	if pausedB || statusB == "done" || statusB == "timeout" {
		t.Fatalf("任务B 不应被任务A的暂停波及：paused=%v status=%q", pausedB, statusB)
	}
}
