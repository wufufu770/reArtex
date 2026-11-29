package server

import (
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/norma/harness"
)

// D-09-W1（0.15.139）：通用三态熔断器 + 意图派发熔断。PG 用例：无库自动跳过。
// 时间参数用 100ms 量级驱动半开窗口（生产 10 分钟；测试注入短时长）。

func shortBreakerCfg() BreakerConfig {
	return BreakerConfig{FailThreshold: 3, OpenDuration: 100 * time.Millisecond, HalfOpenMax: 1}
}

// TestBreakerThreeStateTruthTable：closed→open→half-open→closed 全流转真值表，
// 含半开试探失败回 open、试探丢失的时限重放（防永久阻断）。
func TestBreakerThreeStateTruthTable(t *testing.T) {
	b := NewBreaker(shortBreakerCfg())
	if b.State() != breakerClosed {
		t.Fatalf("初始应 closed，实际 %s", b.State())
	}
	// closed：连败未达阈值前放行；第 3 败触发打开。
	if !b.Allow() {
		t.Fatal("closed 态应放行")
	}
	b.Record(false)
	b.Record(false)
	if b.State() != breakerClosed {
		t.Fatalf("2 败应仍 closed，实际 %s", b.State())
	}
	_, tripped := b.Record(false)
	if !tripped || b.State() != breakerOpen {
		t.Fatalf("第 3 败应触发 open，实际 state=%s tripped=%v", b.State(), tripped)
	}
	// open：不放行；到时后进半开放行一次试探。
	if b.Allow() {
		t.Fatal("open 态不得放行")
	}
	time.Sleep(150 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("open 时长过后应放行半开试探")
	}
	if b.State() != breakerHalfOpen {
		t.Fatalf("应处 half_open，实际 %s", b.State())
	}
	if b.Allow() {
		t.Fatal("试探已消耗（max=1）不得再放行")
	}
	// 半开试探失败 → 回 open 重新计时（不重复报 tripped）。
	_, tripped = b.Record(false)
	if tripped || b.State() != breakerOpen {
		t.Fatalf("半开失败应回 open 且 tripped=false，实际 state=%s tripped=%v", b.State(), tripped)
	}
	// 再次到时 → 试探 → 成功 → closed 清零（卡面④）。
	time.Sleep(150 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("应再次放行试探")
	}
	b.Record(true)
	if b.State() != breakerClosed {
		t.Fatalf("试探成功应 closed，实际 %s", b.State())
	}
	// closed 清零：重新计 3 败才再开。
	b.Record(false)
	b.Record(false)
	if b.State() != breakerClosed {
		t.Fatalf("成功后连败应重新计数，实际 %s", b.State())
	}
	// 试探丢失防永久阻断：消耗试探后不 Record，超时后应重放试探。
	time.Sleep(150 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("应放行试探")
	}
	time.Sleep(150 * time.Millisecond) // 试探窗口耗尽且无 Record
	if !b.Allow() {
		t.Fatal("试探丢失后应重放（熔断不得永久阻断）")
	}
}

// TestBreakerIntentFailsSkipClaim：意图 3 连败熔断期间 claimNext 跳过
// （frontier 仍有、claimed_by 不变）+ 半开恢复后可领 + 成功结算收表清零。
func TestBreakerIntentFailsSkipClaim(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("plan dag schema: %v", err)
	}
	e := s.engine
	e.intentBreakers.cfg = shortBreakerCfg()
	task, _ := concurrencyTestTask(t, s, pg, "熔断跳过")
	intentID := concurrencyTestIntent(t, task, "三连败意图")

	// 三次可重试失败（软模型错误 500）结算记账；第三次触发打开。
	for i := 0; i < 3; i++ {
		e.recordIntentBreaker(task, intentID, "blocked", harness.ReasonModelError, errors.New("provider error: status 500"))
	}
	if got := e.intentBreakers.breaker(intentID).State(); got != breakerOpen {
		t.Fatalf("3 连败后应 open，实际 %s", got)
	}
	// 审计必落（安全要求：绝不静默）——action + intent_id 可查。
	var audits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE action='intent_breaker_open' AND payload::jsonb->>'intent_id'=$1`,
		strconv.FormatInt(intentID, 10)).Scan(&audits); err != nil {
		t.Fatalf("查审计: %v", err)
	}
	if audits != 1 {
		t.Fatalf("熔断打开应落 1 条审计，实际 %d", audits)
	}
	// claimNext 跳过：frontier 仍有该意图，无人认领（claimed_by 不变）。
	if got := e.claimNext(task, "work#1"); got != nil {
		t.Fatalf("熔断期 claimNext 不得认领该意图，实际领到 #%d", got.ID)
	}
	fr, err := task.Store.Frontier(10)
	if err != nil {
		t.Fatalf("读 frontier: %v", err)
	}
	found := false
	for _, n := range fr {
		if n.ID == intentID {
			found = true
		}
	}
	if !found {
		t.Fatal("熔断期意图应仍在 frontier（跳过 ≠ 移除）")
	}
	var owner sql.NullString
	if err := pg.QueryRow(`SELECT claimed_by FROM exploration_nodes WHERE id=$1`, intentID).Scan(&owner); err != nil {
		t.Fatalf("读 claimed_by: %v", err)
	}
	if owner.String != "" {
		t.Fatalf("熔断期 claimed_by 应不变（空），实际 %q", owner.String)
	}

	// 半开恢复：试探窗口过后 claimNext 可领。
	time.Sleep(150 * time.Millisecond)
	got := e.claimNext(task, "work#1")
	if got == nil || got.ID != intentID {
		t.Fatalf("半开试探应放行认领，实际 got=%v", got)
	}

	// 成功结算：收表 + 连败清零（后续两败不再触发）。
	e.recordIntentBreaker(task, intentID, "done", harness.ReasonCompleted, nil)
	e.intentBreakers.clear(intentID) // 与 done 记账同效（幂等）
	e.intentBreakers.recordFail(intentID)
	e.intentBreakers.recordFail(intentID)
	if got := e.intentBreakers.breaker(intentID).State(); got != breakerClosed {
		t.Fatalf("成功清零后两败应仍 closed，实际 %s", got)
	}
}

// TestBreakerNonRetryableNotCounted：不可重试类失败（TOOL_ERROR/SCOPE_DENIED）
// 不计数（卡面②）——多次失败后熔断器仍 closed，claimNext 正常认领。
func TestBreakerNonRetryableNotCounted(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("plan dag schema: %v", err)
	}
	e := s.engine
	e.intentBreakers.cfg = shortBreakerCfg()
	task, _ := concurrencyTestTask(t, s, pg, "不可重试不计数")
	intentID := concurrencyTestIntent(t, task, "钩子停止意图")

	// TOOL_ERROR（钩子停止，Retryable=false）×5：不计数。
	for i := 0; i < 5; i++ {
		e.recordIntentBreaker(task, intentID, "blocked", harness.ReasonHookStopped, errors.New("hook stopped"))
	}
	if got := e.intentBreakers.breaker(intentID).State(); got != breakerClosed {
		t.Fatalf("不可重试失败不得计数，实际 %s", got)
	}
	if got := e.claimNext(task, "work#1"); got == nil || got.ID != intentID {
		t.Fatalf("不计数意图应正常可领，实际 got=%v", got)
	}
	// 取消（aborted）同样不计数。
	e.recordIntentBreaker(task, intentID, "blocked", harness.ReasonAbortedStreaming, nil)
	if got := e.intentBreakers.breaker(intentID).State(); got != breakerClosed {
		t.Fatalf("取消类失败不得计数，实际 %s", got)
	}
}

// TestBreakerDefaultConfigs：通用默认与意图实例参数（卡面：5/5min/1 与 3/10min/1）。
func TestBreakerDefaultConfigs(t *testing.T) {
	d := DefaultBreakerConfig()
	if d.FailThreshold != 5 || d.OpenDuration != 5*time.Minute || d.HalfOpenMax != 1 {
		t.Errorf("通用默认应为 5/5min/1，实际 %+v", d)
	}
	i := IntentBreakerConfig()
	if i.FailThreshold != 3 || i.OpenDuration != 10*time.Minute || i.HalfOpenMax != 1 {
		t.Errorf("意图实例应为 3/10min/1，实际 %+v", i)
	}
}
