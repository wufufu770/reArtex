package server

// 确定性「无进展窗口 → 自动暂停」出口（0.18.51）。
//
// 与 C4 停滞闸分工：
//   - C4 管「连续零写回意图」：raw 写回为 0 时累计，达阈值进入收尾评估；
//   - 本文件管「持续有写回但无有效产出」：有效产出被确定性限定为
//     fact(confirmed/verified) 或 finding(confirmed)，候选/驳回/已否证都不算。
// 窗口以「上次有效产出」为锚点，支持规划轮次与分钟两个维度（任一达标触发），
// 只在意图结算 / 规划轮边界判定，且运行中意图仍存活时绝不触发。
// 触发动作只走既有自动暂停控制链：仅暂停，绝不写 done / timeout，人工 resume 恢复。

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// 阈值 settings 键（与 backlog_watermark 等既有热改键同风格；每轮边界现读）。
const (
	StagnationPauseRoundsSettingKey  = "stagnation_pause_rounds"
	StagnationPauseMinutesSettingKey = "stagnation_pause_minutes"

	// 默认值取保守值（宁可晚暂停，不可误杀）；越界一律夹取，坏值回落默认，
	// 绝不接受 0/负值/非数字变成「永不暂停」。
	defaultStagnationPauseRounds  = 12
	minStagnationPauseRounds      = 1
	maxStagnationPauseRounds      = 200
	defaultStagnationPauseMinutes = 60
	minStagnationPauseMinutes     = 1
	maxStagnationPauseMinutes     = 1440
)

// 遥测计数器（进程内原子；不新增 DB schema）。经日志 + /api/metrics +
// /api/diagnostics/progress-stall 只读暴露。
type stagnationMetrics struct {
	zeroWrites       atomic.Int64 // 无有效产出的意图结算次数
	wrapupTriggered  atomic.Int64 // 进入 wrapup 的次数
	wrapupResets     atomic.Int64 // wrapup 被有效产出清零/退出的次数
	noProgressPauses atomic.Int64 // 无进展自动暂停触发次数
}

var stagnationCounters stagnationMetrics

// progressStallSettings 是一次边界读取的生效阈值（含来源说明，便于只读诊断）。
type progressStallSettings struct {
	Rounds        int
	Minutes       int
	RoundsRaw     string
	MinutesRaw    string
	RoundsStatus  string // default | configured | clamped | fallback
	MinutesStatus string
}

func readBoundedIntSetting(pg *db.DB, key string, def, lo, hi int) (val int, raw, status string) {
	if pg == nil {
		return def, "", "default"
	}
	v, ok, err := pg.GetSetting(key)
	if err != nil {
		log.Printf("[stagnation] settings %s 读取失败，回落默认 %d: %v", key, def, err)
		return def, "", "fallback"
	}
	if !ok {
		return def, "", "default"
	}
	raw = strings.TrimSpace(v)
	if raw == "" {
		return def, "", "default"
	}
	n, perr := strconv.Atoi(raw)
	if perr != nil {
		log.Printf("[stagnation] settings %s=%q 不是整数，回落默认 %d", key, raw, def)
		return def, raw, "fallback"
	}
	if n < lo {
		log.Printf("[stagnation] settings %s=%q 低于下限，夹取到 %d", key, raw, lo)
		return lo, raw, "clamped"
	}
	if n > hi {
		log.Printf("[stagnation] settings %s=%q 高于上限，夹取到 %d", key, raw, hi)
		return hi, raw, "clamped"
	}
	return n, raw, "configured"
}

// readProgressStallSettings 每次边界现读 settings（热改即刻生效），并执行
// 上下限夹取 / 坏值回落默认（带日志），绝不放行成「永不暂停」。
func readProgressStallSettings(pg *db.DB) progressStallSettings {
	rounds, rraw, rstat := readBoundedIntSetting(pg, StagnationPauseRoundsSettingKey,
		defaultStagnationPauseRounds, minStagnationPauseRounds, maxStagnationPauseRounds)
	minutes, mraw, mstat := readBoundedIntSetting(pg, StagnationPauseMinutesSettingKey,
		defaultStagnationPauseMinutes, minStagnationPauseMinutes, maxStagnationPauseMinutes)
	return progressStallSettings{
		Rounds: rounds, Minutes: minutes,
		RoundsRaw: rraw, MinutesRaw: mraw,
		RoundsStatus: rstat, MinutesStatus: mstat,
	}
}

// effectiveOutputSnapshot 是有效产出的确定性 DB 快照。
// 口径与 db/looptrack.go 的「finding 排除 dismissed」对齐并收窄为有效态：
// fact.confirmed / fact.verified / finding.confirmed；排除 origin/candidate/
// refuted/dismissed/pending。用 MAX(updated_at) 作为单调推进探针：新增有效
// 节点或 candidate→confirmed 状态迁移都会推进它；节点被 dismissed 只会消失，
// 不会伪造「新产出」。
type effectiveOutputSnapshot struct {
	Count      int
	MaxID      int64
	MaxUpdated time.Time
	// InFlightValidation 是仍在审的验证队列行数（queued/leased 且 attempts<max_attempts）。
	// 仅用于「验证在审期间不自动暂停/不判收尾」的闸门，不参与有效产出 Count 口径。
	InFlightValidation int
}

func queryEffectiveOutput(t *Task) (effectiveOutputSnapshot, error) {
	var snap effectiveOutputSnapshot
	if t == nil || t.Store == nil {
		return snap, nil
	}
	d := t.Store.DB()
	if d == nil {
		return snap, nil
	}
	err := d.QueryRow(`
SELECT count(*),
       COALESCE(MAX(id), 0),
       COALESCE(MAX(updated_at), to_timestamp(0))
FROM exploration_nodes
WHERE exploration_id = $1
  AND ((kind = 'fact'    AND state IN ('confirmed','verified'))
    OR (kind = 'finding' AND state = 'confirmed'))`, t.Store.ID()).
		Scan(&snap.Count, &snap.MaxID, &snap.MaxUpdated)
	if err != nil {
		return snap, fmt.Errorf("读有效产出失败: %w", err)
	}
	// 在审验证是 DB 瞬时状态（非新计数器）：验证会话异步跑，收尾/暂停判定
	// 需等它落地，避免验证被收尾饿死。查询失败沿调用方「跳过本轮判定」语义。
	var taskID int64
	if n, perr := strconv.ParseInt(t.ID, 10, 64); perr == nil {
		taskID = n
	}
	var inFlight int
	if err := d.QueryRow(`
SELECT COUNT(*) FROM finding_validation_queue q
JOIN findings f ON f.id = q.finding_id
WHERE f.task_id = $1
  AND q.status IN ('queued','leased')
  AND q.attempts < q.max_attempts`, taskID).Scan(&inFlight); err != nil {
		return snap, fmt.Errorf("读在审验证数失败: %w", err)
	}
	snap.InFlightValidation = inFlight
	return snap, nil
}

// applyEffectiveSnapshotLocked 判定是否有新的有效产出；调用方须持 stagnationMu。
func applyEffectiveSnapshotLocked(st *taskStagnation, snap effectiveOutputSnapshot, now time.Time) bool {
	if st == nil || snap.Count <= 0 || !snap.MaxUpdated.After(st.lastEffectiveAtDB) {
		return false
	}
	st.lastEffectiveAtDB = snap.MaxUpdated
	st.noProgressRounds = 0
	st.progressAnchor = now
	return true
}

// resetStagnationForProgressLocked 在有效产出时清零 C4 停滞状态与无进展窗口；
// 返回本次是否清掉了一个进行中的 wrapup（供遥测计数）。调用方须持锁。
func resetStagnationForProgressLocked(st *taskStagnation, snap effectiveOutputSnapshot, now time.Time) bool {
	if st == nil {
		return false
	}
	wasWrapup := st.wrapup || st.wrapupRounds > 0
	*st = taskStagnation{
		lastEffectiveAtDB: snap.MaxUpdated,
		progressAnchor:    now,
	}
	return wasWrapup
}

func (e *Engine) stallNow() time.Time {
	if e != nil && e.progressNow != nil {
		return e.progressNow()
	}
	return time.Now()
}

// progressDB 返回读取热改 settings 的 DB（任务 store 优先，测试最小引擎可回落 nil）。
func (e *Engine) progressDB(t *Task) *db.DB {
	if t != nil && t.Store != nil {
		if d := t.Store.DB(); d != nil {
			return d
		}
	}
	if e != nil && e.m != nil {
		return e.m.pg
	}
	return nil
}

type progressBoundary int

const (
	progressBoundarySettlement progressBoundary = iota // 意图结算边界
	progressBoundaryPlanning                           // 规划轮边界
)

// maybePauseNoProgress 是边界判定入口：返回 true = 已触发自动暂停。
// 仅在意图结算 / 规划轮边界调用；绝不在工具执行中调用。
func (e *Engine) maybePauseNoProgress(t *Task, boundary progressBoundary) bool {
	if e == nil || t == nil {
		return false
	}
	snap, err := queryEffectiveOutput(t)
	if err != nil {
		log.Printf("[stagnation] task %s 无进展窗口读有效产出失败，跳过本次判定: %v", t.ID, err)
		return false
	}
	settings := readProgressStallSettings(e.progressDB(t))
	now := e.stallNow()
	st := e.stagnationOf(t.ID)

	e.stagnationMu.Lock()
	if applyEffectiveSnapshotLocked(st, snap, now) {
		// 有效产出到来：重置无进展窗口（C4 侧通常已在记账点清理，这里兜底）。
		if st.wrapup || st.wrapupRounds > 0 || st.zeroWrites > 0 {
			if resetStagnationForProgressLocked(st, snap, now) {
				stagnationCounters.wrapupResets.Add(1)
			}
		}
		st.noProgressRounds = 0
		st.progressAnchor = now
		e.stagnationMu.Unlock()
		return false
	}
	if st.progressAnchor.IsZero() {
		st.progressAnchor = now
	}
	if boundary == progressBoundaryPlanning {
		st.noProgressRounds++
	}
	rounds := st.noProgressRounds
	anchor := st.progressAnchor
	alreadyPaused := st.noProgressPaused
	e.stagnationMu.Unlock()

	if alreadyPaused || e.IsPaused(t.ID) || e.IsDeleting(t.ID) || e.isTaskTerminal(t) {
		return false
	}
	elapsed := now.Sub(anchor)
	if elapsed < 0 {
		elapsed = 0
	}
	roundsHit := rounds >= settings.Rounds
	minutesHit := elapsed >= time.Duration(settings.Minutes)*time.Minute
	if !roundsHit && !minutesHit {
		return false
	}
	// 运行中意图仍存活 ⇒ 不触发（避免误杀正在跑的长任务）；等它结算后再判。
	if t.Store == nil {
		return false
	}
	running, rerr := t.Store.RunningIntentIDs()
	if rerr != nil {
		log.Printf("[stagnation] task %s 无进展暂停读取运行意图失败，跳过本次判定: %v", t.ID, rerr)
		return false
	}
	if len(running) > 0 {
		return false
	}
	// 在审验证仍存活 ⇒ 不触发自动暂停（等验证会话落定后再判）。
	if snap.InFlightValidation > 0 {
		return false
	}

	e.stagnationMu.Lock()
	if st.noProgressPaused {
		e.stagnationMu.Unlock()
		return false
	}
	st.noProgressPaused = true
	e.stagnationMu.Unlock()

	stagnationCounters.noProgressPauses.Add(1)
	summary := fmt.Sprintf("【自动暂停】连续无有效产出（有效产出口径：confirmed/verified fact 或 confirmed finding）：已过 %d 个规划轮（阈值 %d）、约 %d 分钟（阈值 %d 分钟），且无运行中意图。任务已自动暂停等待人工恢复——仅暂停，不写 done/timeout；确认后可手动恢复任务。",
		rounds, settings.Rounds, int(elapsed/time.Minute), settings.Minutes)
	log.Printf("[stagnation] task %s 无进展自动暂停: rounds=%d/%d elapsed=%s/%dm thresholds_raw=(%q,%q) statuses=(%s,%s)",
		t.ID, rounds, settings.Rounds, elapsed.Truncate(time.Second), settings.Minutes,
		settings.RoundsRaw, settings.MinutesRaw, settings.RoundsStatus, settings.MinutesStatus)
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true, Summary: summary})
	if e.OnNoProgressStall != nil {
		e.OnNoProgressStall(t.ID)
	} else {
		log.Printf("[stagnation] task %s 无进展暂停回调未装配（仅播报，未落暂停）", t.ID)
	}
	return true
}

// resetProgressStallOnResume 在人工恢复时给任务一个全新的无进展窗口，避免
// 恢复后因旧锚点被立刻再次暂停（可恢复语义）。C4 的 wrapup 状态不在这里清。
func (e *Engine) resetProgressStallOnResume(taskID string) {
	if e == nil {
		return
	}
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	if st := e.stagnation[taskID]; st != nil {
		st.noProgressRounds = 0
		st.progressAnchor = time.Time{}
		st.lastEffectiveAtDB = time.Time{}
		st.noProgressPaused = false
	}
}

// wrapupActive 报告任务当前是否处于 C4 收尾评估态。
func (e *Engine) wrapupActive(taskID string) bool {
	if e == nil {
		return false
	}
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	st := e.stagnation[taskID]
	return st != nil && st.wrapup
}

// plannerRoundTriggers 取出本轮触发并在 wrapup 态下保证每轮都带 wrapup 指令。
// 修复前 wrapup 触发只在进入 wrapup 时 append 一次，下一轮被硬底线反打后
// 指令丢失；这里在规划轮边界按 wrapup 态重新注入（已有则不重复）。
func (e *Engine) plannerRoundTriggers(t *Task) []agent.TriggerEvent {
	if t == nil {
		return nil
	}
	triggers := t.drainTriggers()
	if !e.wrapupActive(t.ID) {
		return triggers
	}
	for _, ev := range triggers {
		if ev.Kind == "wrapup" {
			return triggers
		}
	}
	return append(triggers, agent.TriggerEvent{Kind: "wrapup", Summary: "仍在收尾评估轮"})
}

// autoPauseTaskOnNoProgress 是「无进展窗口达标 → 自动暂停」的宿主落点：走人工
// 暂停同一条控制链（applyTaskControlWithCause，与 autoPauseTaskOnLLMQuota /
// pauseViaControlChain 同款），只暂停、绝不写 done/timeout；并写一条通知事件
// （既有 notify 外发管线，复用 task_blocked 词表）供 IM/邮件渠道投递。
func (s *Server) autoPauseTaskOnNoProgress(taskID string) {
	if s == nil || s.m == nil {
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		return
	}
	if _, err := s.applyTaskControlWithCause(t, "pause", agent.AbortPausedByOrchestrator); err != nil {
		log.Printf("[stagnation] #%s 无进展自动暂停未执行（已暂停/终态/删除中）: %v", taskID, err)
		return
	}
	log.Printf("[stagnation] #%s 无进展自动暂停完成（仅暂停，等待人工恢复；不写 done/timeout）", taskID)
	if s.m.pg == nil {
		return
	}
	numeric, _ := strconv.ParseInt(taskID, 10, 64)
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	snap := notify.Snapshot{
		Kind:     notify.EventTaskBlocked,
		TaskID:   numeric,
		Name:     "无进展自动暂停",
		Severity: "medium",
		Summary:  "任务连续无有效产出，已自动暂停等待人工恢复（仅暂停，未写 done/timeout）。",
	}
	if _, err := s.m.pg.AddNotificationEvent(ctx, notify.EventTaskBlocked, 0, snap); err != nil {
		// no-action: best-effort 通知，自动暂停本身已提交，不影响状态机
		log.Printf("[stagnation] #%s 无进展通知事件写入失败: %v", taskID, err)
	}
}

// progressStallDiagnostics 是只读诊断面（挂在 requireAuth 内）：
// 当前生效阈值 + raw/来源 + 上下限/默认值 + 遥测计数器 + 各任务停滞状态。
// 不修改任何状态；让热改键与生效值始终可见，杜绝「只能直改 DB 且改完不可见」。
func (s *Server) progressStallDiagnostics(w http.ResponseWriter, _ *http.Request) {
	var pg *db.DB
	var eng *Engine
	if s != nil {
		if s.m != nil {
			pg = s.m.pg
		}
		eng = s.engine
	}
	st := readProgressStallSettings(pg)
	out := map[string]any{
		"settings": map[string]any{
			StagnationPauseRoundsSettingKey: map[string]any{
				"effective": st.Rounds, "raw": st.RoundsRaw, "status": st.RoundsStatus,
				"default": defaultStagnationPauseRounds, "min": minStagnationPauseRounds, "max": maxStagnationPauseRounds,
			},
			StagnationPauseMinutesSettingKey: map[string]any{
				"effective": st.Minutes, "raw": st.MinutesRaw, "status": st.MinutesStatus,
				"default": defaultStagnationPauseMinutes, "min": minStagnationPauseMinutes, "max": maxStagnationPauseMinutes,
			},
		},
		"effective_rounds":  st.Rounds,
		"effective_minutes": st.Minutes,
		"telemetry": map[string]any{
			"zero_writes_total":        stagnationCounters.zeroWrites.Load(),
			"wrapup_triggered_total":   stagnationCounters.wrapupTriggered.Load(),
			"wrapup_resets_total":      stagnationCounters.wrapupResets.Load(),
			"no_progress_pauses_total": stagnationCounters.noProgressPauses.Load(),
		},
		"tasks": eng.progressStallTaskSnapshot(),
	}
	writeJSON(w, 200, out)
}

func (e *Engine) progressStallTaskSnapshot() []map[string]any {
	out := []map[string]any{}
	if e == nil {
		return out
	}
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	for id, st := range e.stagnation {
		if st == nil {
			continue
		}
		out = append(out, map[string]any{
			"task_id":            id,
			"zero_writes":        st.zeroWrites,
			"wrapup":             st.wrapup,
			"wrapup_rounds":      st.wrapupRounds,
			"no_progress_rounds": st.noProgressRounds,
			"no_progress_paused": st.noProgressPaused,
		})
	}
	return out
}

// renderProgressStallMetrics 把停滞/无进展遥测挂进既有 /api/metrics（Prometheus 文本）。
func renderProgressStallMetrics(w http.ResponseWriter) {
	row := func(name, help string, v int64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}
	row("artex_stagnation_zero_writes_total", "Intent settlements with no effective output (confirmed/verified fact or confirmed finding).", stagnationCounters.zeroWrites.Load())
	row("artex_stagnation_wrapup_triggered_total", "C4 wrapup evaluations entered after consecutive zero-write intents.", stagnationCounters.wrapupTriggered.Load())
	row("artex_stagnation_wrapup_resets_total", "C4 wrapup evaluations reset/cleared by new effective output.", stagnationCounters.wrapupResets.Load())
	row("artex_no_progress_pauses_total", "Deterministic no-progress auto-pauses (pause only; never done/timeout).", stagnationCounters.noProgressPauses.Load())
}
