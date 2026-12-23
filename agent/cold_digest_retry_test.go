package agent

// COMPACT-1（0.18.102）：冷图压缩的有界重试与毒丸块出队。独立新文件，
// 不改既有测试。

import (
	"context"
	"errors"
	"iter"
	"testing"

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

func TestColdCompressRetriesEmptyBody(t *testing.T) {
	f := &fakeCompressProvider{replies: []fakeCompressReply{
		{text: ""}, {text: ""}, {text: "压缩结论"},
	}}
	c := &Compactor{prov: f, blockFails: map[string]int{}}
	body, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{1, 2}}, nil)
	if err != nil || body != "压缩结论" {
		t.Fatalf("空 body 应重试后成功: body=%q err=%v", body, err)
	}
	if f.calls != 3 {
		t.Fatalf("应调用 3 次，实际 %d", f.calls)
	}
}

func TestColdCompressRetriesProviderError(t *testing.T) {
	f := &fakeCompressProvider{replies: []fakeCompressReply{
		{err: errors.New("boom")}, {text: "ok"},
	}}
	c := &Compactor{prov: f, blockFails: map[string]int{}}
	body, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{1}}, nil)
	if err != nil || body != "ok" {
		t.Fatalf("provider 错误应重试后成功: body=%q err=%v", body, err)
	}
	if f.calls != 2 {
		t.Fatalf("应调用 2 次，实际 %d", f.calls)
	}
}

func TestColdCompressGivesUpAfterAttempts(t *testing.T) {
	f := &fakeCompressProvider{replies: []fakeCompressReply{{text: ""}}}
	c := &Compactor{prov: f, blockFails: map[string]int{}}
	if _, err := c.compress(context.Background(), &coldGraph{}, block{Members: []int64{1}}, nil); err == nil {
		t.Fatal("持续空 body 最终必须报错")
	}
	if f.calls != coldCompressMaxAttempts {
		t.Fatalf("应尝试 %d 次，实际 %d", coldCompressMaxAttempts, f.calls)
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
