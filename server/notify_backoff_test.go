package server

// NOTIF-IDEM-1f（0.18.95）：退避下标语义。attempts 在领取时已 +1，首次失败
// attempts=1 必须取第一档 1s。独立新测试文件，不改既有测试。

import (
	"testing"
	"time"
)

func TestBackoffForAttempts(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, time.Second}, // 防御：未领取的 0 按第一档
		{1, time.Second}, // 首次失败
		{2, 5 * time.Second},
		{3, 30 * time.Second},
		{9, 30 * time.Second}, // 超界按最后一档
	}
	for _, c := range cases {
		if got := backoffFor(c.attempts); got != c.want {
			t.Fatalf("backoffFor(%d)=%v，期望 %v", c.attempts, got, c.want)
		}
	}
}
