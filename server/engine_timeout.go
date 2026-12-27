package server

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 任务级超时协调器(见 docs/任务级超时与收尾设计.md §4/§8.5)。
// 绝对墙钟:每个带 timeout 的任务一个定时 goroutine,到点驱动有序收尾时序:
//   ① settling → ② worker 停领新意图 / ③ planner 丢弃普通 notify
//   ④ 等在跑 worker drain(受 grace) → ⑤ 终局一轮 planner 判定 → ⑥ 定终态(带守卫)

const (
	settleDrainGrace     = 90 * time.Second // 等在跑 worker 优雅收尾的上限;超过则硬 cancel
	deadlinePollInterval = 2 * time.Second  // deadline 未盖章/LLM 未就绪时的轮询间隔
	deadlineMaxSleep     = 30 * time.Second // 单次最长睡眠(便于周期复查终态)
	// settleMaxDuration 是一次有序收尾的总墙钟上限(drain grace + 终局一轮等待 LLM 就绪)。
	// 有界 ctx 保证 runFinalPlannerRound 的 2s 轮询与 Plan 调用不会永久悬挂,
	// 超时/取消时 settleTask 的 fail-closed 兜底会清 settling 并落明确失败终态。
	settleMaxDuration = settleDrainGrace + 3*time.Minute
)

// ---------- settling 状态 ----------

func (e *Engine) isSettling(taskID string) bool {
	v, _ := e.settling.Load(taskID)
	b, _ := v.(bool)
	return b
}

// markSettling flips settling on; returns true only for the first caller.
func (e *Engine) markSettling(taskID string) bool {
	_, loaded := e.settling.LoadOrStore(taskID, true)
	return !loaded
}

// ---------- 在跑计数(worker.Execute + planner.Plan),用于 drain ----------

func (e *Engine) inflightCounter(taskID string) *int64 {
	v, _ := e.inflight.LoadOrStore(taskID, new(int64))
	return v.(*int64)
}

// beginTaskOperation atomically registers a task-owned operation unless deletion
// has already installed its barrier. The delete handler can therefore wait for
// inflight==0 without a check-then-start race recreating files after cleanup.
func (e *Engine) beginTaskOperation(taskID string) bool {
	e.deleteMu.RLock()
	defer e.deleteMu.RUnlock()
	if e.IsDeleting(taskID) {
		return false
	}
	atomic.AddInt64(e.inflightCounter(taskID), 1)
	return true
}

func (e *Engine) decInflight(taskID string) { atomic.AddInt64(e.inflightCounter(taskID), -1) }
func (e *Engine) inflightCount(taskID string) int64 {
	return atomic.LoadInt64(e.inflightCounter(taskID))
}

// ---------- deadline ----------

// taskDeadline returns the task's absolute deadline (unix). Prefers the in-process
// map (stamped this session); falls back to the DB-loaded value (restart), seeding
// the map. 0 = no timeout / not yet stamped.
func (e *Engine) taskDeadline(t *Task) int64 {
	if v, ok := e.deadline.Load(t.ID); ok {
		return v.(int64)
	}
	deadlineAt := t.lifecycleSnapshot().DeadlineAt
	if deadlineAt > 0 {
		e.deadline.Store(t.ID, deadlineAt)
		return deadlineAt
	}
	return 0
}

// resetTimeoutRevival clears only the per-run timeout state after PostgreSQL has
// atomically committed timeout -> running and reset first_run_at/deadline_at. The
// configured TimeoutSeconds remains on Task, so the next real Planner/Worker run
// stamps a fresh full budget. coordStarted is reset because the coordinator that
// produced the timeout has already completed (or is in its final return path).
func (e *Engine) resetTimeoutRevival(taskID string) {
	e.settling.Delete(taskID)
	e.deadline.Delete(taskID)
	e.stamped.Delete(taskID)
	e.coordStarted.Delete(taskID)
}

// stampFirstRun records first_run_at + deadline_at on the FIRST real run (LLM ready)
// of a timeout task, once per process. No-op when the task has no timeout.
func (e *Engine) stampFirstRun(t *Task) {
	if t.TimeoutSeconds <= 0 {
		return
	}
	if _, loaded := e.stamped.LoadOrStore(t.ID, true); loaded {
		return
	}
	dl, err := e.m.StampTaskFirstRun(t.ID)
	if err != nil {
		log.Printf("[deadline] task %s 盖章 first_run 失败: %v", t.ID, err)
		e.stamped.Delete(t.ID) // 允许下次重试
		return
	}
	if dl > 0 {
		e.deadline.Store(t.ID, dl)
		log.Printf("[deadline] task %s 首次运行,截止于 %s", t.ID, time.Unix(dl, 0).Format("2006-01-02 15:04:05"))
	}
}

// clockCtx layers the task's TaskClock (absolute deadline) onto a run's context so
// worker/planner can clamp their wall-clock budget and pick per-run vs task-timeout
// wrap-up words. final marks the coordinator-driven terminal planner round.
func (e *Engine) clockCtx(base context.Context, t *Task, final bool) context.Context {
	dl := e.taskDeadline(t)
	if dl <= 0 && !final {
		return base // no timeout → unchanged behavior
	}
	return agent.WithTaskClock(base, agent.TaskClock{DeadlineUnix: dl, Final: final})
}

// ---------- 协调器 ----------

// startDeadlineCoordinator launches the per-task deadline timer once (idempotent).
// Called from Run() and from the restart reload path, so non-active timeout tasks
// still get settled after their deadline even without live planner/worker loops.
func (e *Engine) startDeadlineCoordinator(ctx context.Context, t *Task) {
	if t == nil || t.TimeoutSeconds <= 0 {
		return
	}
	e.deleteMu.RLock()
	if e.IsDeleting(t.ID) {
		e.deleteMu.RUnlock()
		return
	}
	if _, loaded := e.coordStarted.LoadOrStore(t.ID, true); loaded {
		e.deleteMu.RUnlock()
		return
	}
	rt := e.registerTaskRoutines(ctx, t.ID, 1)
	e.deleteMu.RUnlock()
	runTaskRoutine(rt, func(loopCtx context.Context) { e.deadlineCoordinator(loopCtx, t) })
}

// deadlineCoordinator waits until the task's absolute deadline, then runs the settle
// sequence. Absolute wall-clock: it keeps counting through pauses.
func (e *Engine) deadlineCoordinator(ctx context.Context, t *Task) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if isTerminalStatus(e.m.TaskStatus(t.ID)) {
			return // already finished (goals met / failed) — nothing to time out
		}
		dl := e.taskDeadline(t)
		if dl <= 0 {
			if sleepCtx(ctx, deadlinePollInterval) { // not yet stamped (task hasn't really run)
				return
			}
			continue
		}
		if remaining := time.Until(time.Unix(dl, 0)); remaining > 0 {
			nap := remaining
			if nap > deadlineMaxSleep {
				nap = deadlineMaxSleep
			}
			if sleepCtx(ctx, nap) {
				return
			}
			continue
		}
		e.settleTask(ctx, t)
		return
	}
}

// settleBaseContext 返回任务运行期 ctx（StopTask / 服务关停会取消它）；
// 无运行期登记时回退 Background，由 settleTask 再套有界超时。
// 人工有序收尾绝不能挂一个不可取消的 context.Background() 令 settling 永久悬挂。
func (e *Engine) settleBaseContext(taskID string) context.Context {
	e.runtimeMu.Lock()
	defer e.runtimeMu.Unlock()
	if rt := e.runtimes[taskID]; rt != nil {
		return rt.ctx
	}
	return context.Background()
}

// SettleOrderly 触发一次任务的完整有序收尾时序（方案 v3 缺陷 C7：人工有序收尾
// 入口——区别于硬 cancel：走 drain→终局 planner 轮→定终态的全套时序）。异步，
// 返回是否成功受理（任务存在且非终态）。
func (e *Engine) SettleOrderly(t *Task) bool {
	if t == nil || e.IsDeleting(t.ID) {
		return false
	}
	if isTerminalStatus(e.m.TaskStatus(t.ID)) {
		return false
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: "人工触发有序收尾：停领新意图 → 等在跑 worker 收尾 → 终局判定 → 落终态"})
	// 绑定任务运行期 ctx（StopTask 即可取消），settleTask 内部再套总超时。
	go e.settleTask(e.settleBaseContext(t.ID), t)
	return true
}

// finalPlannerRoundOf 是终局一轮 planner 的调用入口；生产恒为默认实现，
// 单测可注入伪实现以驱动终局判定分支（不改变生产语义）。
var finalPlannerRoundOf = (*Engine).runFinalPlannerRound

// settleTask runs the ordered settle sequence once (§4 steps ①–⑥).
func (e *Engine) settleTask(ctx context.Context, t *Task) {
	if !e.markSettling(t.ID) {
		return
	}
	// 所有非成功退出（含额度守卫拦 done 的提前 return）统一清 settling：
	// 该标记只由本函数置位，若残留则补额度恢复后的 worker/planner 永远跳过。
	defer e.settling.Delete(t.ID)
	// 总超时 + 可取消 base：drain 与 runFinalPlannerRound 的 2s 轮询都挂在这条 ctx 上。
	ctx, cancel := context.WithTimeout(ctx, settleMaxDuration)
	defer cancel()
	settled := false
	defer func() {
		if settled || ctx.Err() == nil {
			return
		}
		// 取消或总超时：清掉 settling 并落明确失败终态，绝不留下运行态/收尾中的悬挂任务。
		e.settling.Delete(t.ID)
		if e.IsDeleting(t.ID) || isTerminalStatus(e.m.TaskStatus(t.ID)) {
			return
		}
		if !e.beginTaskOperation(t.ID) {
			return
		}
		defer e.decInflight(t.ID)
		won, err := e.setTerminalStatusGuarded(t.ID, "failed")
		switch {
		case err != nil:
			log.Printf("[deadline] task %s 收尾取消/超时后落 failed 失败: %v", t.ID, err)
		case won:
			log.Printf("[deadline] task %s 收尾取消/超时(%v)，终态落 failed", t.ID, ctx.Err())
			e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
				Summary: fmt.Sprintf("有序收尾未能完成（%v），终态记 failed，待人工处理", ctx.Err())})
			e.settleIntentsOnConclude(t, "有序收尾取消/超时：残留非终态意图统一 stopped")
		}
	}()
	log.Printf("[deadline] task %s 到达超时上限,进入收尾时序", t.ID)

	// ④ 等在跑 worker/planner drain(在跑 run 因夹逼的 MaxDuration 自行进收尾);
	// 超过 grace 仍未清空 → 硬 cancel 该任务 exec ctx(settling-aware 分支正确归类)。
	hardStop := time.Now().Add(settleDrainGrace)
	for e.inflightCount(t.ID) > 0 {
		if time.Now().After(hardStop) {
			log.Printf("[deadline] task %s drain 超时(%s),硬取消在跑 run", t.ID, settleDrainGrace)
			e.cancelExec(t.ID, agent.AbortSettleDrainTimeout)
			_ = sleepCtx(ctx, 3*time.Second) // 给 worker 分支一点时间落库/归类
			break
		}
		if sleepCtx(ctx, 500*time.Millisecond) {
			return // 引擎整体关停
		}
	}

	if ctx.Err() != nil {
		return // 取消/总超时：交给上面的 fail-closed 兜底落 failed
	}

	// ⑤ 终局一轮 planner(任务超时词,最后目标判定,不产新意图)。
	met := finalPlannerRoundOf(e, ctx, t)
	if ctx.Err() != nil {
		return // 同上：取消/超时不按超时判定落 timeout，落明确 failed
	}
	if !e.beginTaskOperation(t.ID) {
		// A2（方案 v10 §15）：删除屏障拦住了收尾 ⇒ 清掉 settling 标记再退——标记
		// 只在本函数置位，屏障装上后这里再无别的出口清它；删除若被中止
		// （AbortDelete），任务会永久卡在「收尾中」，普通唤醒被丢弃。
		e.settling.Delete(t.ID)
		return
	}
	defer e.decInflight(t.ID)

	// ⑥ 定终态(带守卫):met → done(completed);否则 timeout。若常规路径已先落 done,
	// 守卫(SetTaskStatusGuarded)会拒绝覆盖,保留 completed 语义。
	// v0.10.1 门4：额度阻塞意图存在时不落 done——额度死态下的「达成」是假象
	// （worker 全堵死），转自动暂停等人恢复；timeout 语义仍可落（它本就表达「没跑完」）。
	status := "timeout"
	if met {
		if e.refuseDoneIfQuotaBlocked(t, "超时收尾判定达成") {
			// 转自动暂停、不落 done：必须先等同步 pause 落库再清收尾门，
			// 否则异步 pause 未提交期间 planner/worker 可与收尾双跑；
			// 同步 pause 失败则按 fail-closed 补落 failed，绝不留运行态空窗。
			if e.OnLLMQuotaExhaustedSync != nil {
				if err := e.OnLLMQuotaExhaustedSync(t.ID); err != nil {
					log.Printf("[deadline] task %s 额度阻塞转自动暂停失败: %v", t.ID, err)
					e.failSettleToFailed(t, "额度阻塞转自动暂停失败")
					return
				}
			}
			e.settling.Delete(t.ID)
			return
		}
		status = "done"
	}
	won, err := e.setTerminalStatusGuarded(t.ID, status)
	if won {
		// 完成闸可能把「终局 planner 宣称达成」的 done 改成 timeout。
		// 蒸馏和日志都看落库后的状态。评级在 SetTaskStatusGuarded 里只算这一次。
		if live := e.m.TaskStatus(t.ID); live != "" {
			status = live
		}
		// D-01-W2（0.15.131）：任务级超时落定（CAS 唯一胜者）→ timeout 事件
		// （fail-closed：EXECUTING/PLANNING 等 → PAUSED 或 FAILED，永不 DONE）。
		if status == "timeout" {
			e.superviseEvent(t.ID, SupEvent{Kind: SupEventTimeout, Detail: "任务级超时到点"})
		}
	}
	switch {
	case err != nil:
		// 终态落库失败绝不能 fail-open 把 settled 置 true 后直接退出；
		// fail-closed 补落 failed + 留痕 + 清残留意图，确保非终态不留白。
		log.Printf("[deadline] task %s 落终态失败: %v", t.ID, err)
		e.failSettleToFailed(t, fmt.Sprintf("终态(%s)落库失败", status))
	default:
		if won {
			log.Printf("[deadline] task %s 收尾完成,终态=%s", t.ID, status)
			if status == "timeout" {
				if detail, ok := e.unmetTimeoutDetail(t, "【完成闸】任务到点，目标未全部达成，终态记 timeout"); ok {
					e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: detail})
				}
			}
			// P5 传承图：goalless/终局判定为 done 的超时收尾同样蒸馏（timeout 态不蒸馏）。
			if status == "done" && e.LegacyDistiller != nil {
				e.LegacyDistiller(t)
			}
			// W9（方案 v10 §6）：超时收尾的终态同样播报 token 总量（done/timeout 都算收尾）。
			e.emitTaskTokenTotal(t)
			// B①（方案 v10 §15）：终态洁癖补挂之一——超时收尾落终态同样清残留意图
			// （任务 #2 残留 19 意图的根因：5 条终态路径只接了 2 条）。
			e.settleIntentsOnConclude(t, "超时收尾落终态：残留非终态意图统一 stopped")
		} else {
			log.Printf("[deadline] task %s 收尾时已是终态,保留原状态", t.ID)
		}
		// 仅 err == nil（含 won=false 已由别的路径落终态）才算收尾成功落定。
		settled = true
	}
}

// failSettleToFailed 是 settleTask 终态落库失败 / 转暂停失败时的 fail-closed 兜底：
// 尝试补落 failed，绝不让非终态任务留在 running 空窗；仅 CAS 胜出时留痕并清残留意图。
func (e *Engine) failSettleToFailed(t *Task, reason string) {
	if t == nil || e.IsDeleting(t.ID) || isTerminalStatus(e.m.TaskStatus(t.ID)) {
		return
	}
	if !e.beginTaskOperation(t.ID) {
		return
	}
	defer e.decInflight(t.ID)
	won, err := e.setTerminalStatusGuarded(t.ID, "failed")
	switch {
	case err != nil:
		log.Printf("[deadline] task %s fail-closed 补落 failed 失败: %v", t.ID, err)
	case won:
		log.Printf("[deadline] task %s fail-closed 补落 failed（%s）", t.ID, reason)
		e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
			Summary: fmt.Sprintf("【收尾失败】%s，终态记 failed，待人工处理", reason)})
		e.settleIntentsOnConclude(t, reason+"：残留非终态意图统一 stopped")
	}
}

// setTerminalStatusGuarded 是 settleTask 全部终态 CAS 落库点的统一入口；
// 生产走 Manager.SetTaskStatusGuarded，单测可注入失败驱动 fail-closed 分支。
func (e *Engine) setTerminalStatusGuarded(id, status string) (bool, error) {
	if e.setTerminalStatusGuardedFn != nil {
		return e.setTerminalStatusGuardedFn(id, status)
	}
	return e.m.SetTaskStatusGuarded(id, status)
}

// runFinalPlannerRound drives exactly ONE terminal planner round with the
// task-timeout planner words (final goal judgment; no new intents). Waits for the
// LLM to be ready (bounded by ctx) so a completable task isn't mis-judged timeout.
func (e *Engine) runFinalPlannerRound(ctx context.Context, t *Task) (met bool) {
	if e.IsDeleting(t.ID) {
		return false
	}
	planner, _ := e.snapshotFor(t)
	for planner == nil {
		if sleepCtx(ctx, deadlinePollInterval) {
			return false
		}
		if isTerminalStatus(e.m.TaskStatus(t.ID)) {
			return false
		}
		if e.IsDeleting(t.ID) {
			return false
		}
		planner, _ = e.snapshotFor(t)
	}
	// 终局轮同样要 wire（LoadOrStore 幂等）——0.15.13 起 planner 的 guard hook
	// 经同一入口装配，终局轮的工具调用也要过基线预检/短路表。
	e.wireStrategyContext(planner)
	// 独立 ctx(不挂 execCancel,避免 pause/硬 cancel 打断这最后一轮),带 Final 注入任务超时词。
	fctx := e.clockCtx(ctx, t, true)
	if !e.beginTaskOperation(t.ID) {
		return false
	}
	defer e.decInflight(t.ID)
	emit := func(r db.Activity) { e.emitActivity(t, r) }
	e.emitActivity(t, db.Activity{Worker: "planner", Kind: "round",
		Summary: fmt.Sprintf("任务超时收尾·终局判定(第 %d 轮)", e.nextPlannerRound(t.ID))})
	tTaskID, _ := strconv.ParseInt(t.ID, 10, 64)
	e.BeginLLMCall(t.ID)
	met, reason, err := planner.Plan(fctx, tTaskID, e.m.assets, t.Store, t.Goal, t.drainTriggers(), emit)
	e.EndLLMCall(t.ID)
	if err != nil {
		log.Printf("[deadline] task %s 终局规划出错: %v", t.ID, err)
	} else if met {
		log.Printf("[deadline] task %s 终局判定目标达成: %s", t.ID, reason)
	}
	return met
}
