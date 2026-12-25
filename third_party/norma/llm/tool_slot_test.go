package llm

// TOOL-SLOT-1：并行 tool_calls 交错 delta 按 ToolSlot 分流到正确调用。

import "testing"

func TestAccumulatorInterleavedToolSlots(t *testing.T) {
	a := NewAccumulator()
	events := []StreamEvent{
		{Type: SEToolUseStart, ToolID: "c0", ToolName: "Bash", ToolSlot: "0", ToolIndex: 0},
		{Type: SEToolUseStart, ToolID: "c1", ToolName: "Bash", ToolSlot: "1", ToolIndex: 1},
		// c1 参数先到，c0 参数交错后到。
		{Type: SEToolInputJSON, Text: `{"command":"one"}`, ToolSlot: "1"},
		{Type: SEToolInputJSON, Text: `{"command":"zero"}`, ToolSlot: "0"},
	}
	for _, ev := range events {
		a.Add(ev)
	}
	msg := a.Message()
	if len(msg.Content) != 2 {
		t.Fatalf("tool_use 块数 %d，期望 2", len(msg.Content))
	}
	if string(msg.Content[0].Input) != `{"command":"zero"}` || string(msg.Content[1].Input) != `{"command":"one"}` {
		t.Fatalf("交错参数错配: %q / %q", msg.Content[0].Input, msg.Content[1].Input)
	}
}

func TestParseOpenAIToolSlotIndex(t *testing.T) {
	frame := `{"id":"x","choices":[{"delta":{"tool_calls":[{"index":0,"id":"c0","function":{"name":"Bash","arguments":"{\"a\":1}"}}]}}]}`
	evs, _, _, _ := parseOpenAIFrame(frame, map[int]bool{})
	found := false
	for _, ev := range evs {
		if ev.Type == SEToolInputJSON && ev.ToolSlot == "0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("argument delta 未携带 ToolSlot: %+v", evs)
	}
}
