package server

// SUPERVISION-SKIP-1：快照无变化确定性跳过，降级/变化/最长静默不跳过。

import (
	"testing"
	"time"
)

func TestSupervisionShouldSkipOnlyOnIdenticalHealthySnapshot(t *testing.T) {
	const id = "sup-skip-test"
	t.Cleanup(func() {
		supervisionMu.Lock()
		delete(supervisionLastSnapshot, id)
		delete(supervisionLastRun, id)
		supervisionMu.Unlock()
	})
	now := time.Now()
	if supervisionShouldSkip(id, "snapshot-A", false, now) {
		t.Fatal("首轮不得跳过")
	}
	if !supervisionShouldSkip(id, "snapshot-A", false, now.Add(3*time.Minute)) {
		t.Fatal("相同健康快照应跳过")
	}
	if supervisionShouldSkip(id, "snapshot-B", false, now.Add(6*time.Minute)) {
		t.Fatal("快照变化后不得跳过")
	}
	if supervisionShouldSkip(id, "snapshot-B", true, now.Add(9*time.Minute)) {
		t.Fatal("降级快照不得跳过")
	}
	if supervisionShouldSkip(id, "snapshot-B", false, now.Add(9*time.Minute+supervisionMaxSilent)) {
		t.Fatal("超过最长静默心跳不得跳过")
	}
}
