package db

import (
	"context"
	"strings"
	"testing"
)

// A8（0.18.6）：审计留痕失败必须上抛，不得吞。
//
// 用「关库」造出「入队 INSERT 失败 + 审计追加也失败」的现场：旧实现
// `_, _ = d.AppendAuditEvent(...)` 会把审计失败吞掉、只回入队错误，
// 调用方无从知道审计链缺了这一条。
func TestEnqueueValidationAuditFailurePropagates(t *testing.T) {
	d, taskID := valqSetup(t)
	f := seedValqFinding(t, d, taskID, "low")
	if err := d.EnqueueFindingValidation(context.Background(), f, 0); err != nil {
		t.Fatalf("首次入队: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("关库: %v", err)
	}
	err := d.EnqueueFindingValidation(context.Background(), f, 0)
	if err == nil {
		t.Fatal("关库后入队应失败")
	}
	if !strings.Contains(err.Error(), "审计留痕失败") {
		t.Fatalf("审计写失败必须上抛（不得吞），实际: %v", err)
	}
}
