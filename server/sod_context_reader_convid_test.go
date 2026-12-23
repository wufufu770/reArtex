package server

// RETEST-OBS-1b（0.18.124）：SoD 上下文读法补 ConversationID（此前审计行恒
// conv=0）。零值语义保持不变。独立新文件，不改既有测试。

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/sod"
)

func TestSodReaderFillsConversationID(t *testing.T) {
	_, s := sodReaderServer(t)

	// 带任务的非 worker 路径：ConversationID 取自 ctx。
	ctx := intercept.WithConvID(agent.WithAgentKey(
		agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: 5}), "planner"), 42)
	got := (s.sodContextReader())(ctx)
	if got.TaskID != 5 || got.ConversationID != 42 || got.AgentKey != "planner" {
		t.Fatalf("应填 ConversationID=42，got %+v", got)
	}

	// 无会话 id：保持零值（不伪造）。
	ctx0 := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: 5})
	if got := (s.sodContextReader())(ctx0); got.ConversationID != 0 {
		t.Fatalf("无会话 id 时应为 0，got %+v", got)
	}

	// 无任务路径：仍是显式空上下文（零值语义钉子）。
	ctxNoTask := intercept.WithConvID(agent.WithRunInfo(context.Background(), agent.RunInfo{SessionID: "conv-1"}), 42)
	if got := (s.sodContextReader())(ctxNoTask); got != (sod.RunContext{}) {
		t.Fatalf("无任务路径必须保持空上下文，got %+v", got)
	}
}
