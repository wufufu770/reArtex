package llm

// TOOL-SLOT-1：并行 tool_calls 交错 delta 按 ToolSlot 分流到正确调用。

import (
	"strconv"
	"testing"
)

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

// TOOL-SLOT-1：Responses 的 output_item.added (item.id) 与
// function_call_arguments.delta (item_id) 必须产出同源 ToolSlot；
// ToolID 仍取 call_id，保证 tool_result 配对不变。
func TestResponsesToolSlotItemID(t *testing.T) {
	added := func(itemID, callID, name string, idx int) StreamEvent {
		data := `{"type":"response.output_item.added","output_index":` + strconv.Itoa(idx) +
			`,"item":{"id":"` + itemID + `","type":"function_call","call_id":"` + callID + `","name":"` + name + `"}}`
		ev, ok, err := parseResponsesFrame("response.output_item.added", data)
		if err != nil || !ok {
			t.Fatalf("added(%s) ok=%v err=%v", itemID, ok, err)
		}
		return ev
	}
	delta := func(itemID string, idx int, text string) StreamEvent {
		data := `{"type":"response.function_call_arguments.delta","output_index":` + strconv.Itoa(idx) +
			`,"item_id":"` + itemID + `","delta":"` + text + `"}`
		ev, ok, err := parseResponsesFrame("response.function_call_arguments.delta", data)
		if err != nil || !ok {
			t.Fatalf("delta(%s) ok=%v err=%v", itemID, ok, err)
		}
		return ev
	}

	start0 := added("fc_0", "call_0", "Glob", 0)
	start1 := added("fc_1", "call_1", "Glob", 1)
	if start0.ToolSlot != "fc_0" || start1.ToolSlot != "fc_1" {
		t.Fatalf("start ToolSlot 应为 item.id，实际 %q / %q", start0.ToolSlot, start1.ToolSlot)
	}
	if start0.ToolID != "call_0" || start1.ToolID != "call_1" {
		t.Fatalf("ToolID 应为 call_id，实际 %q / %q", start0.ToolID, start1.ToolID)
	}
	// 交错参数：fc_1 先来半段，fc_0 先完成。
	deltas := []struct {
		ev       StreamEvent
		wantSlot string
	}{
		{delta("fc_1", 1, `{\"pattern\":\"*.t`), start1.ToolSlot},
		{delta("fc_0", 0, `{\"pattern\":\"*.go\"}`), start0.ToolSlot},
		{delta("fc_1", 1, `xt\"}`), start1.ToolSlot},
	}
	events := []StreamEvent{start0, start1}
	for _, d := range deltas {
		if d.ev.Type != SEToolInputJSON || d.ev.ToolSlot != d.wantSlot {
			t.Fatalf("delta 未与 start 同源 item.id: got %+v, want slot %q", d.ev, d.wantSlot)
		}
		events = append(events, d.ev)
	}
	a := NewAccumulator()
	for _, ev := range events {
		a.Add(ev)
	}
	u := a.Message().ToolUses()
	if len(u) != 2 || u[0].ID != "call_0" || string(u[0].Input) != `{"pattern":"*.go"}` ||
		u[1].ID != "call_1" || string(u[1].Input) != `{"pattern":"*.txt"}` {
		t.Fatalf("Responses 交错参数错配: %+v", u)
	}
}

// TOOL-SLOT-1：item.id / item_id 缺失时，start 与 delta 一致回退 output_index。
func TestResponsesToolSlotFallbackOutputIndex(t *testing.T) {
	added := func(callID, name string, idx int) StreamEvent {
		data := `{"type":"response.output_item.added","output_index":` + strconv.Itoa(idx) +
			`,"item":{"type":"function_call","call_id":"` + callID + `","name":"` + name + `"}}`
		ev, ok, err := parseResponsesFrame("response.output_item.added", data)
		if err != nil || !ok {
			t.Fatalf("added ok=%v err=%v", ok, err)
		}
		return ev
	}
	delta := func(idx int, text string) StreamEvent {
		data := `{"type":"response.function_call_arguments.delta","output_index":` + strconv.Itoa(idx) + `,"delta":"` + text + `"}`
		ev, ok, err := parseResponsesFrame("response.function_call_arguments.delta", data)
		if err != nil || !ok {
			t.Fatalf("delta ok=%v err=%v", ok, err)
		}
		return ev
	}
	events := []StreamEvent{
		added("call_a", "Glob", 0),
		added("call_b", "Glob", 1),
		delta(1, `{\"pattern\":\"*.t`),
		delta(0, `{\"pattern\":\"*.go\"}`),
		delta(1, `xt\"}`),
	}
	if events[0].ToolSlot != "0" || events[1].ToolSlot != "1" {
		t.Fatalf("start 回退槽应为 output_index，实际 %q / %q", events[0].ToolSlot, events[1].ToolSlot)
	}
	for _, ev := range events[2:] {
		if ev.ToolSlot != "0" && ev.ToolSlot != "1" {
			t.Fatalf("delta 回退槽应为 output_index，实际 %q", ev.ToolSlot)
		}
	}
	a := NewAccumulator()
	for _, ev := range events {
		a.Add(ev)
	}
	u := a.Message().ToolUses()
	if len(u) != 2 || u[0].ID != "call_a" || string(u[0].Input) != `{"pattern":"*.go"}` ||
		u[1].ID != "call_b" || string(u[1].Input) != `{"pattern":"*.txt"}` {
		t.Fatalf("Responses 回退槽交错参数错配: %+v", u)
	}
}

// TOOL-SLOT-1 对拍：Chat Completions 的 tool_calls[].index 与 Responses 的
// item.id / item_id（及 output_index 回退）装配出完全一致的并行 tool_use。
func TestResponsesToolSlotMatchesChatIndex(t *testing.T) {
	chatFrames := []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"Glob","arguments":"{\"pattern\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"Glob","arguments":"{\"pattern\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"*.txt\"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"*.go\"}"}}]}}]}`,
	}
	chatAcc := NewAccumulator()
	started := map[int]bool{}
	for _, frame := range chatFrames {
		evs, _, _, _ := parseOpenAIFrame(frame, started)
		for _, ev := range evs {
			chatAcc.Add(ev)
		}
	}

	respFrames := [][2]string{
		{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"Glob"}}`},
		{"response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_b","type":"function_call","call_id":"call_b","name":"Glob"}}`},
		{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_b","delta":"{\"pattern\":"}`},
		{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_a","delta":"{\"pattern\":"}`},
		{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_b","delta":"\"*.txt\"}"}`},
		{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_a","delta":"\"*.go\"}"}`},
	}
	respAcc := NewAccumulator()
	for _, f := range respFrames {
		ev, ok, err := parseResponsesFrame(f[0], f[1])
		if err != nil || !ok {
			t.Fatalf("parseResponsesFrame(%s) ok=%v err=%v", f[0], ok, err)
		}
		respAcc.Add(ev)
	}

	want, got := chatAcc.Message().ToolUses(), respAcc.Message().ToolUses()
	if len(want) != 2 || len(got) != 2 {
		t.Fatalf("tool_use 数量不符: chat=%d responses=%d", len(want), len(got))
	}
	for i := range want {
		if want[i].ID != got[i].ID || want[i].Name != got[i].Name || string(want[i].Input) != string(got[i].Input) {
			t.Fatalf("第 %d 个调用对拍失败: chat=%+v responses=%+v", i, want[i], got[i])
		}
	}
}

// 纯 GET/无工具流不得产生任何 ToolSlot 或 tool_use/tool_input 事件。
func TestResponsesNoToolStreamNoToolSlot(t *testing.T) {
	frames := [][2]string{
		{"response.created", `{"type":"response.created"}`},
		{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_0","type":"message","role":"assistant"}}`},
		{"response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_0","delta":"ok"}`},
		{"response.completed", `{"type":"response.completed","response":{"status":"completed"}}`},
	}
	a := NewAccumulator()
	for _, f := range frames {
		ev, ok, err := parseResponsesFrame(f[0], f[1])
		if err != nil {
			t.Fatalf("parseResponsesFrame(%s) err=%v", f[0], err)
		}
		if ok {
			if ev.Type == SEToolUseStart || ev.Type == SEToolInputJSON || ev.ToolSlot != "" {
				t.Fatalf("无工具流误判工具槽: %+v", ev)
			}
			a.Add(ev)
		}
	}
	msg := a.Message()
	if msg.Text() != "ok" || len(msg.ToolUses()) != 0 {
		t.Fatalf("无工具流装配错误: %+v", msg)
	}
}
