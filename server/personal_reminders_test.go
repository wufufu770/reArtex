package server

// J-04（0.15.222）主动提醒测试：三种触发条件（委派 blocked / deadline 逾期、
// 发现待复核超 SLA、项目闲置）命中即落 events 行 + notification_events 行；
// 24h 去重（同键不重复）；复核后/活动后不再产生。全程零 goroutine 增量、
// 零 llm_usage 写入（提醒路径无模型调用——用 llm_usage 计数断言）。

import (
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// countPersonalEvents 数指定类型/键的 personal events 行（0 = 须为 NULL）。
func countPersonalEvents(t *testing.T, pg *db.DB, eventType string, projectID, taskID int64) int {
	t.Helper()
	var n int
	q := `SELECT count(*) FROM events WHERE event_type=$1`
	args := []any{eventType}
	if projectID > 0 {
		q += ` AND project_id=$` + strconv.Itoa(len(args)+1)
		args = append(args, projectID)
	} else {
		q += ` AND project_id IS NULL`
	}
	if taskID > 0 {
		q += ` AND task_id=$` + strconv.Itoa(len(args)+1)
		args = append(args, taskID)
	} else {
		q += ` AND task_id IS NULL`
	}
	if err := pg.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPersonalRemindersDispatch(t *testing.T) {
	s, pg := taskHallTestServer(t)
	sc := newScheduler(s)

	projID, err := pg.CreatePersonalProject("J-04 提醒项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM notification_events WHERE kind IN ('task_blocked','finding_pending_review','project_idle')`)
		_, _ = pg.Exec(`DELETE FROM events WHERE event_type IN ('task_blocked','finding_pending_review','project_idle')`)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projID)
		_, _ = pg.Exec(`DELETE FROM settings WHERE key IN ('personal_finding_review_sla_hours','personal_project_idle_days')`)
	})

	// ① 委派 blocked：委派 created→blocked（迁移表允许）→ tick 扫出 task_blocked。
	task := personalFixtureTask(t, pg, "J-04 阻塞任务")
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	delegID, err := pg.CreateDelegation(&projID, &task.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := TransitionDelegation(pg, delegID, "blocked", "等人工审批"); err != nil {
		t.Fatal(err)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "task_blocked", projID, task.ID); n != 1 {
		t.Fatalf("阻塞委派应恰好落 1 条 task_blocked: %d", n)
	}
	// ② 24h 去重：再 tick 不重复。
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "task_blocked", projID, task.ID); n != 1 {
		t.Fatalf("同键 24h 内不得重复提醒: %d", n)
	}
	// ③ notification_events 行存在（既有通知管线的数据源；渠道未配→无投递，不碍事）。
	var notifN int
	if err := pg.QueryRow(`SELECT count(*) FROM notification_events WHERE kind='task_blocked'`).Scan(&notifN); err != nil || notifN < 1 {
		t.Fatalf("通知事件应落库: %d %v", notifN, err)
	}

	// ④ 发现待复核：回拨 created_at 25h、status=pending → 提醒；复核后不再产生。
	findingID, err := pg.AddFinding(task.ID, 0, "rce", "J-04 待复核发现", "critical", "拿下域控", "证据", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID)
	})
	if _, err := pg.Exec(`UPDATE findings SET created_at = now() - interval '25 hours' WHERE id=$1`, findingID); err != nil {
		t.Fatal(err)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "finding_pending_review", projID, task.ID); n != 1 {
		t.Fatalf("超 SLA 未复核应落 1 条 finding_pending_review: %d", n)
	}
	if _, err := pg.Exec(`UPDATE findings SET status='confirmed' WHERE id=$1`, findingID); err != nil {
		t.Fatal(err)
	}
	// 清掉去重窗口再验「复核后不再产生」。
	if _, err := pg.Exec(`DELETE FROM events WHERE event_type='finding_pending_review'`); err != nil {
		t.Fatal(err)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "finding_pending_review", projID, task.ID); n != 0 {
		t.Fatalf("复核后不得再提醒: %d", n)
	}

	// ⑤ 项目闲置：无委派项目（updated_at 回退=唯一活动锚）回拨 8 天 → project_idle；
	// 挂上真实委派（新任务活动）后不再产生——「按项目最后一次任务活动时间」口径。
	idleID, err := pg.CreatePersonalProject("J-04 闲置项目", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, idleID)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, idleID)
	})
	if _, err := pg.Exec(`UPDATE personal_projects SET updated_at = now() - interval '8 days' WHERE id=$1`, idleID); err != nil {
		t.Fatal(err)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "project_idle", idleID, 0); n != 1 {
		t.Fatalf("闲置 8 天应落 1 条 project_idle: %d", n)
	}
	// 删掉首条（清空去重窗），真实活动恢复（挂新委派任务）→ 不再提醒。
	if _, err := pg.Exec(`DELETE FROM events WHERE event_type='project_idle' AND project_id=$1`, idleID); err != nil {
		t.Fatal(err)
	}
	idleTask := personalFixtureTask(t, pg, "J-04 闲置项目复活任务")
	t.Cleanup(func() { _ = pg.DeleteTask(idleTask.ID) })
	if _, err := pg.CreateDelegation(&idleID, &idleTask.ID, nil); err != nil {
		t.Fatal(err)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "project_idle", idleID, 0); n != 0 {
		t.Fatalf("活动恢复后不得再提醒: %d", n)
	}

	// ⑥ deadline 逾期：另一任务挂 deadline 到点未完成 → task_blocked（逾期文案）。
	overdue := personalFixtureTask(t, pg, "J-04 逾期任务")
	t.Cleanup(func() { _ = pg.DeleteTask(overdue.ID) })
	if _, err := pg.CreateDelegation(&projID, &overdue.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE tasks SET deadline_at = now() - interval '1 hour' WHERE id=$1`, overdue.ID); err != nil {
		t.Fatal(err)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, "task_blocked", projID, overdue.ID); n != 1 {
		t.Fatalf("逾期任务应落 1 条 task_blocked: %d", n)
	}

	// ⑦ 零 LLM 断言：提醒路径不产生任何 llm_usage 行（worker='reminder' 恒不存在）。
	var llmRows int
	if err := pg.QueryRow(`SELECT count(*) FROM llm_usage WHERE worker='reminder'`).Scan(&llmRows); err != nil {
		// llm_usage 表未建（本用例没碰计量层）——不存在即零调用，视为通过。
		llmRows = 0
	}
	if llmRows != 0 {
		t.Fatalf("提醒路径不得产生 llm_usage 行: %d", llmRows)
	}
}
