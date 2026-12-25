package harness

// TOOL-SLOT-1：harness 流式装配按 ToolSlot 路由交错参数，不派发空 {} 或错参。

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

func TestInterleavedToolSlotDispatch(t *testing.T) {
	dir := t.TempDir()
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewGlob()),
		PermissionMode: permission.ModeDefault,
		WorkingDir:     dir,
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "g1", ToolName: "Glob", ToolSlot: "0", ToolIndex: 0},
			{Type: llm.SEToolUseStart, ToolID: "g2", ToolName: "Glob", ToolSlot: "1", ToolIndex: 1},
			// 交错参数：slot 1 先来一段，slot 0 后完成。
			{Type: llm.SEToolInputJSON, Text: `{"pattern":"*.t`, ToolSlot: "1"},
			{Type: llm.SEToolInputJSON, Text: `{"pattern":"*.go"}`, ToolSlot: "0"},
			{Type: llm.SEToolInputJSON, Text: `xt"}`, ToolSlot: "1"},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	}}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	results := term.Messages[1].Content
	if len(results) != 2 || results[0].ID != "g1" || results[1].ID != "g2" {
		t.Fatalf("并行结果顺序不符: %+v", results)
	}
	if string(results[0].Input) != `{"pattern":"*.go"}` || string(results[1].Input) != `{"pattern":"*.txt"}` {
		t.Fatalf("交错参数错配: %q / %q (all messages=%+v)", results[0].Input, results[1].Input, term.Messages)
	}
}
