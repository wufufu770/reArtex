package server

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// v0.18.82（DEADLINE-STAMP-1）：SetTerminalStatusGuarded 对非终态入参也盖
// completed_at 的现场缺陷回归。SQL 的 WHERE 只保证「目标任务尚未终态」，不校验
// 入参；零产出守卫以 "paused" 调用它（server/engine.go refuseDoneIfNoOutput），
// 旧实现无条件 completed_at = COALESCE(completed_at, now()) 把暂停任务盖上完成
// 时刻，且 COALESCE 保证该假时间戳此后不会被清除 —— DB 字段契约（非终态为 nil）、
// 内存句柄 / DTO（completed_at / completed_unix）、报告与归档恢复全部失真。
//
// 本文件钉住修复后的口径：
//   - 非终态入参（paused）：status 落库、completed_at IS NULL、内存句柄 CompletedAt=0、
//     DTO completed_unix=0 / completed_at=""；
//   - 终态入参（done）：盖一次 completed_at（DB 非空 + 内存句柄非 0）；已终态任务再调
//     guarded 写终态 won=false 且第一次盖的 completed_at 不被改写；
//   - 连续终态写入不重复盖章（completed_at 保持第一次的值，DB 与内存一致）；
//   - 离开终态回到非终态：completed_at 清空（SetStatus 的 ELSE NULL 口径）。

// deadlineStampStubHeadline 阻断终态总结的生产 LLM 生成器（零真实 LLM 请求；走
// 模板兜底）。与 task_summary_test.go:253 同一注入点（Manager.TaskHeadlineGen）。
func deadlineStampStubHeadline(s *Server) {
	s.m.TaskHeadlineGen = func(_ context.Context, _ TaskResult, _ string) (string, error) {
		return "", errors.New("测试桩：走模板")
	}
}

// deadlineStampDBRow 读 tasks 表的 status 与 completed_at 原始列。
func deadlineStampDBRow(t *testing.T, pg *db.DB, id string) (string, sql.NullTime) {
	t.Helper()
	var status string
	var completedAt sql.NullTime
	if err := pg.QueryRow(`SELECT status, completed_at FROM tasks WHERE id=$1`, id).Scan(&status, &completedAt); err != nil {
		t.Fatalf("读 tasks(status, completed_at) 失败: %v", err)
	}
	return status, completedAt
}

// 核心正例：非终态入参 "paused" 不得盖 completed_at（DB 列 NULL、内存句柄 0、DTO 空）。
func TestDeadlineStampPausedDoesNotStamp(t *testing.T) {
	s, pg := wiringServer(t)
	deadlineStampStubHeadline(s)
	task := wiringTask(t, s, "DEADLINE-STAMP-1 暂停不得盖完成时刻")

	won, err := s.m.SetTaskStatusGuarded(task.ID, "paused")
	if err != nil {
		t.Fatalf("SetTaskStatusGuarded(paused) 报错: %v", err)
	}
	if !won {
		t.Fatal("零产出守卫口径（paused）应抢到写入（won=true）")
	}

	// DB 列：status='paused' 且 completed_at IS NULL。
	status, completedAt := deadlineStampDBRow(t, pg, task.ID)
	if status != "paused" {
		t.Fatalf("tasks.status 应为 paused: got %q", status)
	}
	if completedAt.Valid {
		t.Fatalf("非终态入参 paused 不得盖 completed_at（旧实现无条件 COALESCE 导致暂停任务显示「已完成于 X」）: got %v", completedAt.Time)
	}

	// 内存句柄：CompletedAt 必须为 0（未完成）。
	handle, ok := s.m.Task(task.ID)
	if !ok || handle == nil {
		t.Fatal("内存句柄缺失")
	}
	if got := handle.lifecycleSnapshot().CompletedAt; got != 0 {
		t.Fatalf("非终态入参 paused 后内存句柄 CompletedAt 应为 0: got %d", got)
	}

	// DTO：completed_at / completed_unix 不得给暂停任务展示完成时刻。
	dto := taskDTO(handle, s.resolvedTaskStatus(handle))
	if dto.CompletedUnix != 0 || dto.CompletedAt != "" {
		t.Fatalf("DTO 不得给暂停任务展示完成时刻: completed_unix=%d completed_at=%q", dto.CompletedUnix, dto.CompletedAt)
	}
}

// 终态不回归：done 盖 completed_at（DB 列非空 + 内存句柄非 0）；已终态任务再调
// guarded 写 timeout：won=false，第一次盖的 completed_at 不被改写。
func TestDeadlineStampTerminalGuardedStampsOnce(t *testing.T) {
	s, pg := wiringServer(t)
	deadlineStampStubHeadline(s)
	task := wiringTask(t, s, "DEADLINE-STAMP-1 终态只盖一次")

	won, err := s.m.SetTaskStatusGuarded(task.ID, "done")
	if err != nil || !won {
		t.Fatalf("首次终态写入 done 应成功: won=%v err=%v", won, err)
	}
	status, first := deadlineStampDBRow(t, pg, task.ID)
	if status != "done" {
		t.Fatalf("tasks.status 应为 done: got %q", status)
	}
	if !first.Valid {
		t.Fatal("终态入参 done 必须盖 completed_at")
	}

	handle, ok := s.m.Task(task.ID)
	if !ok || handle == nil {
		t.Fatal("内存句柄缺失")
	}
	memFirst := handle.lifecycleSnapshot().CompletedAt
	if memFirst == 0 {
		t.Fatal("终态落库后内存句柄 CompletedAt 不得为 0（DTO 要显示完成时刻）")
	}

	// 等过一秒，确保若第二次写入错误地重盖 now()，时间戳会明显变化。
	time.Sleep(1100 * time.Millisecond)

	won2, err2 := s.m.SetTaskStatusGuarded(task.ID, "timeout")
	if err2 != nil {
		t.Fatalf("已终态任务再调 guarded 不应报错: %v", err2)
	}
	if won2 {
		t.Fatal("已 done 任务再调 SetTaskStatusGuarded(timeout) 应 won=false（WHERE 守卫）")
	}
	status2, second := deadlineStampDBRow(t, pg, task.ID)
	if status2 != "done" {
		t.Fatalf("won=false 不得改写已终态任务的状态: got %q", status2)
	}
	if !second.Valid || !second.Time.Equal(first.Time) {
		t.Fatalf("won=false 不得改写第一次盖的 completed_at: first=%v second=%v", first.Time, second.Time)
	}
	if got := handle.lifecycleSnapshot().CompletedAt; got != memFirst {
		t.Fatalf("won=false 不得改写内存句柄 CompletedAt: first=%d second=%d", memFirst, got)
	}
}

// 不重复盖章：同一任务连续两次终态写入，completed_at 保持第一次的值（DB 与内存一致）。
func TestDeadlineStampNoDoubleStamp(t *testing.T) {
	s, pg := wiringServer(t)
	deadlineStampStubHeadline(s)
	task := wiringTask(t, s, "DEADLINE-STAMP-1 终态不重复盖章")

	if err := s.m.SetTaskStatus(task.ID, "failed"); err != nil {
		t.Fatalf("首次终态写入 failed 失败: %v", err)
	}
	_, first := deadlineStampDBRow(t, pg, task.ID)
	if !first.Valid {
		t.Fatal("终态入参 failed 必须盖 completed_at")
	}
	handle, ok := s.m.Task(task.ID)
	if !ok || handle == nil {
		t.Fatal("内存句柄缺失")
	}
	memFirst := handle.lifecycleSnapshot().CompletedAt
	if memFirst == 0 {
		t.Fatal("终态落库后内存句柄 CompletedAt 不得为 0")
	}

	// 等过一秒，确保若第二次写入重盖 now()，时间戳会明显变化。
	time.Sleep(1100 * time.Millisecond)

	if err := s.m.SetTaskStatus(task.ID, "timeout"); err != nil {
		t.Fatalf("再次终态写入 timeout 失败: %v", err)
	}
	status, second := deadlineStampDBRow(t, pg, task.ID)
	if status != "timeout" {
		t.Fatalf("第二次终态写入后 status 应为 timeout: got %q", status)
	}
	if !second.Valid || !second.Time.Equal(first.Time) {
		t.Fatalf("连续终态写入不得重复盖章（COALESCE 保持第一次）: first=%v second=%v", first.Time, second.Time)
	}
	if got := handle.lifecycleSnapshot().CompletedAt; got != memFirst {
		t.Fatalf("连续终态写入不得重复盖章（内存镜像）: first=%d second=%d", memFirst, got)
	}
}

// 非终态清除：先让任务进终态（completed_at 有值），再走真实生产入口回到非终态
// （s.m.SetTaskStatus → db.SetStatus 的 CASE ... ELSE NULL），completed_at 必须清空
// （DB NULL、内存句柄 0），避免「回到非终态却留着陈旧完成时刻」。
func TestDeadlineStampLeavingTerminalClears(t *testing.T) {
	s, pg := wiringServer(t)
	deadlineStampStubHeadline(s)
	task := wiringTask(t, s, "DEADLINE-STAMP-1 回到非终态清空完成时刻")

	if won, err := s.m.SetTaskStatusGuarded(task.ID, "failed"); err != nil || !won {
		t.Fatalf("前置：终态写入 failed 应成功: won=%v err=%v", won, err)
	}
	_, stamped := deadlineStampDBRow(t, pg, task.ID)
	if !stamped.Valid {
		t.Fatal("前置：终态应已盖 completed_at")
	}

	if err := s.m.SetTaskStatus(task.ID, "running"); err != nil {
		t.Fatalf("回到非终态 running 失败: %v", err)
	}
	status, cleared := deadlineStampDBRow(t, pg, task.ID)
	if status != "running" {
		t.Fatalf("tasks.status 应为 running: got %q", status)
	}
	if cleared.Valid {
		t.Fatalf("回到非终态 running 后 completed_at 应清空（不得留陈旧完成时刻）: got %v", cleared.Time)
	}
	handle, ok := s.m.Task(task.ID)
	if !ok || handle == nil {
		t.Fatal("内存句柄缺失")
	}
	if got := handle.lifecycleSnapshot().CompletedAt; got != 0 {
		t.Fatalf("回到非终态 running 后内存句柄 CompletedAt 应为 0: got %d", got)
	}
}
