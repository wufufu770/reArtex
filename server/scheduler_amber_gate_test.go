package server

// SCHED-AMBER-GATE-1：5s tick 不再为小时级 Amber curator 无条件起 goroutine。

import (
	"strconv"
	"testing"
	"time"
)

func TestAmberCuratorDueWatermark(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	sc := newScheduler(s)
	t.Cleanup(func() { _ = m.pg.SetSchedState(schedKeyAmberCurator, "") })

	// 未设水位 ⇒ 到期。
	_ = m.pg.SetSchedState(schedKeyAmberCurator, "")
	if !sc.amberCuratorDue() {
		t.Fatal("无水位时应到期")
	}
	// 刚跑过 ⇒ 不到期（720 tick 中 719 次不发 goroutine）。
	if err := m.pg.SetSchedState(schedKeyAmberCurator, strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if sc.amberCuratorDue() {
		t.Fatal("水位未到 1h 时不得重复起 goroutine")
	}
	// 超过间隔 ⇒ 到期。
	if err := m.pg.SetSchedState(schedKeyAmberCurator, strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if !sc.amberCuratorDue() {
		t.Fatal("超过 1h 水位应到期")
	}
}
