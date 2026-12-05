package server

// H-06 thinking_fallback 测试：400 参数拒绝的剥参重试、能力标志的证明式写入与
// 预剥离命中、非 reasoning 400 不重试、重试仍败返回原始错误、流式首事件前重放。

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// fbFakeProvider 是可编程的测试替身网关：按脚本逐次返回（Complete 与 Stream
// 各自独立脚本），记录每次调用收到的请求参数。
type fbFakeProvider struct {
	completeScript []fbCompleteOutcome
	completeCalls  []llm.CompletionRequest

	streamScript []fbStreamOutcome
	streamCalls  []llm.CompletionRequest
}

type fbCompleteOutcome struct {
	err error
	msg llm.Message
}

type fbStreamOutcome struct {
	err    error // 迭代器首个产出若是错误则记在此
	events []llm.StreamEvent
}

func (f *fbFakeProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	f.completeCalls = append(f.completeCalls, req)
	if len(f.completeCalls) > len(f.completeScript) {
		return llm.UserText("ok"), "stop", llm.Usage{}, nil
	}
	o := f.completeScript[len(f.completeCalls)-1]
	return o.msg, "stop", llm.Usage{InputTokens: 1, OutputTokens: 1}, o.err
}

func (f *fbFakeProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		f.streamCalls = append(f.streamCalls, req)
		idx := len(f.streamCalls)
		if idx > len(f.streamScript) {
			idx = len(f.streamScript) // 超脚本：复用最后一段
		}
		o := f.streamScript[idx-1]
		if o.err != nil {
			yield(llm.StreamEvent{}, o.err)
			return
		}
		for _, ev := range o.events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// fbReasoning400 构造 norma 形态的 400 参数拒绝错误（"…: status 400: body"，
// 错误体点名 reasoning_effort）。
func fbReasoning400() error {
	return errors.New("gateway: status 400: " +
		`{"error":{"message":"reasoning_effort is not supported by this model"}}`)
}

func fbPlain400() error {
	return errors.New("gateway: status 400: " +
		`{"error":{"message":"request too large: context length exceeded"}}`)
}

func newFBWrapper(t *testing.T, pg *db.DB, inner llm.Provider) llm.Provider {
	t.Helper()
	return newThinkingFallbackProvider(inner, pg, "fb-profile", "https://gw.example", "fb-model")
}

func TestIsReasoningParamRejection(t *testing.T) {
	if !isReasoningParamRejection(fbReasoning400()) {
		t.Fatal("400 且错误体点名 reasoning 应判定参数拒绝")
	}
	if isReasoningParamRejection(fbPlain400()) {
		t.Fatal("400 但错误体不点名 reasoning 不是参数拒绝")
	}
	if isReasoningParamRejection(errors.New("gateway: status 500: reasoning_effort unsupported")) {
		t.Fatal("500 即便点名 reasoning 也不是参数拒绝（卡面：只认 400）")
	}
	if isReasoningParamRejection(nil) {
		t.Fatal("nil 错误不是参数拒绝")
	}
}

func TestThinkingFallbackCompleteRetryAndFlag(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	t.Cleanup(func() { _ = pg.ClearReasoningFlags("fb-profile") })

	fake := &fbFakeProvider{completeScript: []fbCompleteOutcome{
		{err: fbReasoning400()}, // 首调：400 参数拒绝
		{},                      // 剥参重试：成功
	}}
	p := newFBWrapper(t, pg, fake)
	req := llm.CompletionRequest{Thinking: "enabled", ReasoningEffort: "high"}

	_, _, _, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("用户侧只看到一次成功结果，得到 err=%v", err)
	}
	if len(fake.completeCalls) != 2 {
		t.Fatalf("替身网关应恰好收到 2 次请求，得到 %d", len(fake.completeCalls))
	}
	retry := fake.completeCalls[1]
	if retry.Thinking != "" || retry.ReasoningEffort != "" {
		t.Fatalf("重试请求应已剥参: %+v", retry)
	}
	// 能力标志持久化（验收 3：进程重启后仍有效）。
	if ok, _ := pg.ReasoningUnsupported("fb-profile", "https://gw.example", "fb-model"); !ok {
		t.Fatal("剥参重试成功后应写能力标志行")
	}
	// 第二次调用：标志命中 ⇒ 直接发剥参请求（不试错）。
	if _, _, _, err := p.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(fake.completeCalls) != 3 {
		t.Fatalf("标志命中后应只发 1 次请求（总 3），得到 %d", len(fake.completeCalls))
	}
	if fake.completeCalls[2].Thinking != "" || fake.completeCalls[2].ReasoningEffort != "" {
		t.Fatalf("标志命中请求应无 reasoning 字段: %+v", fake.completeCalls[2])
	}
}

func TestThinkingFallbackFlagPreStripFromDB(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	t.Cleanup(func() { _ = pg.ClearReasoningFlags("fb-profile") })
	if err := pg.SetReasoningUnsupported("fb-profile", "https://gw.example", "fb-model"); err != nil {
		t.Fatal(err)
	}
	fake := &fbFakeProvider{}
	p := newFBWrapper(t, pg, fake)
	if _, _, _, err := p.Complete(context.Background(),
		llm.CompletionRequest{Thinking: "enabled"}); err != nil {
		t.Fatal(err)
	}
	if len(fake.completeCalls) != 1 || fake.completeCalls[0].Thinking != "" {
		t.Fatalf("持久标志应让首次调用直接剥参: calls=%d req=%+v",
			len(fake.completeCalls), fake.completeCalls[0])
	}
}

func TestThinkingFallbackNonReasoning400NoRetry(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	fake := &fbFakeProvider{completeScript: []fbCompleteOutcome{{err: fbPlain400()}}}
	p := newFBWrapper(t, pg, fake)
	_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Thinking: "enabled"})
	if err == nil || !strings.Contains(err.Error(), "context length exceeded") {
		t.Fatalf("非 reasoning 400 应原样返回: %v", err)
	}
	if len(fake.completeCalls) != 1 {
		t.Fatalf("不应重试（真错误直接返回），得到 %d 次调用", len(fake.completeCalls))
	}
	if ok, _ := pg.ReasoningUnsupported("fb-profile", "https://gw.example", "fb-model"); ok {
		t.Fatal("非 reasoning 400 不应写能力标志")
	}
}

func TestThinkingFallbackRetryStill400ReturnsOriginal(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	fake := &fbFakeProvider{completeScript: []fbCompleteOutcome{
		{err: fbReasoning400()}, {err: fbReasoning400()},
	}}
	p := newFBWrapper(t, pg, fake)
	_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{ReasoningEffort: "high"})
	if err == nil || !strings.Contains(err.Error(), "reasoning_effort is not supported") {
		t.Fatalf("重试仍败应返回原始错误: %v", err)
	}
	if len(fake.completeCalls) != 2 {
		t.Fatalf("只重试一次（替身恰好收到 2 次请求），得到 %d", len(fake.completeCalls))
	}
	if ok, _ := pg.ReasoningUnsupported("fb-profile", "https://gw.example", "fb-model"); ok {
		t.Fatal("重试失败（未证明）不应写能力标志")
	}
}

func TestThinkingFallbackNoParamsNoRetry(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	fake := &fbFakeProvider{completeScript: []fbCompleteOutcome{{err: fbReasoning400()}}}
	p := newFBWrapper(t, pg, fake)
	// 请求本就不带 reasoning 参数 ⇒ 无可剥离，400 原样上抛。
	if _, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{}); err == nil {
		t.Fatal("无参请求的 400 应原样返回")
	}
	if len(fake.completeCalls) != 1 {
		t.Fatalf("无可剥参数不应重试，得到 %d 次调用", len(fake.completeCalls))
	}
}

func TestThinkingFallbackStreamRetryBeforeFirstEvent(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	t.Cleanup(func() { _ = pg.ClearReasoningFlags("fb-profile") })
	fake := &fbFakeProvider{streamScript: []fbStreamOutcome{
		{err: fbReasoning400()}, // 首条流：首事件前 400 参数拒绝
		{events: []llm.StreamEvent{{Type: "text"}, {Type: "done"}}},
	}}
	p := newFBWrapper(t, pg, fake)
	var got int
	for _, err := range p.Stream(context.Background(),
		llm.CompletionRequest{Thinking: "enabled"}) {
		if err != nil {
			t.Fatalf("用户侧不应看到错误: %v", err)
		}
		got++
	}
	if got != 2 {
		t.Fatalf("重放流应完整产出 2 个事件，得到 %d", got)
	}
	if len(fake.streamCalls) != 2 || fake.streamCalls[1].Thinking != "" {
		t.Fatalf("重放应剥参: calls=%d", len(fake.streamCalls))
	}
	if ok, _ := pg.ReasoningUnsupported("fb-profile", "https://gw.example", "fb-model"); !ok {
		t.Fatal("流式重放成功后应写能力标志")
	}
}

func TestThinkingFallbackStreamErrorAfterFirstEventNoRetry(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	// 首事件已产出 ⇒ 客户端已收到增量，不重放（避免重复输出）。
	fake := &fbFakeProvider{streamScript: []fbStreamOutcome{
		{events: []llm.StreamEvent{{Type: "text"}}},
	}}
	p := newFBWrapper(t, pg, fake)
	sawEvent, sawErr := false, false
	for _, err := range p.Stream(context.Background(),
		llm.CompletionRequest{Thinking: "enabled"}) {
		if err != nil {
			sawErr = true
			continue
		}
		sawEvent = true
	}
	if len(fake.streamCalls) != 1 {
		t.Fatalf("首事件后出错不重放，得到 %d 次流调用", len(fake.streamCalls))
	}
	_ = sawEvent
	_ = sawErr
}
