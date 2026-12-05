package agent

// H-12 agent 侧测试：SanitizeMessages（敏感工具结果段占位化、配对语义保持、
// 非敏感/孤立块不动）、SaveTranscriptSnapshot（transcript 主链+usage 水位）、
// snapshotCompactor（压缩发生才拍快照；存失败拒绝压缩——「无快照不压缩」）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// snapTestDB 开测试库（无配置跳过）。
func snapTestDB(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { pg.Close() })
	return pg
}

func userMsg(text string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock(text)}}
}

func toolPair(id, tool, output string) ([]llm.Message, []llm.Message) {
	use := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockToolUse, ID: id, Name: tool, Input: []byte(`{}`)},
	}}
	result := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		{Type: llm.BlockToolResult, ToolUseID: id, Content: []llm.ContentBlock{llm.TextBlock(output)}},
	}}
	return []llm.Message{use}, []llm.Message{result}
}

func TestSanitizeMessagesRedactsSensitiveToolOutput(t *testing.T) {
	use, result := toolPair("u1", "desktop_screenshot", "SCREEN 像素数据")
	msgs := append(append([]llm.Message{userMsg("截个图")}, use...), result...)
	clean := SanitizeMessages(msgs)
	if len(clean) != len(msgs) {
		t.Fatalf("消息数不变: %d", len(clean))
	}
	res := clean[2].Content[0]
	if res.Type != llm.BlockToolResult || res.ToolUseID != "u1" {
		t.Fatalf("占位块应保持 tool_result 配对形态: %+v", res)
	}
	if len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, `"redacted":true`) || !strings.Contains(res.Content[0].Text, "desktop_screenshot") {
		t.Fatalf("内容应为占位符（含 redacted+tool）: %+v", res.Content)
	}
	if strings.Contains(res.Content[0].Text, "SCREEN") {
		t.Fatal("原像素文本不应残留")
	}
	// 非敏感工具不受影响。
	use2, result2 := toolPair("u2", "Read", "hello world")
	msgs2 := append(append([]llm.Message{}, use2...), result2...)
	clean2 := SanitizeMessages(msgs2)
	if got := clean2[1].Content[0].Content[0].Text; got != "hello world" {
		t.Fatalf("非敏感内容应原样: %q", got)
	}
	// 孤立结果块（对不上 tool_use）保守不动。
	orphan := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		{Type: llm.BlockToolResult, ToolUseID: "ghost", Content: []llm.ContentBlock{llm.TextBlock("x")}},
	}}
	clean3 := SanitizeMessages([]llm.Message{orphan})
	if clean3[0].Content[0].Content[0].Text != "x" {
		t.Fatal("孤立块不应被动")
	}
}

func TestSaveTranscriptSnapshotAndPrune(t *testing.T) {
	pg := snapTestDB(t)
	dir := t.TempDir()
	tx := transcript.NewStore(dir)
	sessionID := "conv-snaptest-" + t.Name()
	// 写 transcript：user→assistant(tool_use desktop_clipboard_get)→tool_result→assistant。
	_ = tx.Append(tx.MainPath(sessionID),
		transcript.Record{SessionID: sessionID, Type: "message", Message: msgPtr(userMsg("拿剪贴板"))},
	)
	use, result := toolPair("t1", "desktop_clipboard_get", "SECRET-CLIPBOARD")
	_ = tx.Append(tx.MainPath(sessionID),
		transcript.Record{SessionID: sessionID, Type: "message", Message: msgPtr(use[0])},
		transcript.Record{SessionID: sessionID, Type: "message", Message: msgPtr(result[0]), Usage: &llm.Usage{InputTokens: 100, OutputTokens: 7}},
	)
	id, err := SaveTranscriptSnapshot(pg, tx, sessionID, "", "manual", "human", []string{"mcp__x__y"})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := pg.RestoreContextSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	if snap.SessionID != sessionID || snap.Kind != "manual" {
		t.Fatalf("快照字段不一致: %+v", snap)
	}
	if snap.UsageTokens != 107 {
		t.Fatalf("usage 水位应聚合 transcript Usage: %d", snap.UsageTokens)
	}
	var msgs []llm.Message
	if err := json.Unmarshal(snap.Messages, &msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("应 3 条消息: %d", len(msgs))
	}
	// 剪贴板结果已脱敏。
	found := false
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				for _, c := range b.Content {
					if strings.Contains(c.Text, "SECRET-CLIPBOARD") {
						t.Fatal("敏感原文不应入快照")
					}
					if strings.Contains(c.Text, "redacted") {
						found = true
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("应存在脱敏占位符")
	}
	// 空会话也能拍（Load 缺文件返回空）→ messages 为 []。
	id2, err := SaveTranscriptSnapshot(pg, tx, sessionID+"-none", "", "pre_promote", "system", nil)
	if err != nil {
		t.Fatalf("空会话快照应成功: %v", err)
	}
	snap2, _ := pg.RestoreContextSnapshot(id2)
	if string(snap2.Messages) != "[]" {
		t.Fatalf("空会话快照应为 []: %s", snap2.Messages)
	}
}

func msgPtr(m llm.Message) *llm.Message { return &m }

// fakeCompactor 受控替身：按预设压缩比返回裁剪结果。
type snapFakeCompactor struct {
	trimTo int // Pre 返回前 trimTo 条（0=原样返回）
	react  bool
}

func (f *snapFakeCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message {
	if f.trimTo > 0 && len(msgs) > f.trimTo {
		return msgs[:f.trimTo]
	}
	return msgs
}

func (f *snapFakeCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	if f.react {
		return msgs[:1], true
	}
	return msgs, false
}

func (f *snapFakeCompactor) IsOverflow(error) bool { return false }

var _ harness.Compactor = (*snapFakeCompactor)(nil)

func TestSnapshotCompactorSavesOnlyOnCompaction(t *testing.T) {
	msgs := []llm.Message{userMsg("a"), userMsg("b"), userMsg("c")}
	var saved [][]llm.Message
	w := &snapshotCompactor{inner: &snapFakeCompactor{trimTo: 1}, save: func(m []llm.Message) error {
		saved = append(saved, m)
		return nil
	}}
	out := w.Pre(context.Background(), msgs, 0)
	if len(out) != 1 {
		t.Fatalf("应返回压缩结果: %d", len(out))
	}
	if len(saved) != 1 || len(saved[0]) != 3 {
		t.Fatalf("压缩发生时应存原始 3 条: %d", len(saved))
	}
	// 未发生压缩（返回条数不变）→ 不拍快照。
	w2 := &snapshotCompactor{inner: &snapFakeCompactor{trimTo: 0}, save: func(m []llm.Message) error {
		saved = append(saved, m)
		return nil
	}}
	_ = w2.Pre(context.Background(), msgs, 0)
	if len(saved) != 1 {
		t.Fatalf("未压缩不应拍快照: %d", len(saved))
	}
}

func TestSnapshotCompactorRefusesCompactionOnSaveFailure(t *testing.T) {
	msgs := []llm.Message{userMsg("a"), userMsg("b"), userMsg("c")}
	w := &snapshotCompactor{inner: &snapFakeCompactor{trimTo: 1}, save: func([]llm.Message) error {
		return context.DeadlineExceeded // 模拟快照存失败
	}}
	out := w.Pre(context.Background(), msgs, 0)
	if len(out) != 3 {
		t.Fatalf("存失败应拒绝压缩（返回原 msgs）: %d", len(out))
	}
	// Reactive 同语义。
	w2 := &snapshotCompactor{inner: &snapFakeCompactor{react: true}, save: func([]llm.Message) error {
		return context.DeadlineExceeded
	}}
	out2, ok := w2.Reactive(context.Background(), msgs)
	if ok || len(out2) != 3 {
		t.Fatalf("Reactive 存失败应拒绝压缩: ok=%v len=%d", ok, len(out2))
	}
	// Reactive 成功路径：先拍后压缩。
	var saved int
	w3 := &snapshotCompactor{inner: &snapFakeCompactor{react: true}, save: func([]llm.Message) error {
		saved++
		return nil
	}}
	_, ok3 := w3.Reactive(context.Background(), msgs)
	if !ok3 || saved != 1 {
		t.Fatalf("Reactive 压缩发生应先拍快照: ok=%v saved=%d", ok3, saved)
	}
}

// SaveMessagesSnapshot（pre_compact 用）：写后 auto 才 Prune。
func TestSaveMessagesSnapshotAutoPrunes(t *testing.T) {
	pg := snapTestDB(t)
	const sid = "conv-autoprune"
	for i := 0; i < 22; i++ {
		if _, err := SaveMessagesSnapshot(pg, sid, "", "auto", "system",
			[]llm.Message{userMsg("x")}, nil); err != nil {
			t.Fatal(err)
		}
	}
	items, _ := pg.ListContextSnapshots(sid, 100)
	if len(items) != 20 {
		t.Fatalf("auto 应被裁到 20: %d", len(items))
	}
}
