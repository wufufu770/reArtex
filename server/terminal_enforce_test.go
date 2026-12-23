package server

// TIMEOUT-ENFORCE-1（0.18.128）：终态提交取消在飞执行 + 认领守卫 + 统计口径。
// 独立新文件，不改既有测试。

import (
	"context"
	"errors"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

func TestCancelExecWithTerminalCause(t *testing.T) {
	e := NewEngine(nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	e.execMu.Lock()
	e.execCancel["7"] = cancel
	e.execCtx["7"] = ctx
	e.execMu.Unlock()

	e.cancelExec("7", agent.AbortTaskTerminal)
	if !errors.Is(context.Cause(ctx), agent.AbortTaskTerminal) {
		t.Fatalf("应以 AbortTaskTerminal 取消，实际 %v", context.Cause(ctx))
	}

	// 未知任务：空转不 panic。
	e.cancelExec("404", agent.AbortTaskTerminal)
}

func TestTerminalCauseIsNotPauseClass(t *testing.T) {
	// 暂停类 cause 会让意图退回 open；终态 cause 不得混入。
	for _, c := range []error{agent.AbortPausedByUser, agent.AbortPausedByOrchestrator, agent.AbortPausedRaceGuard} {
		if errors.Is(c, agent.AbortTaskTerminal) {
			t.Fatalf("终态 cause 不得与暂停类混同: %v", c)
		}
	}
}
