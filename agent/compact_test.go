package agent

// H-07 并行压缩测试：轮次块切分、并行摘要合并的三样 verbatim 保留、失败块原文
// 摘要兜底（超时/不可解析同路）、退避重试、75% 默认触发线、chat lane 接线。

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
)

func cAssistant(s string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(s)}}
}

// cFakeProvider 按块号回罐头 JSON（block_id 从 prompt 里抠），可注入失败/延迟。
type cFakeProvider struct {
	failFirstN int // 前 N 次 Complete 返回错误（测退避重试）
	slow       time.Duration
	calls      int
}

func (f *cFakeProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	f.calls++
	if f.slow > 0 {
		// 尊重 ctx 取消（真 HTTP provider 超时即断连——假替身同语义）。
		select {
		case <-ctx.Done():
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		case <-time.After(f.slow):
		}
	}
	if f.failFirstN >= 0 && f.calls <= f.failFirstN {
		return llm.Message{}, "", llm.Usage{}, errors.New("gateway: status 500: boom")
	}
	prompt := messageText(req.Messages[len(req.Messages)-1])
	var id string
	for i := 1; i <= 8; i++ {
		if strings.Contains(prompt, fmt.Sprintf("B%d", i)) {
			id = fmt.Sprintf("B%d", i)
			break
		}
	}
	if id == "" {
		id = "B1"
	}
	// 约束/发现原文按块号回显（verbatim 断言的锚点）。
	cs := fmt.Sprintf(`{"block_id":%q,"active_findings":["发现-%s：SQL 注入已确认"],"tool_digests":["curl 输出：200 OK"],"user_constraints":["约束-%s：只测 example.com 域内"],"narrative":"块 %s 概述"}`, id, id, id, id)
	return cAssistant(cs), "stop", llm.Usage{}, nil
}

func (f *cFakeProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { yield(llm.StreamEvent{}, errors.New("not used")) }
}

func cTurn(userText string, replies ...string) []llm.Message {
	msgs := []llm.Message{llm.UserText(userText)}
	for _, r := range replies {
		msgs = append(msgs, cAssistant(r))
	}
	return msgs
}

func TestSplitIntoBlocksByTurns(t *testing.T) {
	var msgs []llm.Message
	for i := 0; i < 9; i++ { // 9 轮
		msgs = append(msgs, cTurn(fmt.Sprintf("u%d", i), fmt.Sprintf("a%d", i))...)
	}
	blocks := splitIntoBlocks(msgs)
	if len(blocks) != 3 { // 4+4+1
		t.Fatalf("9 轮按 4 轮/块应切 3 块，得到 %d", len(blocks))
	}
	total := 0
	for _, b := range blocks {
		total += len(b)
		if b[0].Role != llm.RoleUser {
			t.Fatalf("每块应以 user 消息开头（轮边界），得到 %v", b[0].Role)
		}
	}
	if total != len(msgs) {
		t.Fatalf("切块必须全覆盖不丢消息: %d != %d", total, len(msgs))
	}
	// 无 user 消息的残余（如系统注入）归第一块。
	lead := splitIntoBlocks([]llm.Message{cAssistant("sys"), llm.UserText("u")})
	if len(lead) != 1 || len(lead[0]) != 2 {
		t.Fatalf("残余消息应归第一块: %+v", lead)
	}
	if splitIntoBlocks(nil) != nil {
		t.Fatal("空历史应返回 nil")
	}
}

func TestParallelSummarizerVerbatimMerge(t *testing.T) {
	fake := &cFakeProvider{}
	var report CompactReport
	summarizer := ParallelSummarizer(fake, func(r CompactReport) { report = r })
	var msgs []llm.Message
	for i := 0; i < 5; i++ { // 5 轮 → 2 块
		msgs = append(msgs, cTurn(fmt.Sprintf("u%d", i), fmt.Sprintf("a%d", i))...)
	}
	merged, err := summarizer(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	// verbatim 断言：约束原文与发现原文逐字存在（两块各一条）。
	for _, anchor := range []string{"约束-B1：只测 example.com 域内", "约束-B2：只测 example.com 域内",
		"发现-B1：SQL 注入已确认", "发现-B2：SQL 注入已确认"} {
		if !strings.Contains(merged, anchor) {
			t.Fatalf("合并摘要缺 verbatim 锚点 %q:\n%s", anchor, merged)
		}
	}
	if !strings.Contains(merged, "## 用户约束（原文保留）") || !strings.Contains(merged, "## 活跃发现（原文保留）") {
		t.Fatalf("合并摘要应有 verbatim 分节:\n%s", merged)
	}
	if report.Blocks != 2 || report.KeptItems != 6 || report.FailedBlocks != 0 {
		t.Fatalf("报告应 2 块 6 条（每块约束+发现+摘要各 1）0 失败: %+v", report)
	}
	if report.AfterTokens >= report.BeforeTokens && report.BeforeTokens > 100 {
		t.Fatalf("压缩应降低估算占用: %+v", report)
	}
}

func TestSummarizeBlockTimeoutFallsBackToRawDigest(t *testing.T) {
	fake := &cFakeProvider{slow: 80 * time.Millisecond}
	msgs := cTurn("u", "a")
	if _, ok := summarizeBlock(context.Background(), fake, "B1", msgs, 20*time.Millisecond); ok {
		t.Fatal("超时块应失败")
	}
	d := blockDigest("B1", msgs)
	if !strings.Contains(d.Narrative, "[本块摘要失败，原文摘要保留]") || !strings.Contains(d.Narrative, "u") {
		t.Fatalf("失败块应落原文摘要: %+v", d)
	}
}

func TestSummarizeBlockRetriesThenSucceeds(t *testing.T) {
	fake := &cFakeProvider{failFirstN: 2} // 前 2 次失败（初试+1 退避），第 3 次成功
	cs, ok := summarizeBlock(context.Background(), fake, "B7", cTurn("u"), time.Second)
	if !ok {
		t.Fatal("退避重试后应成功")
	}
	if fake.calls != 3 {
		t.Fatalf("应恰好调用 3 次（初试+2 退避），得到 %d", fake.calls)
	}
	if cs.BlockID != "B7" || len(cs.UserConstraints) != 1 {
		t.Fatalf("解析产物不应缺分量: %+v", cs)
	}
}

type cUnparsableProvider struct{}

func (c *cUnparsableProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return cAssistant("我觉得这个块讲了一些事情（非 JSON）"), "stop", llm.Usage{}, nil
}
func (c *cUnparsableProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { yield(llm.StreamEvent{}, errors.New("not used")) }
}

func TestSummarizeBlockUnparseableOutputFails(t *testing.T) {
	if _, ok := summarizeBlock(context.Background(), &cUnparsableProvider{}, "B1", cTurn("u"), time.Second); ok {
		t.Fatal("不可解析输出应视同失败")
	}
}

type cHistoryCaptureProvider struct {
	seen []llm.Message
}

func (p *cHistoryCaptureProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.seen = req.Messages
	return cAssistant(`{"block_id":"B3","active_findings":[],"tool_digests":[],"user_constraints":[],"narrative":"ok"}`), "stop", llm.Usage{}, nil
}
func (p *cHistoryCaptureProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { yield(llm.StreamEvent{}, errors.New("not used")) }
}

func TestSummarizeBlockSendsHistoryToModel(t *testing.T) {
	p := &cHistoryCaptureProvider{}
	hist := cTurn("重要约束：仅测授权域", "已确认 SQL 注入")
	if _, ok := summarizeBlock(context.Background(), p, "B3", hist, time.Second); !ok {
		t.Fatal("摘要应成功")
	}
	if len(p.seen) != len(hist)+1 {
		t.Fatalf("请求应包含全部历史 + 指令，得到 %d 条", len(p.seen))
	}
	if !strings.Contains(messageText(p.seen[0]), "重要约束") || !strings.Contains(messageText(p.seen[1]), "SQL 注入") {
		t.Fatalf("历史原文未送入模型: %+v", p.seen)
	}
}

func TestCompactionConfigDefaultRatio75(t *testing.T) {
	cfg := compactionConfig(200000)
	if cfg.AutoCompactRatio != compactTriggerRatio {
		t.Fatalf("默认触发线应为 0.75，得到 %v", cfg.AutoCompactRatio)
	}
	t.Setenv("ARTEX_COMPACT_TRIGGER_RATIO", "0.6")
	if cfg := compactionConfig(200000); cfg.AutoCompactRatio != 0.6 {
		t.Fatalf("env 应可再提前触发线，得到 %v", cfg.AutoCompactRatio)
	}
}

type fakeCompactor struct{}

func (fakeCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message { return msgs }
func (fakeCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	return msgs, false
}
func (fakeCompactor) IsOverflow(_ error) bool { return false }

func TestEnableParallelCompactWiring(t *testing.T) {
	opts := &agentcore.Options{Compaction: compactionConfig(200000)}
	enableParallelCompact(opts, &cFakeProvider{}, nil)
	if opts.Compactor == nil {
		t.Fatal("noa 未占用时应挂上并行压缩 Compactor")
	}
	if opts.Compaction != nil {
		t.Fatal("Compactor/Compaction 并存会告警——应清空 Compaction（noa 同款）")
	}
	// noa 已占用 Compactor 时不动。
	opts2 := &agentcore.Options{Compaction: compactionConfig(200000), Compactor: fakeCompactor{}}
	enableParallelCompact(opts2, &cFakeProvider{}, nil)
	if _, ok := opts2.Compactor.(fakeCompactor); !ok {
		t.Fatal("noa 占用时不应覆盖其 Compactor")
	}
	if opts2.Compaction == nil {
		t.Fatal("未接线时不应动 Compaction")
	}
	// nil provider 安全。
	opts3 := &agentcore.Options{Compaction: compactionConfig(200000)}
	enableParallelCompact(opts3, nil, nil)
	if opts3.Compactor != nil || opts3.Compaction == nil {
		t.Fatal("nil provider 应保持原状")
	}
}
