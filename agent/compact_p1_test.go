package agent

// P1-11：压缩确定性回退对 tool_use.Input 按字节硬截断会产生非法 JSON 与切碎的 UTF-8，
// 破坏 Anthropic/OpenAI 历史序列化与工具调用配对。本文件先钉断言，再修实现。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"
)

func p1ToolUseInput(big bool) json.RawMessage {
	payload := map[string]any{
		"command": "grep -R",
		"说明":      strings.Repeat("中文说明", 200), // 多字节 UTF-8，字节 400 处必切碎汉字
		"nested": map[string]any{
			"items": []any{"第一段", strings.Repeat("嵌套值", 100)},
		},
		"target": "example.com",
	}
	if big {
		payload["大附件"] = strings.Repeat("长文本中文", 3000) // >= 8192 bytes，须 blob_ref 卸载
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return raw
}

func p1HistoryWithToolUses() []llm.Message {
	var msgs []llm.Message
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("call-%d", i)
		msgs = append(msgs, llm.UserText(fmt.Sprintf("第%d轮用户：核查资产", i)))
		msgs = append(msgs, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.TextBlock(fmt.Sprintf("第%d轮大输出：", i) + strings.Repeat("X", 12000)),
				{
					Type:             llm.BlockToolUse,
					ID:               id,
					Name:             "Bash",
					Input:            p1ToolUseInput(i == 2),
					ThoughtSignature: "sig-" + id,
				},
			},
		})
		msgs = append(msgs, llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultText(id, fmt.Sprintf("第%d轮工具结果：", i)+strings.Repeat("Y", 9000), false),
			},
		})
	}
	return msgs
}

func p1CollectToolBlocks(msgs []llm.Message) (uses map[string]llm.ContentBlock, results []string) {
	uses = make(map[string]llm.ContentBlock)
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				uses[b.ID] = b
			case llm.BlockToolResult:
				results = append(results, b.ToolUseID)
			}
		}
	}
	return uses, results
}

func p1AssertToolUseShape(t *testing.T, msgs []llm.Message) {
	t.Helper()
	// 整个消息数组连同 json.RawMessage 必须能被标准库序列化（Anthropic/OpenAI 出站前置条件）。
	if _, err := json.Marshal(msgs); err != nil {
		t.Fatalf("回退后的消息历史不可 JSON 序列化: %v", err)
	}
	uses, results := p1CollectToolBlocks(msgs)
	for id, b := range uses {
		if !json.Valid(b.Input) {
			t.Fatalf("tool_use %s 的 Input 非法 JSON: %.120q", id, b.Input)
		}
		if !utf8.Valid(b.Input) {
			t.Fatalf("tool_use %s 的 Input 含非法 UTF-8 字节: %x", id, b.Input)
		}
		var obj map[string]any
		if err := json.Unmarshal(b.Input, &obj); err != nil || obj == nil {
			t.Fatalf("tool_use %s 的 Input 不是合法 JSON 对象: err=%v raw=%.120q", id, err, b.Input)
		}
	}
	for _, id := range results {
		if _, ok := uses[id]; !ok {
			t.Fatalf("tool_result 指向的 tool_use %s 在回退后丢失，破坏配对", id)
		}
	}
}

func TestCompactP1_11_FallbackToolUseInputStaysValidJSONAndUTF8(t *testing.T) {
	store := &pin15BlobStore{}
	prev := blobSpillStore
	blobSpillStore = store
	defer func() { blobSpillStore = prev }()

	msgs := p1HistoryWithToolUses()
	wantUses, wantResults := p1CollectToolBlocks(msgs)
	if len(wantResults) != len(wantUses) {
		t.Fatalf("夹具必须 tool_use/tool_result 一一配对: %d vs %d", len(wantUses), len(wantResults))
	}
	beforeTok := 0
	for _, m := range msgs {
		beforeTok += compactEstimateTokens([]llm.Message{m})
	}

	// 摘要几乎不省 token ⇒ 拒绝替换并走确定性回退。
	inner := &pin15Compactor{out: pin15Compacted(strings.Repeat("S", beforeTok*3))}
	var report CompactReport
	guard := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report = r }}
	ctx := WithRunInfo(WithPinnedReader(context.Background(), &pin15Reader{}), RunInfo{TaskID: 42})
	out := guard.Pre(ctx, msgs, 0)

	if !report.Rejected || !report.Invalid || report.Fallback != "deterministic_trim" {
		t.Fatalf("未达净释放门槛必须拒绝并确定性回退: %+v", report)
	}
	// 1.5 净释放门槛语义：显式「本轮压缩无效」+ 最近 K 轮原文保留。
	tail := ""
	for _, m := range out[llm.LastBoundaryIndex(out)+1:] {
		tail += messageText(m)
	}
	if !strings.Contains(tail, "本轮压缩无效") {
		t.Fatalf("回退须标记本轮压缩无效: %.200q", tail)
	}
	for _, anchor := range []string{"第7轮用户：核查资产", "第7轮大输出："} {
		if !strings.Contains(tail, anchor) {
			t.Fatalf("回退须保留最近 K 轮原文 %q", anchor)
		}
	}
	if strings.Contains(tail, "第0轮大输出："+strings.Repeat("X", 1000)) {
		t.Fatal("回退上下文不得保留更早轮次的大输出全文")
	}
	// tool_use 合法结构、UTF-8、id/name/signature 与 tool_result 配对不丢。
	p1AssertToolUseShape(t, out)
	gotUses, _ := p1CollectToolBlocks(out)
	for id, want := range wantUses {
		got, ok := gotUses[id]
		if !ok {
			t.Fatalf("回退丢弃了 tool_use %s", id)
		}
		if got.Name != want.Name || got.ThoughtSignature != want.ThoughtSignature {
			t.Fatalf("tool_use %s 的 name/signature 变化: got (%q,%q) want (%q,%q)",
				id, got.Name, got.ThoughtSignature, want.Name, want.ThoughtSignature)
		}
	}
	// 大输入经 1.1/1.2 blob_ref 卸载，且输出含可读摘要文本块。
	bigOriginal := string(p1ToolUseInput(true))
	offloaded := false
	for _, put := range store.puts {
		if put == bigOriginal {
			offloaded = true
			break
		}
	}
	if !offloaded {
		t.Fatalf("超大的 tool_use.Input 原文必须经统一 BlobStore 卸载（%d 次 Put）", len(store.puts))
	}
	joined := ""
	for _, m := range out {
		joined += messageText(m)
	}
	if !strings.Contains(joined, "blob_ref") || !strings.Contains(joined, "确定性裁剪") {
		t.Fatalf("回退须写可读裁剪摘要与 blob_ref 指针: %.400q", joined)
	}
	// 确定性可复现。
	var report2 CompactReport
	guard2 := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report2 = r }}
	out2 := guard2.Pre(ctx, msgs, 0)
	b1, _ := json.Marshal(out)
	b2, _ := json.Marshal(out2)
	if string(b1) != string(b2) || report2.AfterTokens != report.AfterTokens {
		t.Fatal("确定性回退必须可复现")
	}
}

func TestCompactP1_11_TrimBlockToolUseCases(t *testing.T) {
	store := &pin15BlobStore{}
	prev := blobSpillStore
	blobSpillStore = store
	defer func() { blobSpillStore = prev }()

	cases := []struct {
		name  string
		input json.RawMessage
	}{
		{"长中文嵌套对象", p1ToolUseInput(false)},
		{"超大中文对象", p1ToolUseInput(true)},
		{"非法 JSON 原文", json.RawMessage(`{"command":"` + strings.Repeat("中文", 300) + `"`)},
		{"非对象 JSON 原文", json.RawMessage(`"` + strings.Repeat("中文", 300) + `"`)},
		{"顶层短输入", json.RawMessage(`{"command":"ls"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := llm.ContentBlock{
				Type:             llm.BlockToolUse,
				ID:               "call-p1",
				Name:             "Bash",
				Input:            append(json.RawMessage(nil), tc.input...),
				ThoughtSignature: "sig-p1",
			}
			out := compactTrimBlock(42, b)
			if out.Type != llm.BlockToolUse || out.ID != b.ID ||
				out.Name != b.Name || out.ThoughtSignature != b.ThoughtSignature {
				t.Fatalf("tool_use 块身份字段必须原样保留: %+v", out)
			}
			p1AssertToolUseShape(t, []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{out}}})
			if len(tc.input) <= compactFallbackPreviewRunes && string(out.Input) != string(tc.input) {
				t.Fatalf("短输入不应改动: got %s want %s", out.Input, tc.input)
			}
		})
	}
}
