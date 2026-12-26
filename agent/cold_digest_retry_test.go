package agent

// COMPACT-1（0.18.102）：冷图压缩的有界重试与毒丸块出队。独立新文件，
// 不改既有测试。

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

type fakeCompressReply struct {
	text string
	err  error
}

// fakeCompressProvider 按顺序回放预设回复；超出后重复最后一条。
type fakeCompressProvider struct {
	replies []fakeCompressReply
	calls   int
}

func (f *fakeCompressProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {}
}

func (f *fakeCompressProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	r := f.replies[min(f.calls, len(f.replies)-1)]
	f.calls++
	if r.err != nil {
		return llm.Message{}, "", llm.Usage{}, r.err
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(r.text)}}, "", llm.Usage{}, nil
}

func resetColdEndpointFailsForTest() {
	coldEndpointMu.Lock()
	coldEndpointFails = map[string]coldEndpointFailState{}
	coldEndpointMu.Unlock()
}

func TestColdCompressFailFastAfterEmptyBody(t *testing.T) {
	resetColdEndpointFailsForTest()
	t.Cleanup(resetColdEndpointFailsForTest)
	f := &fakeCompressProvider{replies: []fakeCompressReply{
		{text: ""}, {text: "压缩结论"},
	}}
	c := &Compactor{prov: f, model: "hotpath-empty", blockFails: map[string]int{}}
	// 第一次失败即自学习降级（0 额外重试），后续块 fail-fast 让 foldBlock 落确定性兜底。
	if _, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{1, 2}}, nil); err == nil {
		t.Fatal("空 body 必须报错")
	}
	if _, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{3}}, nil); err == nil {
		t.Fatal("已证伪端点必须 fail-fast")
	}
	if f.calls != 1 {
		t.Fatalf("已证伪端点最多只应调用 1 次 LLM，实际 %d", f.calls)
	}
}

func TestColdCompressProviderErrorFailFastAndSuccessClears(t *testing.T) {
	resetColdEndpointFailsForTest()
	t.Cleanup(resetColdEndpointFailsForTest)
	f := &fakeCompressProvider{replies: []fakeCompressReply{
		{err: errors.New("boom")}, {text: "ok"},
	}}
	c := &Compactor{prov: f, model: "hotpath-error", blockFails: map[string]int{}}
	if _, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{1}}, nil); err == nil {
		t.Fatal("provider 错误必须报错")
	}
	if _, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{2}}, nil); err == nil {
		t.Fatal("已证伪端点必须 fail-fast")
	}
	if f.calls != 1 {
		t.Fatalf("失败端点不得重试，实际调用 %d 次", f.calls)
	}
	coldEndpointClearFailure(coldEndpointKey(c.model, c.prov))
	body, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{3}}, nil)
	if err != nil || body != "ok" {
		t.Fatalf("成功应清零失败计数并返回正文: body=%q err=%v", body, err)
	}
	if f.calls != 2 {
		t.Fatalf("清零后应再次调用 1 次，实际 %d", f.calls)
	}
}

func TestColdCompressHonorsCanceledContext(t *testing.T) {
	f := &fakeCompressProvider{replies: []fakeCompressReply{{text: ""}}}
	c := &Compactor{prov: f, blockFails: map[string]int{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.compress(ctx, &coldGraph{}, block{Members: []int64{1}}, nil); err == nil {
		t.Fatal("ctx 已取消时应返回错误而不是继续重试")
	}
}

func TestBlockFailurePoisonDequeue(t *testing.T) {
	c := &Compactor{blockFails: map[string]int{}}
	b := block{Members: []int64{3, 1, 2}}
	if c.blockPoisoned(b) {
		t.Fatal("新块不应被跳过")
	}
	c.markBlockFailure(b)
	c.markBlockFailure(b)
	// 成员顺序不同但集合相同 ⇒ 同一块。
	if !c.blockPoisoned(block{Members: []int64{1, 2, 3}}) {
		t.Fatal("达到失败上限后应跳过（成员顺序无关）")
	}
	c.clearBlockFailure(b)
	if c.blockPoisoned(b) {
		t.Fatal("成功后应清零")
	}
}

func TestMarkBlockFailureNilMapSafe(t *testing.T) {
	c := &Compactor{}
	if got := c.markBlockFailure(block{Members: []int64{7}}); got != 1 {
		t.Fatalf("nil map 也应安全计数，实际 %d", got)
	}
}

// CARD-02 恢复性：冷却期满后允许一次恢复探测，成功即清零，不永久标死端点。
func TestColdCompressCooldownAllowsRecoveryProbe(t *testing.T) {
	resetColdEndpointFailsForTest()
	t.Cleanup(resetColdEndpointFailsForTest)
	f := &fakeCompressProvider{replies: []fakeCompressReply{{text: "recovered"}}}
	c := &Compactor{prov: f, model: "recovery", blockFails: map[string]int{}}
	key := coldEndpointKey(c.model, c.prov)
	coldEndpointMu.Lock()
	coldEndpointFails[key] = coldEndpointFailState{count: 1, at: time.Now().Add(-coldEndpointCooldown - time.Second)}
	coldEndpointMu.Unlock()
	body, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{1}}, nil)
	if err != nil || body != "recovered" {
		t.Fatalf("冷却后应允许恢复探测: body=%q err=%v", body, err)
	}
	if f.calls != 1 || coldEndpointDegraded(key, time.Now()) {
		t.Fatalf("成功应清零失败计数并仅调用 1 次，实际 calls=%d", f.calls)
	}
}
