package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// 0.18.51 确定性修复卡测试：
// A) C4 停滞闸三个不变量（新意图不再清零 wrapupRounds / wrapup 期间零产出继续累计 /
//    wrapup 指令每轮可达）；
// B) 新增确定性无进展窗口 → 自动暂停（仅暂停，不写 done/timeout）+ 阈值夹取/诊断面。

func setStallThresholds(t *testing.T, pg *db.DB, rounds, minutes string) {
	t.Helper()
	set := func(key, val string) {
		if val == "" {
			if _, err := pg.Exec(`DELETE FROM settings WHERE key=$1`, key); err != nil {
				t.Fatalf("delete setting %s: %v", key, err)
			}
			return
		}
		if err := pg.SetSetting(key, val); err != nil {
			t.Fatalf("set setting %s=%q: %v", key, val, err)
		}
	}
	set(StagnationPauseRoundsSettingKey, rounds)
	set(StagnationPauseMinutesSettingKey, minutes)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM settings WHERE key IN ($1,$2)`,
			StagnationPauseRoundsSettingKey, StagnationPauseMinutesSettingKey)
	})
}

func stallTaskFlags(t *testing.T, pg *db.DB, taskID string) (paused bool, status string) {
	t.Helper()
	if err := pg.QueryRow(`SELECT paused, status FROM tasks WHERE id=$1`, taskID).Scan(&paused, &status); err != nil {
		t.Fatalf("读任务 %s 状态: %v", taskID, err)
	}
	return paused, status
}

func stallSnapshot(t *testing.T, e *Engine, taskID string) taskStagnation {
	t.Helper()
	st := e.stagnationOf(taskID)
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	return *st
}

func addStallIntent(t *testing.T, task *Task, summary, state string) int64 {
	t.Helper()
	id, err := task.Store.AddNode(db.KindIntent, map[string]any{"summary": summary}, 5, state, "planner", nil)
	if err != nil {
		t.Fatalf("建意图节点 %q: %v", summary, err)
	}
	return id
}

// 测试 1 + 6：假 planner/worker 每轮产出新意图 + 零写回。
// - wrapupRounds 不再被新意图清零；
// - wrapup 期间零产出计数继续累计且不被非有效写回清掉；
// - wrapup 第二轮仍带 wrapup 触发指令；
// - 达到无进展阈值后任务进入 paused，且没有 done / timeout 终态。
func TestProgressStallWrapupInvariantsAndAutoPause(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "无进展假规划器任务")
	setStallThresholds(t, pg, "2", "1440")

	// 6 个零写回意图 → 进入 C4 收尾评估。
	for i := 0; i < stagnationThreshold; i++ {
		addStallIntent(t, task, fmt.Sprintf("零写回意图-%d", i), "open")
		s.engine.noteIntentWriteBack(task, agent.WriteCounts{})
	}
	st := stallSnapshot(t, s.engine, task.ID)
	if !st.wrapup || st.zeroWrites != stagnationThreshold || st.wrapupRounds != 0 {
		t.Fatalf("应进入 wrapup 且 zeroWrites=%d wrapupRounds=0，got wrapup=%v zero=%d rounds=%d",
			stagnationThreshold, st.wrapup, st.zeroWrites, st.wrapupRounds)
	}
	triggerRound1 := s.engine.plannerRoundTriggers(task)
	if !hasWrapupTrigger(triggerRound1) {
		t.Fatal("wrapup 第一轮应带 wrapup 指令")
	}

	// wrapup 第一轮：假 planner 仍产出新意图（intentsBefore 递增），但无有效产出。
	before1, _ := task.Store.CountIntents()
	addStallIntent(t, task, "wrapup 新意图-1", "open")
	s.engine.noteWrapupRoundResult(task, before1)
	st = stallSnapshot(t, s.engine, task.ID)
	if st.wrapupRounds != 1 {
		t.Fatalf("新意图不应清零 wrapupRounds：want 1, got %d", st.wrapupRounds)
	}

	// wrapup 期间假 worker 结算（零写回）：零产出计数继续累计，wrapup 不被清掉。
	s.engine.noteIntentWriteBack(task, agent.WriteCounts{})
	st = stallSnapshot(t, s.engine, task.ID)
	if !st.wrapup {
		t.Fatal("wrapup 期间零写回结算不应清掉 wrapup")
	}
	if st.zeroWrites != stagnationThreshold+1 {
		t.Fatalf("wrapup 期间零产出计数应继续累计到 %d，got %d", stagnationThreshold+1, st.zeroWrites)
	}

	// wrapup 第二轮：仍带 wrapup 指令；新意图仍不清零 wrapupRounds；
	// 达到无进展阈值（rounds=2）→ 自动暂停优先于 C4 的 done/timeout 收尾。
	triggerRound2 := s.engine.plannerRoundTriggers(task)
	if !hasWrapupTrigger(triggerRound2) {
		t.Fatal("wrapup 第二轮仍必须带 wrapup 指令（每轮可达回归）")
	}
	before2, _ := task.Store.CountIntents()
	addStallIntent(t, task, "wrapup 新意图-2", "open")
	s.engine.noteWrapupRoundResult(task, before2)

	st = stallSnapshot(t, s.engine, task.ID)
	if st.wrapupRounds != wrapupConcludeRounds {
		t.Fatalf("wrapupRounds 应到 %d（不被新意图清零），got %d", wrapupConcludeRounds, st.wrapupRounds)
	}
	paused, status := stallTaskFlags(t, pg, task.ID)
	if !paused || !s.engine.IsPaused(task.ID) {
		t.Fatalf("达到无进展阈值后任务应进入 paused：paused=%v enginePaused=%v", paused, s.engine.IsPaused(task.ID))
	}
	if status == "done" || status == "timeout" {
		t.Fatalf("无进展暂停绝不应写 done/timeout，got status=%q", status)
	}
	if got := s.resolvedTaskStatus(task); got != "paused" {
		t.Fatalf("解析状态应为 paused，got %q", got)
	}
	// 通知外发：既有 notification_events 管线有一条 task_blocked 事件。
	var notifN int
	if err := pg.QueryRow(`SELECT count(*) FROM notification_events WHERE kind=$1 AND snapshot->>'task_id'=$2`,
		notify.EventTaskBlocked, task.ID).Scan(&notifN); err != nil {
		t.Fatalf("查通知事件: %v", err)
	}
	if notifN == 0 {
		t.Fatal("无进展自动暂停应写入通知外发事件")
	}
}

func hasWrapupTrigger(evs []agent.TriggerEvent) bool {
	for _, ev := range evs {
		if ev.Kind == "wrapup" {
			return true
		}
	}
	return false
}

// 测试 2：有有效产出（confirmed fact）即重置无进展窗口。
func TestProgressStallEffectiveOutputResetsWindow(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "有效产出重置窗口")
	setStallThresholds(t, pg, "3", "1440")
	now := time.Now()
	s.engine.progressNow = func() time.Time { return now }
	t.Cleanup(func() { s.engine.progressNow = nil })

	for i := 0; i < 2; i++ {
		if s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
			t.Fatalf("第 %d 轮不应触发暂停（阈值 3）", i+1)
		}
	}
	st := stallSnapshot(t, s.engine, task.ID)
	if st.noProgressRounds != 2 {
		t.Fatalf("无进展窗口应累计到 2，got %d", st.noProgressRounds)
	}
	now = now.Add(2 * time.Minute)
	if _, err := pg.Exploration(task.ExpID).AddNode(db.KindFact,
		map[string]any{"summary": "已验证的确认事实"}, 5, "confirmed", "verifier", nil); err != nil {
		t.Fatalf("建 confirmed fact: %v", err)
	}
	if s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
		t.Fatal("有效产出到来不应触发暂停")
	}
	st = stallSnapshot(t, s.engine, task.ID)
	if st.noProgressRounds != 0 {
		t.Fatalf("有效产出应重置无进展轮数到 0，got %d", st.noProgressRounds)
	}
	if !st.progressAnchor.Equal(now) {
		t.Fatalf("有效产出应把窗口锚点更新为当前时刻")
	}
	// 规划轮边界（noteWrapupRoundResult）检测到有效产出时，本轮也不计为无进展轮。
	now = now.Add(time.Minute)
	if _, err := pg.Exploration(task.ExpID).AddNode(db.KindFinding,
		map[string]any{"summary": "验证通过并结案的 finding"}, 5, "confirmed", "verifier", nil); err != nil {
		t.Fatalf("建 confirmed finding: %v", err)
	}
	before, _ := task.Store.CountIntents()
	s.engine.noteWrapupRoundResult(task, before)
	st = stallSnapshot(t, s.engine, task.ID)
	if st.noProgressRounds != 0 {
		t.Fatalf("有效产出当轮的规划边界不应计为无进展轮，got %d", st.noProgressRounds)
	}
	paused, status := stallTaskFlags(t, pg, task.ID)
	if paused || status == "done" || status == "timeout" {
		t.Fatalf("有效产出后任务不应暂停/终态：paused=%v status=%q", paused, status)
	}
}

// 测试 3：只有 dismissed / candidate / refuted 写回不算有效产出，窗口继续走并最终暂停。
func TestProgressStallIneffectiveStatesDoNotResetWindow(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "无效态写回不算产出")
	setStallThresholds(t, pg, "2", "1440")
	exp := pg.Exploration(task.ExpID)
	for _, tc := range []struct {
		kind  string
		state string
	}{
		{db.KindFact, "candidate"},
		{db.KindFact, "dismissed"},
		{db.KindFact, "refuted"},
		{db.KindFinding, "dismissed"},
	} {
		if _, err := exp.AddNode(tc.kind, map[string]any{"summary": tc.kind + "-" + tc.state}, 5, tc.state, "worker", nil); err != nil {
			t.Fatalf("建 %s/%s 节点: %v", tc.kind, tc.state, err)
		}
	}
	snap, err := queryEffectiveOutput(task)
	if err != nil {
		t.Fatalf("查有效产出快照: %v", err)
	}
	if snap.Count != 0 {
		t.Fatalf("dismissed/candidate/refuted 不应计入有效产出，count=%d", snap.Count)
	}
	if s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
		t.Fatal("第 1 轮未到阈值不应暂停")
	}
	if !s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
		t.Fatal("无效态写回不应重置窗口：第 2 轮应达到阈值并触发暂停")
	}
	paused, status := stallTaskFlags(t, pg, task.ID)
	if !paused {
		t.Fatal("触发后任务应进入 paused")
	}
	if status == "done" || status == "timeout" {
		t.Fatalf("无进展暂停不得写 done/timeout，got %q", status)
	}
}

// 测试 4：运行中意图未结算时不触发暂停（即使轮次阈值已达标）。
func TestProgressStallDoesNotTriggerWhileIntentRunning(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "运行中意图保护")
	setStallThresholds(t, pg, "1", "1440")
	addStallIntent(t, task, "仍在跑的长任务", "running")

	if s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
		t.Fatal("有运行中意图时不得触发暂停")
	}
	if s.engine.maybePauseNoProgress(task, progressBoundarySettlement) {
		t.Fatal("有运行中意图时结算边界也不得触发暂停")
	}
	paused, status := stallTaskFlags(t, pg, task.ID)
	if paused || status == "done" || status == "timeout" {
		t.Fatalf("运行中意图存活时任务不应被暂停/终态：paused=%v status=%q", paused, status)
	}
}

// 测试 5：没有任何 timeout/deadline 的任务同样会被无进展窗口暂停。
func TestProgressStallPausesTaskWithoutTimeout(t *testing.T) {
	s, pg := wiringServer(t)
	task := wiringTask(t, s, "无 timeout 任务也应暂停")
	setStallThresholds(t, pg, "1", "1440")
	if !s.engine.maybePauseNoProgress(task, progressBoundaryPlanning) {
		t.Fatal("无 timeout 任务达到无进展阈值应触发暂停")
	}
	paused, status := stallTaskFlags(t, pg, task.ID)
	if !paused || status == "done" || status == "timeout" {
		t.Fatalf("应仅暂停（非 done/timeout）：paused=%v status=%q", paused, status)
	}
	if !s.engine.IsPaused(task.ID) {
		t.Fatal("引擎 paused 标记应置位")
	}
	// 人工恢复：resume 后窗口与暂停位重置（仅断言引擎侧解除 paused + 窗口清空）。
	s.engine.Resume(task)
	if s.engine.IsPaused(task.ID) {
		t.Fatal("Resume 后引擎不应仍处于 paused")
	}
	st := stallSnapshot(t, s.engine, task.ID)
	if st.noProgressPaused || st.noProgressRounds != 0 {
		t.Fatalf("Resume 后无进展窗口应重置：paused=%v rounds=%d", st.noProgressPaused, st.noProgressRounds)
	}
}

// 测试 7：settings 键上下限夹取 + 日志、坏值回落默认、缺省默认生效、
// 生效值进入受保护只读诊断面，并挂进既有 /api/metrics。
func TestProgressStallSettingsClampFallbackAndDiagnostics(t *testing.T) {
	s, pg := wiringServer(t)
	setStallThresholds(t, pg, "", "")

	// 缺省：两个键缺失 → 默认值生效。
	st := readProgressStallSettings(pg)
	if st.Rounds != defaultStagnationPauseRounds || st.Minutes != defaultStagnationPauseMinutes {
		t.Fatalf("缺省应取默认 (%d,%d)，got (%d,%d)",
			defaultStagnationPauseRounds, defaultStagnationPauseMinutes, st.Rounds, st.Minutes)
	}
	if st.RoundsStatus != "default" || st.MinutesStatus != "default" {
		t.Fatalf("缺省状态应为 default，got (%s,%s)", st.RoundsStatus, st.MinutesStatus)
	}

	var buf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevOut)

	// 越界：高值夹到上限，低值夹到下限，且记日志。
	if err := pg.SetSetting(StagnationPauseRoundsSettingKey, "99999"); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSetting(StagnationPauseMinutesSettingKey, "0"); err != nil {
		t.Fatal(err)
	}
	st = readProgressStallSettings(pg)
	if st.Rounds != maxStagnationPauseRounds || st.Minutes != minStagnationPauseMinutes {
		t.Fatalf("越界应夹取到 (%d,%d)，got (%d,%d)",
			maxStagnationPauseRounds, minStagnationPauseMinutes, st.Rounds, st.Minutes)
	}
	if st.RoundsStatus != "clamped" || st.MinutesStatus != "clamped" {
		t.Fatalf("越界状态应为 clamped，got (%s,%s)", st.RoundsStatus, st.MinutesStatus)
	}
	logs := buf.String()
	if !strings.Contains(logs, "夹取") || !strings.Contains(logs, StagnationPauseRoundsSettingKey) || !strings.Contains(logs, StagnationPauseMinutesSettingKey) {
		t.Fatalf("越界夹取必须记日志，got %q", logs)
	}

	// 坏值：非整数回落默认并记日志。
	buf.Reset()
	if err := pg.SetSetting(StagnationPauseRoundsSettingKey, "not-a-number"); err != nil {
		t.Fatal(err)
	}
	st = readProgressStallSettings(pg)
	if st.Rounds != defaultStagnationPauseRounds || st.RoundsStatus != "fallback" {
		t.Fatalf("坏值应回落默认 %d（fallback），got %d (%s)", defaultStagnationPauseRounds, st.Rounds, st.RoundsStatus)
	}
	if !strings.Contains(buf.String(), "回落默认") {
		t.Fatalf("坏值回落默认必须记日志，got %q", buf.String())
	}

	// 合法值生效并出现在只读诊断面（受 requireAuth 保护）。
	if err := pg.SetSetting(StagnationPauseRoundsSettingKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSetting(StagnationPauseMinutesSettingKey, "15"); err != nil {
		t.Fatal(err)
	}
	log.SetOutput(prevOut)

	h := s.Handler()
	// 无 token → 401（受保护只读面）。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/diagnostics/progress-stall", nil))
	if rec.Code != 401 {
		t.Fatalf("只读诊断面应受鉴权保护，无 token 状态码 want 401 got %d", rec.Code)
	}
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("签测试 token: %v", err)
	}
	req := httptest.NewRequest("GET", "/api/diagnostics/progress-stall", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("只读诊断面应 200，got %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("诊断面不是合法 JSON: %v", err)
	}
	if out["effective_rounds"] != float64(7) || out["effective_minutes"] != float64(15) {
		t.Fatalf("诊断面应回显生效阈值 (7,15)，got %v / %v", out["effective_rounds"], out["effective_minutes"])
	}
	settings, _ := out["settings"].(map[string]any)
	rs, _ := settings[StagnationPauseRoundsSettingKey].(map[string]any)
	if rs == nil || rs["effective"] != float64(7) || rs["status"] != "configured" {
		t.Fatalf("诊断面缺 settings 生效值/状态: %v", settings)
	}
	tele, _ := out["telemetry"].(map[string]any)
	for _, k := range []string{"zero_writes_total", "wrapup_triggered_total", "wrapup_resets_total", "no_progress_pauses_total"} {
		if _, ok := tele[k]; !ok {
			t.Fatalf("诊断面遥测缺 %s: %v", k, tele)
		}
	}

	// 既有 /api/metrics 同样暴露遥测计数器。
	mreq := httptest.NewRequest("GET", "/api/metrics", nil)
	mreq.Header.Set("Authorization", "Bearer "+tok)
	mrec := httptest.NewRecorder()
	h.ServeHTTP(mrec, mreq)
	if mrec.Code != 200 {
		t.Fatalf("/api/metrics 应 200，got %d %s", mrec.Code, mrec.Body.String())
	}
	mbody := mrec.Body.String()
	for _, name := range []string{
		"artex_stagnation_zero_writes_total",
		"artex_stagnation_wrapup_triggered_total",
		"artex_stagnation_wrapup_resets_total",
		"artex_no_progress_pauses_total",
	} {
		if !strings.Contains(mbody, name) {
			t.Fatalf("/api/metrics 缺计数器 %s:\n%s", name, mbody)
		}
	}
}
