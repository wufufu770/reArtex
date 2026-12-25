package server

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 纯逻辑校验（不碰共享派生库）：留存天数可配置、截止时刻计算、nil 安全与 ctx 退出。
// DB 侧删除/索引的集成验证由真实回归覆盖，本文件避免与并行测试争抢测试库。

func TestLogRetentionDaysConfig(t *testing.T) {
	t.Setenv("ARTEX_LOG_RETENTION_DAYS", "")
	if defaultLogRetentionDays != 30 {
		t.Fatalf("默认留存常量应为 30，got %d", defaultLogRetentionDays)
	}
	if got := logRetentionDays(); got != defaultLogRetentionDays {
		t.Fatalf("默认留存天数应为 %d，got %d", defaultLogRetentionDays, got)
	}
	for _, tc := range []struct {
		env  string
		want int
	}{
		{"7", 7},
		{"365", 365},
		{" 14 ", 14},
		{"0", 30},
		{"-5", 30},
		{"abc", 30},
	} {
		t.Setenv("ARTEX_LOG_RETENTION_DAYS", tc.env)
		if got := logRetentionDays(); got != tc.want {
			t.Errorf("ARTEX_LOG_RETENTION_DAYS=%q：want %d, got %d", tc.env, tc.want, got)
		}
	}
}

func TestLogRetentionCutoff(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	if got, want := logRetentionCutoff(now, 30), now.Add(-720*time.Hour); !got.Equal(want) {
		t.Fatalf("30 天截止时刻：want %s, got %s", want, got)
	}
	if got, want := logRetentionCutoff(now, 7), now.Add(-168*time.Hour); !got.Equal(want) {
		t.Fatalf("7 天截止时刻：want %s, got %s", want, got)
	}
	if logRetentionSweepInterval <= 0 || logRetentionSweepBatch <= 0 {
		t.Fatalf("清扫周期与批次必须为正：interval=%s batch=%d", logRetentionSweepInterval, logRetentionSweepBatch)
	}
}

func TestLogRetentionSweeperNilSafety(t *testing.T) {
	// 数据库或上下文为空时如实记日志并返回，不 panic、不忙等。
	RunLogRetentionSweeper(context.Background(), nil)
	RunLogRetentionSweeper(nil, nil)
	RunLogRetentionSweeper(nil, &db.DB{})

	if n, err := sweepLogRetention(context.Background(), nil); err != nil || n != 0 {
		t.Fatalf("nil 库应无操作：n=%d err=%v", n, err)
	}
	if n, err := sweepLogRetention(nil, nil); err != nil || n != 0 {
		t.Fatalf("nil 上下文应无操作：n=%d err=%v", n, err)
	}
}
