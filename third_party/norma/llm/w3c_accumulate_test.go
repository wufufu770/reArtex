package llm

// W3C §3.2 发现 1 / V3：累加器仅允许无槽键的 SEToolInputJSON 回退到
// toolInputs[n-1]；未知非空槽必须丢弃，不能污染最后一个工具参数。

import "testing"

func TestAccumulatorUnknownNonEmptySlotDiscarded(t *testing.T) {
	cases := []struct {
		name, first, orphan, want string
	}{
		{
			name:   "invalid JSON when concatenated",
			first:  `{"command":"echo ok"}`,
			orphan: `{"command":"echo pwned"}`,
			want:   `{"command":"echo ok"}`,
		},
		{
			name:   "partial orphan text",
			first:  `{"pattern":"*.go"}`,
			orphan: `"extra":true`,
			want:   `{"pattern":"*.go"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAccumulator()
			a.Add(StreamEvent{Type: SEToolUseStart, ToolID: "c0", ToolName: "Bash", ToolSlot: "0", ToolIndex: 0})
			a.Add(StreamEvent{Type: SEToolInputJSON, Text: tc.first, ToolSlot: "0"})
			a.Add(StreamEvent{Type: SEToolInputJSON, Text: tc.orphan, ToolSlot: "ghost"})
			uses := a.Message().ToolUses()
			if len(uses) != 1 || string(uses[0].Input) != tc.want {
				t.Fatalf("未知槽 delta 污染最后一个工具参数: got %+v, want %s", uses, tc.want)
			}
		})
	}
}

func TestAccumulatorEmptySlotFallbackPreserved(t *testing.T) {
	a := NewAccumulator()
	a.Add(StreamEvent{Type: SEToolUseStart, ToolID: "c0", ToolName: "Bash", ToolSlot: "0", ToolIndex: 0})
	a.Add(StreamEvent{Type: SEToolInputJSON, Text: `{"a":`, ToolSlot: ""})
	a.Add(StreamEvent{Type: SEToolInputJSON, Text: `1}`, ToolSlot: ""})
	uses := a.Message().ToolUses()
	if len(uses) != 1 || string(uses[0].Input) != `{"a":1}` {
		t.Fatalf("无槽键回退失效: %+v", uses)
	}
}
