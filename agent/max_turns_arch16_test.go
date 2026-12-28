package agent

import "testing"

// 任务 1.6：MaxTurns 默认从 0=不限改为硬上限（8–12，可按画像缩放但不得无限）。
func TestIntentMaxTurnsNeverUnlimited(t *testing.T) {
	if got := BoundIntentMaxTurns(0); got != IntentMaxTurnsDefault || got < 8 || got > 12 {
		t.Fatalf("0（缺省）应落到 8–12 的硬上限，got=%d", got)
	}
	if got := BoundIntentMaxTurns(-1); got != IntentMaxTurnsDefault {
		t.Fatalf("负值不得视为不限，got=%d", got)
	}
	if got := BoundIntentMaxTurns(999); got > 12 {
		t.Fatalf("配置值不得越过 12 的硬帽，got=%d", got)
	}
	if got := BoundIntentMaxTurns(6); got != 6 {
		t.Fatalf("显式较小上限应保留，got=%d", got)
	}
}

func TestScaledIntentMaxTurnsProfileBounded(t *testing.T) {
	for _, rounds := range []int{0, 3, 6, 10} {
		for _, configured := range []int{0, -1, 4, 10, 100} {
			got := ScaledIntentMaxTurns(configured, rounds)
			if got <= 0 || got > IntentMaxTurnsHardCap {
				t.Fatalf("ScaledIntentMaxTurns(%d,%d)=%d 越界", configured, rounds, got)
			}
		}
	}
	if fast := ScaledIntentMaxTurns(0, 3); fast >= ScaledIntentMaxTurns(0, 10) {
		t.Fatalf("画像缩放应单调（fast < super_heavy）: fast=%d heavy=%d",
			fast, ScaledIntentMaxTurns(0, 10))
	}
}
