package server

// J-04（0.15.222）主动提醒——事件/调度器驱动，「出事才响」。
//
// 纪律（卡面口径）：
//   - 触发源全是已有的确定性事实（委派 blocked / deadline 到点未完成、finding
//     落库超 SLA 无人复核、项目闲置超阈值），不新增任何 LLM 判断；
//   - 驱动方式：复用 Scheduler.step() 定时 tick 加一路 dispatchPersonalReminders，
//     不起常驻 goroutine、不新增定时器进程；提醒文案由确定性模板生成；
//   - 去重：同一（类型、项目、任务）24h 内只提醒一次；此外同键存在未处理行时
//     也不重复（即便超过 24h——未处理的事实不堆叠重复提醒）。确认（ack）把行
//     置 handled：即时消除重复展示；窗口过后若事实仍在（还阻塞/还闲置），再响
//     一次是持续提醒语义，不是 bug。
//   - 投递：写 personal events 行的同时落一条 notification_events（快照复用
//     notify.Snapshot 的通用字段，FindingID=0/Severity=info）——分派与重试全部
//     走既有管线（notifier tick 的 FanOutPendingEvents → notification_deliveries
//     租约重试 → 渠道渲染），不在本文件另造投递/重试/渠道逻辑。
//   - llm_usage 全程零写入：提醒路径没有模型调用（卡面验收口径）。

import (
	"context"
	"log"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// 提醒阈值常量（初始值写死；settings 键可调但不进可热改的安全面——改键走人工）。
const (
	findingReviewSLAHours = 24 // 发现待复核：落库后 24h 无人复核即提醒
	projectIdleDays       = 7  // 项目闲置：7 天无新任务活动即提醒
	reminderDedupWindow   = 24 * time.Hour
)

// 阈值的 settings 键（可调入口；非法/<=0 值回落常量默认）。
const (
	settingFindingReviewSLA = "personal_finding_review_sla_hours"
	settingProjectIdleDays  = "personal_project_idle_days"
)

// settingHoursOr 读取可调阈值（缺省/非法回落常量）。
func settingHoursOr(pg *db.DB, key string, def int64) int64 {
	raw, ok, err := pg.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// reminderRecent 报告同键提醒是否仍处静默期：24h 窗口内有过，或存在未处理同键行。
// 读失败按「近期已提醒」处理（宁可漏响一次也不堆重复——展示位不是边界）。
func reminderRecent(pg *db.DB, eventType string, projectID, taskID *int64) bool {
	var exists bool
	err := pg.QueryRow(`
SELECT EXISTS(
  SELECT 1 FROM events
  WHERE event_type=$1
    AND (created_at > now() - make_interval(secs => $2::int) OR NOT handled)
    AND project_id IS NOT DISTINCT FROM $3
    AND task_id IS NOT DISTINCT FROM $4
)`, eventType, int(reminderDedupWindow/time.Second), projectID, taskID).Scan(&exists)
	if err != nil {
		log.Printf("[personal] 提醒去重查询失败（按已提醒处理）: %v", err)
		return true
	}
	return exists
}

// emitReminder 落 personal events 行 + notification_events（既有管线接手分派与
// 重试）。事件写失败只留日志：提醒是尽力面，不阻塞调度器 tick。
func (sc *Scheduler) emitReminder(eventType string, projectID, taskID *int64, title, body string) {
	if _, err := sc.pg.RecordPersonalEvent(eventType, projectID, taskID, mustJSONValue(map[string]any{
		"title": title, "body": body,
	})); err != nil {
		log.Printf("[personal] 提醒事件落库失败 type=%s: %v", eventType, err)
		return
	}
	// 快照复用 notify.Snapshot 通用字段：渠道渲染/过滤/重试管线全按既有语义走。
	snap := notify.Snapshot{
		Kind:      eventType,
		TaskID:    derefOrZero(taskID),
		Name:      title,
		VulnClass: "personal_reminder",
		Severity:  "info",
		Summary:   body,
	}
	if _, err := sc.pg.AddNotificationEvent(context.Background(), eventType, 0, snap); err != nil {
		log.Printf("[personal] 通知事件落库失败 type=%s: %v", eventType, err)
	}
}

func derefOrZero(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// dispatchPersonalReminders 是主动提醒的唯一入口（Scheduler.step() 每 tick 调用；
// 扫描全是便宜的确定性查询，去重挡住重复写）。pg 未就绪直接返回。
func (sc *Scheduler) dispatchPersonalReminders() {
	if sc.pg == nil {
		return
	}
	sc.remindBlockedDelegations()
	sc.remindOverdueDeadlines()
	sc.remindPendingFindings()
	sc.remindIdleProjects()
}

// remindBlockedDelegations：(a-1) 委派状态变 blocked（等审批/等人工/环境失败/
// 租约回收落 blocked，语义与 D-05 一致）。
func (sc *Scheduler) remindBlockedDelegations() {
	rows, err := sc.pg.Query(`SELECT id, project_id, task_id FROM delegations WHERE state='blocked' ORDER BY id`)
	if err != nil {
		log.Printf("[personal] 阻塞委派扫描失败: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var proj, task *int64
		if err := rows.Scan(&id, &proj, &task); err != nil {
			continue
		}
		if reminderRecent(sc.pg, "task_blocked", proj, task) {
			continue
		}
		sc.emitReminder("task_blocked", proj, task,
			"任务阻塞",
			"委派 #"+strconv.FormatInt(id, 10)+" 处于阻塞状态（等审批/等人工/环境失败）——需要 Owner 关注。")
	}
}

// remindOverdueDeadlines：(a-2) 任务 deadline 到点未完成（活任务且已过截止线）。
func (sc *Scheduler) remindOverdueDeadlines() {
	rows, err := sc.pg.Query(`
SELECT t.id, t.name, d.project_id, d.id FROM tasks t
JOIN delegations d ON d.task_id=t.id
WHERE t.deleted_at IS NULL AND t.deadline_at IS NOT NULL AND t.deadline_at < now()
  AND t.status IN ('created','running','paused')
ORDER BY t.id`)
	if err != nil {
		log.Printf("[personal] 逾期任务扫描失败: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, delegID int64
		var name string
		var proj *int64
		if err := rows.Scan(&taskID, &name, &proj, &delegID); err != nil {
			continue
		}
		task := &taskID
		if reminderRecent(sc.pg, "task_blocked", proj, task) {
			continue
		}
		label := name
		if label == "" {
			label = "任务 " + strconv.FormatInt(taskID, 10)
		}
		sc.emitReminder("task_blocked", proj, task,
			"任务逾期",
			"委派 #"+strconv.FormatInt(delegID, 10)+" 的任务「"+label+"」已过截止时间仍未完成。")
	}
}

// remindPendingFindings：(b) finding 落库超 SLA 无人复核（仍 status='pending' 即
// 无复核动作——复核动作会把状态推离 pending，这正是「判定字段」）。
func (sc *Scheduler) remindPendingFindings() {
	sla := settingHoursOr(sc.pg, settingFindingReviewSLA, findingReviewSLAHours)
	rows, err := sc.pg.Query(`
SELECT f.id, f.task_id, COALESCE(NULLIF(f.name,''), LEFT(f.summary, 60))
FROM findings f
WHERE f.status='pending' AND f.created_at < now() - make_interval(hours => $1::int)
ORDER BY f.id DESC LIMIT 100`, int(sla))
	if err != nil {
		log.Printf("[personal] 待复核发现扫描失败: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var findingID int64
		var taskID *int64
		var label string
		if err := rows.Scan(&findingID, &taskID, &label); err != nil {
			continue
		}
		// 发现 → 委派 → 项目（发现的提醒带项目锚，Owner 能定位到哪个项目出的事）。
		var proj *int64
		if taskID != nil {
			if g, err := sc.pg.DelegationByTask(*taskID); err == nil && g != nil {
				proj = g.ProjectID
			}
		}
		if reminderRecent(sc.pg, "finding_pending_review", proj, taskID) {
			continue
		}
		sc.emitReminder("finding_pending_review", proj, taskID,
			"发现待复核",
			"发现 #"+strconv.FormatInt(findingID, 10)+"（"+label+"）落库已超过 "+
				strconv.FormatInt(sla, 10)+" 小时无人复核。")
	}
}

// remindIdleProjects：(c) 项目闲置——active/paused 项目最后任务活动时间（无活动
// 回落项目自身 updated_at）超阈值。
func (sc *Scheduler) remindIdleProjects() {
	days := settingHoursOr(sc.pg, settingProjectIdleDays, projectIdleDays)
	rows, err := sc.pg.Query(`
SELECT p.id, p.name FROM personal_projects p
LEFT JOIN delegations d ON d.project_id=p.id
LEFT JOIN tasks t ON t.id=d.task_id AND t.deleted_at IS NULL
WHERE p.status IN ('active','paused')
GROUP BY p.id, p.name, p.updated_at
HAVING GREATEST(p.updated_at, COALESCE(MAX(t.updated_at), p.updated_at)) < now() - make_interval(days => $1::int)
ORDER BY p.id`, int(days))
	if err != nil {
		log.Printf("[personal] 闲置项目扫描失败: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			continue
		}
		proj := &id
		if reminderRecent(sc.pg, "project_idle", proj, nil) {
			continue
		}
		sc.emitReminder("project_idle", proj, nil,
			"项目闲置",
			"渗透测试项目「"+name+"」已超过 "+strconv.FormatInt(days, 10)+" 天无任务活动——确认是否暂停或收尾。")
	}
}
