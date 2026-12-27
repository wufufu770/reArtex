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
	"fmt"
	"log"
	"strconv"
	"strings"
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

// PA-DUET-6 主动工作刹车 settings 键与 scheduler_state 水位键。
// PA-DUET-4 口径：常驻规则仅管通知/晨报频率（统一由以下 settings controls 管理，
// 与偏好白名单无关），不参与审批放行、不构成永久免审；审批/放行策略始终在既有
// trust_rules / approval_policy / toolpolicy，本面不碰。
const (
	settingProactivePaused      = "personal_proactive_paused"
	settingBriefEnabled         = "personal_brief_enabled"
	settingCheckinIntervalHours = "personal_checkin_interval_hours"
	schedStateDailyBriefDay     = "personal_daily_brief_day"
	defaultCheckinIntervalHours = int64(8)
)

// personalSettingBool 读布尔 settings 键（缺省回落 def；非法值上抛，不猜含义）。
func personalSettingBool(pg *db.DB, key string, def bool) (bool, error) {
	raw, ok, err := pg.GetSetting(key)
	if err != nil {
		return false, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, err
	}
	return v, nil
}

// settingCheckinHoursAllowed 与前端 CHECKIN_OPTIONS 保持单一枚举口径。
func settingCheckinHoursAllowed(n int64) bool {
	switch n {
	case 2, 4, 8, 12, 24:
		return true
	}
	return false
}

// settingCheckinHoursOr 读 check-in 间隔 settings 键（缺省/非法回落默认）。
func settingCheckinHoursOr(pg *db.DB) (int64, error) {
	raw, ok, err := pg.GetSetting(settingCheckinIntervalHours)
	if err != nil {
		return 0, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultCheckinIntervalHours, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || !settingCheckinHoursAllowed(n) {
		return 0, fmt.Errorf("非法 check-in 间隔 settings 值 %q（须为 2/4/8/12/24）", raw)
	}
	return n, nil
}

// budgetEvalTaskIDs 返回有实际 llm_usage 用量、且没有同周期任务级预算行的具体
// taskID：全局预算是这类任务的兜底档（与 scheduler.sweepTokenBudgets 的全局兜底
// 口径一致）。全局行的 TaskID 固定为 ""，绝不能作为归因键喂给 attributionRows。
// C-P2-2：不设 LIMIT，覆盖全部候选任务——>200 任务时截断会漏掉真正的峰值任务
// （进而漏报 critical）；按用量降序排在前也有助尽早命中高水位候选。
func budgetEvalTaskIDs(pg *db.DB, period string) ([]string, error) {
	if err := pg.EnsureTokenBudgetSchema(); err != nil {
		return nil, err
	}
	if err := pg.EnsureMetricsSchema(); err != nil {
		return nil, err
	}
	rows, err := pg.Query(`
SELECT u.task_id FROM llm_usage u
WHERE COALESCE(u.task_id,'') <> ''
  AND NOT EXISTS (
    SELECT 1 FROM token_budgets b
    WHERE b.scope='task' AND b.period=$1 AND b.task_id=u.task_id
  )
GROUP BY u.task_id
ORDER BY SUM(u.input_tokens + u.output_tokens) DESC, u.task_id DESC`, period)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// evaluatePersonalBudgetRow 按具体 taskID 归因评估一条预算行，与
// db.EvaluateTokenBudget(taskID) 的「任务级优先、全局兜底」同口径：
//   - 任务行按其自身非空 TaskID 评估；
//   - 全局行（TaskID=""）遍历有用量且无同周期任务级预算的任务，取使用率最高者
//     反映该全局行真实告警水位；无任何任务用量时显式返回零用量快照。
func evaluatePersonalBudgetRow(pg *db.DB, b db.TokenBudget) (*db.TokenBudgetUsage, error) {
	if b.Scope != db.BudgetScopeGlobal || strings.TrimSpace(b.TaskID) != "" {
		return pg.EvaluateTokenBudgetRow(b)
	}
	taskIDs, err := budgetEvalTaskIDs(pg, b.Period)
	if err != nil {
		return nil, err
	}
	var worst *db.TokenBudgetUsage
	worstRatio := -1.0
	for _, taskID := range taskIDs {
		eval := b
		eval.TaskID = taskID
		u, err := pg.EvaluateTokenBudgetRow(eval)
		if err != nil {
			return nil, err
		}
		// C-P2-2：与 db.budgetLevel / budgetUsageCritical 同口径，按
		// max(TokenRatio, CostRatio) 选「最紧水位」，避免求和口径漏报单维 critical。
		ratio := u.TokenRatio
		if u.CostRatio > ratio {
			ratio = u.CostRatio
		}
		if ratio > worstRatio {
			worst = u
			worstRatio = ratio
		}
	}
	if worst == nil {
		return &db.TokenBudgetUsage{
			Scope: b.Scope, TaskID: b.TaskID, Period: b.Period,
			TokenLimit: b.TokenLimit, CostLimit: b.CostLimitCNY, WarnRatio: b.WarnRatio,
			Level: db.BudgetLevelOK,
		}, nil
	}
	worst.TaskID = b.TaskID // 展示行仍归属全局预算
	return worst, nil
}

// budgetUsageCritical 报告一条预算评估是否达到 critical（level>=100% / 任一维使用率 >=1）。
func budgetUsageCritical(u *db.TokenBudgetUsage) bool {
	return u != nil && (u.Level == db.BudgetLevelCritical || u.TokenRatio >= 1 || u.CostRatio >= 1)
}

// personalBudgetPaused 报告是否存在预算行达到 critical（level>=100% / 任一维
// 使用率 >=1）。复用 db 度量层的归因评估（全局行按具体任务归因），与 G-06 同口径；
// 不改 quota_gate.go 的任务停止语义（预算超线只暂停主动晨报/check-in，不停止任务）。
func personalBudgetPaused(pg *db.DB) (bool, error) {
	budgets, err := pg.TokenBudgets()
	if err != nil {
		return false, err
	}
	for _, b := range budgets {
		u, err := evaluatePersonalBudgetRow(pg, b)
		if err != nil {
			return false, err
		}
		if budgetUsageCritical(u) {
			return true, nil
		}
	}
	return false, nil
}

// personalProactivePaused 是 dispatchPersonalReminders / dispatchDailyBrief 共用的
// 刹车：显式暂停位（personal_proactive_paused=true）或预算 >=100% 即暂停。
// settings / 预算读失败一律 fail-closed（按暂停处理）。
func personalProactivePaused(pg *db.DB) bool {
	if pg == nil {
		return true
	}
	paused, err := personalSettingBool(pg, settingProactivePaused, false)
	if err != nil {
		log.Printf("[personal] 暂停位读取失败（按暂停 fail-closed）: %v", err)
		return true
	}
	if paused {
		return true
	}
	budgetPaused, err := personalBudgetPaused(pg)
	if err != nil {
		log.Printf("[personal] 预算联动读取失败（按暂停 fail-closed）: %v", err)
		return true
	}
	return budgetPaused
}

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
// PA-DUET-7：落 events / notification_events 前对 title/body 过 credentialHit
// 同族确定性形状匹配，命中即占位脱敏并落审计（只记形状名、不记原文），
// 绝不外发原文；正常中文提醒零误杀。
func (sc *Scheduler) emitReminder(eventType string, projectID, taskID *int64, title, body string) {
	if sc.pg == nil {
		return
	}
	safeTitle, titleShapes := credentialRedact(title)
	safeBody, bodyShapes := credentialRedact(body)
	shapes := append(titleShapes, bodyShapes...)
	if len(shapes) > 0 {
		title, body = safeTitle, safeBody
		if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "owner",
			ToolName: "personal_reminder",
			Action:   "credential_redacted",
			Reason:   "提醒文案命中凭据特征，已占位脱敏后落库与投递（未外发原文）",
			Source:   "personal",
			Payload:  mustJSONValue(map[string]any{"event_type": eventType, "shapes": shapes}),
		}); err != nil {
			log.Printf("[personal] 提醒脱敏审计落链失败 type=%s: %v", eventType, err)
		}
	}
	// 先投递再认领：notification_events 是既有分派管线的源，只有它落库成功才写
	// 未处理 events 行（reminderRecent 的去重凭据）。若反过来先写 events，通知写
	// 失败会让该键在 24h 内且 NOT handled 期间永久被去重挡住、提醒丢失。
	// 快照复用 notify.Snapshot 通用字段：渠道渲染/过滤/重试管线全按既有语义走。
	snap := notify.Snapshot{
		Kind:      eventType,
		TaskID:    derefOrZero(taskID),
		Name:      title,
		VulnClass: "personal_reminder",
		Severity:  "info",
		Summary:   body,
	}
	notifID, err := sc.pg.AddNotificationEvent(context.Background(), eventType, 0, snap)
	if err != nil {
		log.Printf("[personal] 通知事件落库失败 type=%s: %v", eventType, err)
		return
	}
	if _, err := sc.pg.RecordPersonalEvent(eventType, projectID, taskID, mustJSONValue(map[string]any{
		"title": title, "body": body,
	})); err != nil {
		log.Printf("[personal] 提醒事件落库失败 type=%s（回滚通知事件 #%d）: %v", eventType, notifID, err)
		if _, rbErr := sc.pg.Exec(`DELETE FROM notification_events WHERE id=$1`, notifID); rbErr != nil {
			log.Printf("[personal] 通知事件回滚失败 id=%d type=%s: %v", notifID, eventType, rbErr)
		}
	}
}

func derefOrZero(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// dispatchPersonalReminders 是主动提醒与每日 Brief 的唯一入口（Scheduler.step()
// 每 tick 调用；扫描全是便宜的确定性查询，去重挡住重复写）。
// PA-DUET-6：首行检查暂停位（显式暂停或预算 level>=100%；读失败 fail-closed），
// 暂停后本 tick 产生 0 新 events / notification_events。
func (sc *Scheduler) dispatchPersonalReminders() {
	if sc.pg == nil || personalProactivePaused(sc.pg) {
		return
	}
	sc.remindBlockedDelegations()
	sc.remindOverdueDeadlines()
	sc.remindPendingFindings()
	sc.remindIdleProjects()
	// PA-DUET-2：每日 Brief 内联在既有 step() 路径上（由 step() 已调用的
	// dispatchPersonalReminders 触发），零新 goroutine、零新定时器。
	sc.dispatchDailyBrief()
	// PA-DUET-3：例行巡检同样内联在既有 step() 路径上（零新 goroutine / 零 LLM；
	// 只产 events 与待审草稿，不创建/启动任务、不写任务状态）。
	sc.dispatchPersonalRoutines()
}

// briefRecent 报告 now 之前 24h 内是否已落过每日 Brief 事件（去重兜底；读失败按已发处理）。
// 窗口上界由注入时钟给出，与 dispatchDailyBrief 同口径，避免注入时钟与 PG now() 漂移。
func briefRecent(pg *db.DB, now time.Time) (bool, error) {
	var exists bool
	err := pg.QueryRow(`
SELECT EXISTS(
  SELECT 1 FROM events
  WHERE event_type=$1 AND created_at > $2
)`, briefEventType, now.Add(-reminderDedupWindow)).Scan(&exists)
	if err != nil {
		return true, err
	}
	return exists, nil
}

// dispatchDailyBrief 每日一次内联生成确定性 Brief（1 天 UTC 水位 + 24h 事件去重）。
// 首行检查暂停位；恢复不补发历史窗口（只跑当前这一 tick，不遍历错过天数）。
// 只落 events 表（不写 notification_events / llm_usage，无需扩 notify.EventKinds）。
func (sc *Scheduler) dispatchDailyBrief() {
	if sc.pg == nil || personalProactivePaused(sc.pg) {
		return
	}
	enabled, err := personalSettingBool(sc.pg, settingBriefEnabled, true)
	if err != nil || !enabled {
		if err != nil {
			log.Printf("[personal] 每日 Brief 开关读取失败（按关闭 fail-closed）: %v", err)
		}
		return
	}
	nowFn := sc.now
	if nowFn == nil {
		nowFn = time.Now
	}
	day := nowFn().UTC().Format("2006-01-02")
	last, err := sc.pg.GetSchedState(schedStateDailyBriefDay)
	if err != nil {
		log.Printf("[personal] 每日 Brief 水位读取失败: %v", err)
		return
	}
	if last == day {
		return
	}
	recent, err := briefRecent(sc.pg, nowFn())
	if err != nil {
		log.Printf("[personal] 每日 Brief 去重查询失败: %v", err)
		return
	}
	if recent {
		// 24h 去重窗口内已发过（例如 D 日 23:55 发过、D+1 日 00:00 首个 tick）：
		// 不推进日期水位，否则次日 Brief 会被永久吞掉；等窗口过期后照常发当日 Brief。
		return
	}
	now := nowFn()
	brief, err := BuildDailyBrief(sc.pg, now)
	if err != nil {
		// SQL 失败不写水位、不伪 0 空 Brief；下一 tick 重试。
		log.Printf("[personal] 每日 Brief 构建失败（不落空事件）: %v", err)
		return
	}
	if _, err := sc.pg.RecordPersonalEvent(briefEventType, nil, nil, briefPayload(brief)); err != nil {
		log.Printf("[personal] 每日 Brief 事件落库失败: %v", err)
		return
	}
	// 水印按实际发送日（注入时钟的 UTC 日期）写在事件成功之后；写失败时下 tick 由 briefRecent 去重兜住。
	if err := sc.pg.SetSchedState(schedStateDailyBriefDay, now.UTC().Format("2006-01-02")); err != nil {
		log.Printf("[personal] 每日 Brief 水位写入失败: %v", err)
	}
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
			log.Printf("[personal] 阻塞委派扫描行解析失败: %v", err)
			return
		}
		if reminderRecent(sc.pg, "task_blocked", proj, task) {
			continue
		}
		sc.emitReminder("task_blocked", proj, task,
			"任务阻塞",
			"委派 #"+strconv.FormatInt(id, 10)+" 处于阻塞状态（等审批/等人工/环境失败）——需要 Owner 关注。")
	}
	if err := rows.Err(); err != nil {
		log.Printf("[personal] 阻塞委派扫描迭代失败: %v", err)
		return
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
			log.Printf("[personal] 逾期任务扫描行解析失败: %v", err)
			return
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
	if err := rows.Err(); err != nil {
		log.Printf("[personal] 逾期任务扫描迭代失败: %v", err)
		return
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
			log.Printf("[personal] 待复核发现扫描行解析失败: %v", err)
			return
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
	if err := rows.Err(); err != nil {
		log.Printf("[personal] 待复核发现扫描迭代失败: %v", err)
		return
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
			log.Printf("[personal] 闲置项目扫描行解析失败: %v", err)
			return
		}
		proj := &id
		if reminderRecent(sc.pg, "project_idle", proj, nil) {
			continue
		}
		sc.emitReminder("project_idle", proj, nil,
			"项目闲置",
			"渗透测试项目「"+name+"」已超过 "+strconv.FormatInt(days, 10)+" 天无任务活动——确认是否暂停或收尾。")
	}
	if err := rows.Err(); err != nil {
		log.Printf("[personal] 闲置项目扫描迭代失败: %v", err)
		return
	}
}
