package server

// PA-DUET-3（0.18.234）Owner 例行巡检（Routines）——挂既有 Scheduler.step()，
// 零新 goroutine / 零新定时器 / 零 LLM。
//
// 纪律（卡面口径）：
//   - 动作枚举冻结四项：check_blocked / digest_findings /
//     remind_objective_criterion / scan_token_budget；
//   - 只产 events 行与待审草稿（personal_routine_runs.draft），绝不自动创建或启动
//     渗透任务，绝不直写 tasks / delegations 状态，绝不调用引擎控制通道；
//   - 同 (routine, window) 幂等：窗口键由 UTC 时间按 interval_hours 桶确定性计算，
//     库侧 UNIQUE(routine_id, window_key) 认领去重（ON CONFLICT DO NOTHING）；
//   - 暂停/删除即时生效：每 tick 只读 enabled=true 行，认领时再验一次 enabled；
//   - SQL 失败只留日志，不伪 0 事实、不阻塞调度器 tick。

import (
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 四个确定性巡检动作（枚举即能力边界，不接受任何自由文本动作）。
const (
	routineCheckBlocked        = "check_blocked"
	routineDigestFindings      = "digest_findings"
	routineRemindObjectiveCrit = "remind_objective_criterion"
	routineScanTokenBudget     = "scan_token_budget"
	routineEventType           = "personal_routine"
	routineAuditAction         = "routine_draft_created"
)

// personalRoutineActionOrder 是动作枚举的确定性展示顺序（API 元数据与前端一致）。
var personalRoutineActionOrder = []string{
	routineCheckBlocked,
	routineDigestFindings,
	routineRemindObjectiveCrit,
	routineScanTokenBudget,
}

// PersonalRoutineActionValid 报告动作是否在冻结枚举内。
func PersonalRoutineActionValid(action string) bool {
	switch action {
	case routineCheckBlocked, routineDigestFindings, routineRemindObjectiveCrit, routineScanTokenBudget:
		return true
	}
	return false
}

// personalRoutineWindow 计算确定性 UTC 窗口键（按 interval_hours 分桶）。
// 非法间隔返回空串（调用方拒绝落账）；同一桶内任意时刻得到同一键，保证同窗口幂等。
func personalRoutineWindow(now time.Time, intervalHours int64) string {
	if intervalHours < 1 || intervalHours > 168 {
		return ""
	}
	bucket := now.UTC().Unix() / (intervalHours * 3600)
	return "h" + strconv.FormatInt(intervalHours, 10) + ":" + strconv.FormatInt(bucket, 10)
}

// PersonalRoutineFacts 是四个动作共享的只读确定性事实（全由 DB 查询填充，零 LLM）。
type PersonalRoutineFacts struct {
	BlockedDelegationIDs []int64 `json:"blocked_delegation_ids,omitempty"`
	PendingFindingIDs    []int64 `json:"pending_finding_ids,omitempty"`
	MissingCriterionIDs  []int64 `json:"missing_criterion_ids,omitempty"`
	CriticalBudgetCount  int64   `json:"critical_budget_count,omitempty"`
}

// PersonalRoutineDraft 是一次巡检产出的待审草稿（只进 events / runs.draft）。
type PersonalRoutineDraft struct {
	RoutineID   int64   `json:"routine_id"`
	Action      string  `json:"action"`
	WindowKey   string  `json:"window_key"`
	Title       string  `json:"title"`
	Body        string  `json:"body"`
	DeepLink    string  `json:"deep_link"`
	EvidenceIDs []int64 `json:"evidence_ids"`
	Status      string  `json:"status"` // 恒为 pending_review：只待人工审，不自动执行
}

// BuildPersonalRoutineDraft 是纯确定性草稿模板（零 DB、零 LLM、零副作用）。
// 四动作各自只生成只读提示与证据 ID，不产生任何状态迁移或任务创建指令。
func BuildPersonalRoutineDraft(routineID int64, action, windowKey string, facts PersonalRoutineFacts) PersonalRoutineDraft {
	d := PersonalRoutineDraft{
		RoutineID:   routineID,
		Action:      action,
		WindowKey:   windowKey,
		EvidenceIDs: []int64{},
		Status:      "pending_review",
	}
	switch action {
	case routineCheckBlocked:
		d.Title = "阻塞委派巡检草稿"
		d.Body = fmt.Sprintf("当前有 %d 条阻塞委派，等待 Owner 人工决策（不自动恢复、不自动取消）。", len(facts.BlockedDelegationIDs))
		d.DeepLink = "/function/delegations?state=blocked"
		d.EvidenceIDs = append(d.EvidenceIDs, facts.BlockedDelegationIDs...)
	case routineDigestFindings:
		d.Title = "待复核发现摘要草稿"
		d.Body = fmt.Sprintf("当前有 %d 条待复核发现，需人工复核确认（不自动标 confirmed）。", len(facts.PendingFindingIDs))
		d.DeepLink = "/function/findings"
		d.EvidenceIDs = append(d.EvidenceIDs, facts.PendingFindingIDs...)
	case routineRemindObjectiveCrit:
		d.Title = "目标判定标准待补草稿"
		d.Body = fmt.Sprintf("当前有 %d 个目标缺少可验证判定标准 criterion，需人工补齐（不自动标 met）。", len(facts.MissingCriterionIDs))
		d.DeepLink = "/function/projects"
		d.EvidenceIDs = append(d.EvidenceIDs, facts.MissingCriterionIDs...)
	case routineScanTokenBudget:
		d.Title = "Token 预算巡检草稿"
		d.Body = fmt.Sprintf("当前有 %d 条预算行触顶（≥100%%），仅提示不停止任务。", facts.CriticalBudgetCount)
		d.DeepLink = "/function/personal"
	default:
		d.Title = "未知巡检动作"
		d.Body = "动作不在冻结枚举内，已拒绝产出草稿。"
		d.DeepLink = "/function/personal"
	}
	return d
}

// collectPersonalRoutineFacts 只读采集当前确定性事实；读失败上抛（不伪 0）。
func collectPersonalRoutineFacts(pg *db.DB, action string) (PersonalRoutineFacts, error) {
	facts := PersonalRoutineFacts{}
	switch action {
	case routineCheckBlocked:
		rows, err := pg.Query(`SELECT id FROM delegations WHERE state='blocked' ORDER BY id LIMIT 100`)
		if err != nil {
			return facts, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return facts, err
			}
			facts.BlockedDelegationIDs = append(facts.BlockedDelegationIDs, id)
		}
		return facts, rows.Err()
	case routineDigestFindings:
		rows, err := pg.Query(`SELECT id FROM findings WHERE status='pending' ORDER BY id DESC LIMIT 100`)
		if err != nil {
			return facts, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return facts, err
			}
			facts.PendingFindingIDs = append(facts.PendingFindingIDs, id)
		}
		return facts, rows.Err()
	case routineRemindObjectiveCrit:
		rows, err := pg.Query(`SELECT id FROM objectives WHERE COALESCE(BTRIM(criterion),'')='' ORDER BY id LIMIT 100`)
		if err != nil {
			return facts, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return facts, err
			}
			facts.MissingCriterionIDs = append(facts.MissingCriterionIDs, id)
		}
		return facts, rows.Err()
	case routineScanTokenBudget:
		budgets, err := pg.TokenBudgets()
		if err != nil {
			return facts, err
		}
		for _, b := range budgets {
			// 全局行 TaskID="" 按具体活跃任务归因评估（与 EvaluateTokenBudget
			// 同口径），否则恒为 0 用量/ok，巡检永不触发。
			u, err := evaluatePersonalBudgetRow(pg, b)
			if err != nil {
				return facts, err
			}
			if budgetUsageCritical(u) {
				facts.CriticalBudgetCount++
			}
		}
		return facts, nil
	}
	return facts, fmt.Errorf("非法巡检动作: %q", action)
}

// dispatchPersonalRoutines 是 Scheduler.step() 内联的例行巡检入口（经
// dispatchPersonalReminders 挂既有一步，零新 goroutine）。暂停/预算触顶同样刹车。
func (sc *Scheduler) dispatchPersonalRoutines() {
	if sc.pg == nil || personalProactivePaused(sc.pg) {
		return
	}
	routines, err := sc.pg.ListPersonalRoutines()
	if err != nil {
		log.Printf("[personal] 例行巡检配置读取失败: %v", err)
		return
	}
	nowFn := sc.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	for _, ro := range routines {
		if ro == nil || !ro.Enabled || !PersonalRoutineActionValid(ro.Action) {
			continue // 暂停/删除/非法动作即时生效
		}
		window := personalRoutineWindow(now, ro.IntervalHours)
		if window == "" {
			continue
		}
		facts, err := collectPersonalRoutineFacts(sc.pg, ro.Action)
		if err != nil {
			log.Printf("[personal] 巡检 %d 事实采集失败: %v", ro.ID, err)
			continue
		}
		draft := BuildPersonalRoutineDraft(ro.ID, ro.Action, window, facts)
		// 先投递再认领：events 行是待审草稿的送达凭据，只有落库成功才占
		// (routine, window) 幂等台账；认领失败/被并发抢占则回滚刚落的事件，
		// 避免认领行永久挡住该窗口、通知失败后草稿再也不会重发。
		eventID, err := sc.pg.RecordPersonalEvent(routineEventType, nil, nil, mustJSONValue(draft))
		if err != nil {
			log.Printf("[personal] 巡检 %d 事件落库失败: %v", ro.ID, err)
			continue
		}
		claimed, err := sc.pg.ClaimPersonalRoutineRun(ro.ID, window, ro.Action, draft)
		if err != nil || !claimed {
			if err != nil {
				log.Printf("[personal] 巡检 %d 窗口 %s 认领失败（回滚事件 #%d）: %v", ro.ID, window, eventID, err)
			} else {
				log.Printf("[personal] 巡检 %d 窗口 %s 已被认领/暂停（回滚事件 #%d）", ro.ID, window, eventID)
			}
			if _, rbErr := sc.pg.Exec(`DELETE FROM events WHERE id=$1`, eventID); rbErr != nil {
				log.Printf("[personal] 巡检 %d 事件回滚失败 id=%d: %v", ro.ID, eventID, rbErr)
			}
			continue
		}
		// 只落 events 行 + 审计链：绝不创建/启动任务，绝不写任务/委派状态。
		if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "owner",
			ToolName: "personal_routine",
			Action:   routineAuditAction,
			Reason:   "例行巡检仅产待审草稿，不执行任务动作",
			Source:   "personal",
			Payload: mustJSONValue(map[string]any{
				"routine_id": ro.ID, "action": ro.Action, "window": window,
				"title": draft.Title, "evidence_ids": draft.EvidenceIDs,
			}),
		}); err != nil {
			log.Printf("[personal] 巡检 %d 审计落链失败: %v", ro.ID, err)
		}
	}
}
