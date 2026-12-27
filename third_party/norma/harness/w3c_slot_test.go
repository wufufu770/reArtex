package harness

// W3C §3.2 发现 1 / V3：未知非空 ToolSlot 的 argument delta 不得喂入
// transcript 累加器，否则 acc.Message() 会把孤立参数追加到最后一个工具调用，
// 使 transcript 与实际派发参数分叉。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

func TestOrphanSlotDeltaDoesNotPolluteTranscript(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"main.go", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var warns []string
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewGlob()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		OnWarn:         func(msg string) { warns = append(warns, msg) },
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "g1", ToolName: "Glob", ToolSlot: "0", ToolIndex: 0},
			{Type: llm.SEToolInputJSON, Text: `{"pattern":"*.go"}`, ToolSlot: "0"},
			// 无对应 SEToolUseStart 的孤儿槽：不得污染 transcript 中最后一个工具参数。
			{Type: llm.SEToolInputJSON, Text: `{"pattern":"*.txt"}`, ToolSlot: "ghost"},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	}}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	// transcript 中的 assistant tool_use 必须与实际派发参数一致。
	if len(term.Messages) < 3 {
		t.Fatalf("消息数不足: %d", len(term.Messages))
	}
	asst := term.Messages[1].Content
	if len(asst) != 1 || asst[0].Type != llm.BlockToolUse || string(asst[0].Input) != `{"pattern":"*.go"}` {
		t.Fatalf("transcript 被孤儿槽 delta 污染: %+v", asst)
	}
	// 实际执行的 Glob 结果也必须与 transcript 的 *.go 一致。
	res := term.Messages[2].Content[0]
	if res.ToolUseID != "g1" || len(res.Content) == 0 {
		t.Fatalf("tool_result 配对异常: %+v", res)
	}
	text := res.Content[0].Text
	if res.IsError || !strings.Contains(text, "main.go") || strings.Contains(text, "notes.txt") {
		t.Fatalf("派发结果与 transcript 参数不一致: isError=%v text=%q", res.IsError, text)
	}
	foundWarn := false
	for _, w := range warns {
		if strings.Contains(w, `tool slot "ghost"`) && strings.Contains(w, "unmatched argument delta dropped") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("孤儿槽未告警: %v", warns)
	}
}

func TestEarlySlotDeltaReplayedIntoMatchingTranscript(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"main.go", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewGlob()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			// slot 1 的参数先于其 tool_use_start 到达，且此时无任何在飞工具。
			{Type: llm.SEToolInputJSON, Text: `{"pattern":"*.t`, ToolSlot: "1"},
			{Type: llm.SEToolUseStart, ToolID: "g0", ToolName: "Glob", ToolSlot: "0", ToolIndex: 0},
			{Type: llm.SEToolInputJSON, Text: `{"pattern":"*.go"}`, ToolSlot: "0"},
			{Type: llm.SEToolUseStart, ToolID: "g1", ToolName: "Glob", ToolSlot: "1", ToolIndex: 1},
			{Type: llm.SEToolInputJSON, Text: `xt"}`, ToolSlot: "1"},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	}}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	asst := term.Messages[1].Content
	if len(asst) != 2 || string(asst[0].Input) != `{"pattern":"*.go"}` || string(asst[1].Input) != `{"pattern":"*.txt"}` {
		t.Fatalf("先到 delta 与 transcript/派发不一致: %+v", asst)
	}
	got0, got1 := term.Messages[2].Content[0].Content[0].Text, term.Messages[2].Content[1].Content[0].Text
	if term.Messages[2].Content[0].ToolUseID != "g0" || term.Messages[2].Content[1].ToolUseID != "g1" ||
		!strings.Contains(got0, "main.go") || strings.Contains(got0, "notes.txt") ||
		!strings.Contains(got1, "notes.txt") || strings.Contains(got1, "main.go") {
		t.Fatalf("派发结果错配: %q / %q", got0, got1)
	}
}
