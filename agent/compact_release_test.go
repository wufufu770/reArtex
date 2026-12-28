package agent

// arch/1.5 任务 1.5：压缩净释放门槛红/绿双向断言 + 统一估算口径 + 保真仅告警。

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// pin15Compactor 是受控 inner Compactor 替身：按配置返回「压缩后」消息数组。
type pin15Compactor struct {
	out      []llm.Message
	reactive bool
}

func (c *pin15Compactor) Pre(context.Context, []llm.Message, int) []llm.Message { return c.out }
func (c *pin15Compactor) Reactive(context.Context, []llm.Message) ([]llm.Message, bool) {
	return c.out, c.reactive
}
func (c *pin15Compactor) IsOverflow(error) bool { return false }

func pin15History() []llm.Message {
	var msgs []llm.Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs, llm.UserText("第"+string(rune('0'+i))+"轮用户：核查资产"))
		msgs = append(msgs, cAssistant("第"+string(rune('0'+i))+"轮大输出："+strings.Repeat("X", 12000)))
	}
	return msgs
}

func pin15Compacted(summary string) []llm.Message {
	return []llm.Message{
		llm.BoundaryMessage(llm.BoundaryMeta{Trigger: "auto"}),
		llm.UserText("【压缩摘要】" + summary),
	}
}

func TestCompactUnifiedEstimationInReport(t *testing.T) {
	fake := &cFakeProvider{}
	var report CompactReport
	summarizer := ParallelSummarizer(fake, func(r CompactReport) { report = r })
	msgs := append(cTurn("用户约束：仅测 example.com", "已确认 SQL 注入"), cTurn("下一步", "继续")...)
	ctx := WithPinnedReader(context.Background(), &pin15Reader{})
	merged, err := summarizer(ctx, msgs)
	if err != nil {
		t.Fatal(err)
	}
	// before / after 必须同口径：同一个估算函数作用在「消息数组 + 同一钉死约束」上。
	pinMsg := llm.UserText(RebuildPinnedConstraints(&pin15Reader{}).Render())
	wantBefore := compactEstimateTokens(append([]llm.Message{pinMsg}, msgs...))
	wantAfter := compactEstimateTokens([]llm.Message{pinMsg, llm.UserText(merged)})
	if report.BeforeTokens != wantBefore || report.AfterTokens != wantAfter {
		t.Fatalf("before/after 估算口径不统一: got %d→%d want %d→%d",
			report.BeforeTokens, report.AfterTokens, wantBefore, wantAfter)
	}
}

func TestCompactReleaseGateRejectsBelowThresholdAndFallsBack(t *testing.T) {
	store := &pin15BlobStore{}
	prev := blobSpillStore
	blobSpillStore = store
	defer func() { blobSpillStore = prev }()

	msgs := pin15History()
	beforeTok := compactEstimateTokens([]llm.Message{llm.UserText(RebuildPinnedConstraints(&pin15Reader{}).Render())})
	for _, m := range msgs {
		beforeTok += compactEstimateTokens([]llm.Message{m})
	}
	// 摘要几乎不省 token（netSaved<=0 或 <25%）⇒ 必须拒绝。
	inner := &pin15Compactor{out: pin15Compacted(strings.Repeat("S", beforeTok*3))}
	var report CompactReport
	guard := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report = r }}
	ctx := WithRunInfo(WithPinnedReader(context.Background(), &pin15Reader{}), RunInfo{TaskID: 123})
	out := guard.Pre(ctx, msgs, 0)

	if !report.Rejected || !report.Invalid {
		t.Fatalf("未达净释放门槛必须标记本轮压缩无效: %+v", report)
	}
	if report.Fallback != "deterministic_trim" {
		t.Fatalf("拒绝替换后必须回退确定性裁剪: %+v", report)
	}
	if len(out) == len(inner.out) && llm.LastBoundaryIndex(out) == llm.LastBoundaryIndex(inner.out) {
		t.Fatal("拒绝替换：上下文不得被 LLM 摘要替换")
	}
	// 确定性回退保留最近 K 轮原文 + 更早大输出转 blob_ref。
	joined := ""
	for _, m := range out[llm.LastBoundaryIndex(out)+1:] {
		joined += messageText(m)
	}
	if !strings.Contains(joined, "本轮压缩无效") {
		t.Fatalf("拒绝替换必须显式标记本轮压缩无效: %q", joined[:min(len(joined), 300)])
	}
	for _, turn := range []string{"第6轮大输出", "第7轮大输出", "第6轮用户：核查资产", "第7轮用户：核查资产"} {
		if !strings.Contains(joined, turn) {
			t.Fatalf("回退必须保留最近 K 轮原文 %q", turn)
		}
	}
	if strings.Contains(joined, "第0轮大输出："+strings.Repeat("X", 1000)) {
		t.Fatal("回退上下文不得保留更早轮次的大输出全文")
	}
	if len(store.puts) < 6 {
		t.Fatalf("更早的大输出必须全部转 blob_ref 落统一 BlobStore，实际落盘 %d 份（want >=6）", len(store.puts))
	}
	if !strings.Contains(joined, "blob_ref") {
		t.Fatalf("回退摘要必须携带 blob_ref 指针: %q", joined[:min(len(joined), 500)])
	}
	// 同一输入再次回退结果与报告确定一致。
	var report2 CompactReport
	guard2 := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report2 = r }}
	out2 := guard2.Pre(ctx, msgs, 0)
	if len(out2) != len(out) || report2.BeforeTokens != report.BeforeTokens || report2.AfterTokens != report.AfterTokens {
		t.Fatal("确定性回退必须可复现")
	}
}

func TestCompactReleaseGateAcceptsWhenRatioMet(t *testing.T) {
	msgs := pin15History()
	inner := &pin15Compactor{out: pin15Compacted("已确认 SQL 注入，剩余目标从探索图回读")}
	var report CompactReport
	guard := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report = r }}
	ctx := WithPinnedReader(context.Background(), &pin15Reader{})
	out := guard.Pre(ctx, msgs, 0)
	if report.Rejected || report.Invalid {
		t.Fatalf("释放比例 ≥25%% 必须接受替换: %+v", report)
	}
	if report.NetSaved <= 0 || report.ReleaseRatio < compactMinReleaseRatio {
		t.Fatalf("报告净释放指标不达标: %+v", report)
	}
	if len(out) != len(inner.out) || llm.LastBoundaryIndex(out) != llm.LastBoundaryIndex(inner.out) {
		t.Fatal("达标时必须使用 inner 的压缩替换结果")
	}
}

func TestCompactReleaseGateAcceptsAbsolute2000WhenRatioBelow25(t *testing.T) {
	msgs := pin15History()
	beforeTok := compactEstimateTokens(msgs)
	// 目标：ratio < 25% 但 netSaved >= 2000（before ≈ 32000，after ≈ before-2500）。
	targetAfter := beforeTok - 2500
	inner := &pin15Compactor{out: pin15Compacted(strings.Repeat("S", max(0, targetAfter*3-20)))}
	var report CompactReport
	guard := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report = r }}
	ctx := WithPinnedReader(context.Background(), &pin15Reader{})
	_ = guard.Pre(ctx, msgs, 0)
	if report.ReleaseRatio >= compactMinReleaseRatio || report.NetSaved < compactMinReleaseTokens {
		t.Fatalf("夹具必须落在「比例<25%% 但净省≥2000」分支: %+v", report)
	}
	if report.Rejected || report.Invalid {
		t.Fatalf("净省 ≥2000 tokens 必须放行替换: %+v", report)
	}
}

func TestCompactReleaseGateRejectsNetSavedLEZero(t *testing.T) {
	msgs := pin15History()
	// 摘要比原文还长 ⇒ netSaved <= 0，必须拒绝。
	inner := &pin15Compactor{out: pin15Compacted(strings.Repeat("S", compactEstimateTokens(msgs)*4))}
	var report CompactReport
	guard := &compactReleaseGuard{inner: inner, meter: func(r CompactReport) { report = r }}
	_ = guard.Pre(WithPinnedReader(context.Background(), &pin15Reader{}), msgs, 0)
	if !report.Rejected || report.NetSaved > 0 {
		t.Fatalf("netSaved<=0 必须拒绝替换: %+v", report)
	}
}

// TestCompactFidelityWarnOnlyNeverBlocks 钉死决策②：保真校验只告警+记录误报，不拦截压缩。
func TestCompactFidelityWarnOnlyNeverBlocks(t *testing.T) {
	snap := &db.ContextSnapshot{
		Kind:     "pre_compact",
		Messages: []byte(`[{"role":"user","content":[{"type":"text","text":"约束-A：只测 example.com 域内"}]}]`),
	}
	msgs := pin15History()
	inner := &pin15Compactor{out: pin15Compacted("摘要把约束改写了")}
	var report CompactReport
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)
	guard := &compactReleaseGuard{
		inner:        inner,
		meter:        func(r CompactReport) { report = r },
		loadSnapshot: func() (*db.ContextSnapshot, error) { return snap, nil },
	}
	ctx := WithPinnedReader(context.Background(), &pin15Reader{})
	out := guard.Pre(ctx, msgs, 0)
	if len(out) != len(inner.out) {
		t.Fatal("保真告警不得拦截已达净释放门槛的压缩")
	}
	if len(report.FidelityWarnings) == 0 || !strings.Contains(strings.Join(report.FidelityWarnings, "\n"), "约束-A") {
		t.Fatalf("保真误报/字面量丢失必须记录到报告: %+v", report)
	}
	if !strings.Contains(buf.String(), "WARN") {
		t.Fatalf("保真校验必须仅告警: %s", buf.String())
	}
}

func TestCompactReportJSONFields(t *testing.T) {
	// 报告字段供 G-08 观测与「本轮压缩无效」标记外泄。
	r := CompactReport{BeforeTokens: 100, AfterTokens: 40, Rejected: true, Invalid: true, Fallback: "deterministic_trim"}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"rejected", "invalid", "fallback", "net_saved"} {
		if !strings.Contains(string(raw), k) {
			t.Fatalf("CompactReport 缺可外泄字段 %q: %s", k, raw)
		}
	}
}
