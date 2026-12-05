package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// supervisorByEngine 把落库监督器挂在引擎上，不往 Engine 结构体加字段。
// 关闭开关时这些对象不会被用到。
var supervisorByEngine sync.Map

func (e *Engine) supervisor() *Supervisor {
	if e == nil || e.m == nil || e.m.pg == nil {
		return nil
	}
	if v, ok := supervisorByEngine.Load(e); ok {
		return v.(*Supervisor)
	}
	sup, err := NewPGSupervisor(e.m.pg)
	if err != nil {
		log.Printf("[supervisor] 装配失败，按关闭处理: %v", err)
		return nil
	}
	sup.GoalsMet = e.supervisorGoalsMet
	sup.OnReject = e.auditSupervisorReject
	sup.OnTerminal = e.syncSupervisorTerminal
	actual, _ := supervisorByEngine.LoadOrStore(e, sup)
	return actual.(*Supervisor)
}

// supervisorEnabled 报告这个任务是否交给监督器。
// 读失败按关闭：不能因为一次查询失败就改变正在跑的循环。
func (e *Engine) supervisorEnabled(t *Task) bool {
	if e == nil || t == nil || e.m == nil || e.m.pg == nil {
		return false
	}
	if !SupervisorScopeAllows(SupScopeTask) {
		return false
	}
	n, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || n <= 0 {
		return false
	}
	on, err := e.m.pg.TaskSupervisorEnabled(context.Background(), n)
	if err != nil {
		log.Printf("[supervisor] task %s 读取开关失败，按关闭处理: %v", t.ID, err)
		return false
	}
	return on
}

func (e *Engine) supervisorCurrent(t *Task) (SupervisorState, error) {
	sup := e.supervisor()
	if sup == nil || t == nil {
		return "", fmt.Errorf("监督器未装配")
	}
	return sup.Current(context.Background(), t.ID)
}

func (e *Engine) supervisorGoalsMet(_ context.Context, taskID string) (bool, error) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return false, fmt.Errorf("监督器缺少数据库")
	}
	n, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil {
		return false, err
	}
	unmet, err := e.m.pg.UnmetGoalsByTask(n)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		return false, err
	}
	status, _ := agent.GateTaskCompletion(unmet, "done")
	return status == "done", nil
}

func (e *Engine) auditSupervisorReject(_ context.Context, taskID string, dec TransitionDecision) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"task_id": taskID,
		"from":    string(dec.From),
		"event":   dec.Event,
		"reason":  dec.Reason,
	})
	if err != nil {
		log.Printf("[supervisor] 拒绝审计载荷编码失败 task=%s: %v", taskID, err)
		return
	}
	if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "supervisor",
		Action:   "supervisor.transition.reject",
		Source:   "task-api",
		Reason:   fmt.Sprintf("任务 %s 监督器拒绝迁移：%s", taskID, dec.Reason),
		Payload:  payload,
	}); err != nil {
		log.Printf("[supervisor] 拒绝审计写入失败（状态未改）task=%s: %v", taskID, err)
	}
}

func (e *Engine) syncSupervisorTerminal(_ context.Context, taskID string, to SupervisorState) error {
	if e == nil || e.m == nil {
		return fmt.Errorf("监督器缺少任务管理器")
	}
	status := ""
	switch to {
	case SupDone:
		status = "done"
	case SupFailed, SupAborted:
		// 任务表没有 ABORTED。中止落到 failed，原因留在监督器历史里。
		status = "failed"
	default:
		return nil
	}
	_, err := e.m.SetTaskStatusGuarded(taskID, status)
	return err
}

// applySupervisor 在开关打开时裁决一次事件。关闭时什么都不做。
// 进入 PAUSED 且引擎还没暂停时，走编排暂停，不走用户暂停，避免再发一遍人工事件。
func (e *Engine) applySupervisor(ctx context.Context, t *Task, ev SupEvent) (SupervisorState, error) {
	if !e.supervisorEnabled(t) {
		return "", nil
	}
	sup := e.supervisor()
	if sup == nil {
		return "", fmt.Errorf("监督器未装配")
	}
	wasPaused := e.IsPaused(t.ID)
	st, err := sup.Apply(ctx, t.ID, ev)
	if err != nil {
		return st, err
	}
	if st == SupPaused && !wasPaused {
		e.Pause(t.ID, agent.AbortPausedByOrchestrator)
		if e.m != nil {
			if perr := e.m.ApplyTaskPause(t.ID); perr != nil {
				log.Printf("[supervisor] task %s 监督器已暂停，任务暂停标记写入失败: %v", t.ID, perr)
			}
		}
	}
	return st, nil
}

func (e *Engine) supervisorAllowsPlan(t *Task) bool {
	if !e.supervisorEnabled(t) {
		return true
	}
	st, err := e.supervisorCurrent(t)
	if err != nil {
		log.Printf("[supervisor] task %s 读状态失败，本轮不规划: %v", t.ID, err)
		return false
	}
	switch st {
	case SupPreparing, SupPlanning, SupExecuting, SupVerifying:
		return true
	default:
		return false
	}
}

func (e *Engine) supervisorAllowsClaim(t *Task) bool {
	if !e.supervisorEnabled(t) {
		return true
	}
	st, err := e.supervisorCurrent(t)
	if err != nil {
		log.Printf("[supervisor] task %s 读状态失败，本轮不认领: %v", t.ID, err)
		return false
	}
	switch st {
	case SupPlanning, SupExecuting, SupVerifying:
		return true
	default:
		return false
	}
}

func (e *Engine) noteSupervisorPlanRound(ctx context.Context, t *Task, detail string) {
	if _, err := e.applySupervisor(ctx, t, SupEvent{Kind: SupEventPlanRoundDone, Detail: detail}); err != nil {
		log.Printf("[supervisor] task %s 规划轮事件未迁移: %v", t.ID, err)
	}
}

func (e *Engine) noteSupervisorIntentClaimed(t *Task, intentID int64) {
	if _, err := e.applySupervisor(context.Background(), t, SupEvent{Kind: SupEventIntentClaimed, IntentID: intentID}); err != nil {
		log.Printf("[supervisor] task %s 认领事件未迁移: %v", t.ID, err)
	}
}

func (e *Engine) noteSupervisorIntentSettled(t *Task, intent *db.Node) {
	if t == nil || intent == nil {
		return
	}
	ev := SupEvent{Kind: SupEventIntentSettled, IntentID: intent.ID}
	if t.Store != nil {
		if active, err := t.Store.HasActiveIntent(); err == nil {
			n := 0
			if active {
				n = 1
			}
			ev.IntentsLeft = &n
		}
	}
	if _, err := e.applySupervisor(context.Background(), t, ev); err != nil {
		log.Printf("[supervisor] task %s 结算事件未迁移: %v", t.ID, err)
	}
}

// noteSupervisorPlannerMet 把「模型宣布完成」收成提议。
// 先记这一轮规划，再只在 goal_met 闸门通过时往 DONE 走。
// 闸门不过就停，任务状态保持原样。返回是否已经进入监督器 DONE。
func (e *Engine) noteSupervisorPlannerMet(ctx context.Context, t *Task, reason string) bool {
	if !e.supervisorEnabled(t) {
		return false
	}
	e.noteSupervisorPlanRound(ctx, t, reason)
	for i := 0; i < 4; i++ {
		st, err := e.applySupervisor(ctx, t, SupEvent{Kind: SupEventGoalGate, Detail: reason})
		if err != nil {
			return false
		}
		if st == SupDone {
			return true
		}
	}
	return false
}

// walkSupervisorGoalless 在目标已经全部了结时，沿合法边走到 DONE。
// 没有打开开关时调用方不应进来。
func (e *Engine) walkSupervisorGoalless(ctx context.Context, t *Task) bool {
	for i := 0; i < 4; i++ {
		st, err := e.supervisorCurrent(t)
		if err != nil {
			return false
		}
		if st == SupDone {
			return true
		}
		if st.Terminal() {
			return false
		}
		ev := SupEvent{Kind: SupEventPlanRoundDone, Detail: "goalless 收尾"}
		if st == SupExecuting || st == SupVerifying || st == SupCompleting {
			ev = SupEvent{Kind: SupEventGoalGate, Detail: "goalless 收尾"}
		}
		st, err = e.applySupervisor(ctx, t, ev)
		if err != nil {
			return false
		}
		if st == SupDone {
			return true
		}
	}
	return false
}

func supervisorCauseIsUser(cause error) bool {
	var abort *agent.AbortCause
	if !errors.As(cause, &abort) || abort == nil {
		return false
	}
	return abort.Code == "paused_by_user"
}

func (e *Engine) noteSupervisorUserPause(taskID string) {
	if e == nil || e.m == nil {
		return
	}
	t, ok := e.m.Task(taskID)
	if !ok || t == nil || !e.supervisorEnabled(t) {
		return
	}
	if st, err := e.supervisorCurrent(t); err == nil && st == SupPaused {
		return
	}
	if _, err := e.applySupervisor(context.Background(), t, SupEvent{Kind: SupEventHuman, Detail: SupHumanPause}); err != nil {
		log.Printf("[supervisor] task %s 人工暂停未写入监督器: %v", taskID, err)
	}
}

// resumeSupervisorIfPaused 在引擎恢复之前先把监督器从 PAUSED 迁出。
// 迁不走就保持引擎暂停，避免表面恢复、监督器仍停住。
func (e *Engine) resumeSupervisorIfPaused(t *Task) bool {
	if !e.supervisorEnabled(t) {
		return true
	}
	st, err := e.supervisorCurrent(t)
	if err != nil {
		log.Printf("[supervisor] task %s 恢复前读状态失败，只清引擎暂停: %v", t.ID, err)
		return true
	}
	if st != SupPaused {
		return true
	}
	st, err = e.applySupervisor(context.Background(), t, SupEvent{Kind: SupEventHuman, Detail: SupHumanResume})
	if err != nil || st == SupPaused {
		log.Printf("[supervisor] task %s 人工恢复未写入监督器: %v", t.ID, err)
		return false
	}
	return true
}

func (e *Engine) scanSupervisorTimeouts(now time.Time) {
	if e == nil || e.m == nil || e.m.pg == nil || now.IsZero() {
		return
	}
	clocks, err := e.m.pg.ListSupervisorClocks(context.Background())
	if err != nil {
		log.Printf("[supervisor] 超时扫描失败: %v", err)
		return
	}
	for _, clock := range clocks {
		stay, ok := MaxStay(SupervisorState(clock.State))
		if !ok || now.Sub(clock.Entered) < stay {
			continue
		}
		id := strconv.FormatInt(clock.TaskID, 10)
		ev := SupEvent{Kind: SupEventTimeout, TaskID: id, Detail: "max_stay"}
		if t, ok := e.m.Task(id); ok && t != nil {
			if _, err := e.applySupervisor(context.Background(), t, ev); err != nil {
				log.Printf("[supervisor] task %s 超时迁移失败: %v", id, err)
			}
			continue
		}
		sup := e.supervisor()
		if sup == nil {
			continue
		}
		st, err := sup.Apply(context.Background(), id, ev)
		if err != nil {
			log.Printf("[supervisor] task %s 超时迁移失败: %v", id, err)
			continue
		}
		if st == SupPaused {
			if perr := e.m.ApplyTaskPause(id); perr != nil {
				log.Printf("[supervisor] task %s 超时已暂停，任务暂停标记写入失败: %v", id, perr)
			}
		}
	}
}

// settleViaSupervisor 是任务到点时的监督器收尾。模型宣称达成也要过闸门；
// 过不了就发超时事件，去向只有 PAUSED 或 FAILED，不会是 DONE。
func (e *Engine) settleViaSupervisor(ctx context.Context, t *Task, met bool) {
	if met && e.noteSupervisorPlannerMet(ctx, t, "超时收尾判定达成") {
		e.afterPlannerMetTerminal(t)
		if live := e.m.TaskStatus(t.ID); live != "" {
			log.Printf("[deadline] task %s 监督器收尾完成,终态=%s", t.ID, live)
		}
		return
	}
	st, err := e.applySupervisor(ctx, t, SupEvent{Kind: SupEventTimeout, Detail: "任务到点"})
	if err != nil {
		log.Printf("[deadline] task %s 监督器超时迁移失败: %v", t.ID, err)
		return
	}
	log.Printf("[deadline] task %s 监督器超时迁移到 %s", t.ID, st)
}

func (e *Engine) afterGoallessTerminal(t *Task) {
	timedOut := e.m.TaskStatus(t.ID) == "timeout"
	summary := "目标已全部达成，直投意图已执行完毕，任务结束"
	if timedOut {
		summary = "【完成闸】拒绝记 done，终态记 timeout"
		if detail, ok := e.unmetTimeoutDetail(t, "【完成闸】目标未全部达成，拒绝记 done，终态记 timeout"); ok {
			summary = detail
		}
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	e.freezeReplayCorpus(t.ID)
	if !timedOut && e.LegacyDistiller != nil {
		e.LegacyDistiller(t)
	}
	e.emitAuditSummary(t)
	e.emitTaskTokenTotal(t)
	e.settleIntentsOnConclude(t, "goalless 落 done：残留非终态意图统一 stopped")
}

func (e *Engine) afterPlannerMetTerminal(t *Task) {
	timedOut := e.m.TaskStatus(t.ID) == "timeout"
	if detail, ok := e.unmetTimeoutDetail(t, "【完成闸】planner 宣布完成，但目标未全部达成，终态记 timeout"); timedOut && ok {
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: detail})
	}
	e.freezeReplayCorpus(t.ID)
	if !timedOut && e.LegacyDistiller != nil {
		e.LegacyDistiller(t)
	}
	e.emitAuditSummary(t)
	e.emitTaskTokenTotal(t)
	e.settleIntentsOnConclude(t, "planner 判定目标达成：残留非终态意图统一 stopped")
}

func (sc *Scheduler) scanSupervisorTimeouts() {
	if sc == nil || sc.s == nil || sc.s.engine == nil {
		return
	}
	now := time.Now()
	if sc.now != nil {
		now = sc.now()
	}
	sc.s.engine.scanSupervisorTimeouts(now)
}
