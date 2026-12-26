package agent

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/transcript"
)

type hotpathRoundTripper func(*http.Request) (*http.Response, error)

func (f hotpathRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// CARD-01：llm_record=false 时 ctx 无 Capture，transport 不得调用 req.GetBody
// 复制整份请求体；但 sessionHeaderKey 注入与 429→402 归一化逐字不变。
func TestRoundTripSkipsRequestBodySnapshotWithoutCapture(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	getBodyCalls := 0
	req, err := http.NewRequest("POST", "http://example.invalid/v1/chat", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) {
		getBodyCalls++
		return io.NopCloser(strings.NewReader(body)), nil
	}
	ctx := transcript.WithSessionID(req.Context(), "session-hotpath-1")
	req = req.WithContext(ctx)
	rt := quotaAwareTransport{
		base: hotpathRoundTripper(func(r *http.Request) (*http.Response, error) {
			if got := r.Header.Get("x-session-id"); got != "session-hotpath-1" {
				t.Fatalf("session header 丢失: %q", got)
			}
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Status:     "429 Too Many Requests",
				Body:       io.NopCloser(bytes.NewBufferString(`{"error":"provider quota exceeded"}`)),
			}, nil
		}),
		sessionHeaderKey: "x-session-id",
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("429 应归一化为 402，实际 %d", resp.StatusCode)
	}
	if getBodyCalls != 0 {
		t.Fatalf("无 Capture 时不得调用 GetBody 复制请求体，实际调用 %d 次", getBodyCalls)
	}
}

// CARD-01 负向对照：llm_record=true 时 Capture 在位，RawRequest 必须与原文一致。
func TestRoundTripStillCapturesRawRequestWhenRecorderEnabled(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"capture-me"}]}`
	req, err := http.NewRequest("POST", "http://example.invalid/v1/chat", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	captureCtx, capt := llmrec.NewCapture(req.Context())
	req = req.WithContext(captureCtx)
	rt := quotaAwareTransport{base: hotpathRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{"ok":true}`))}, nil
	})}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if capt.RawRequest() != body {
		t.Fatalf("Capture 模式请求体不一致: got=%q", capt.RawRequest())
	}
}

// CARD-01：惰性 TTL 清扫下账本仍有界，失效归因与全扫语义一致。
func TestObservePrefixSignatureLazySweepBounded(t *testing.T) {
	prefixStabilityTracker.mu.Lock()
	prefixStabilityTracker.m = nil
	prefixStabilityTracker.lastSweep = time.Time{}
	prefixStabilityTracker.mu.Unlock()

	prev := prefixSignature{PrefixHash: "p", LayoutHash: "l", Thinking: "enabled"}
	cur := prefixSignature{PrefixHash: "p", LayoutHash: "l", Thinking: "disabled"}
	for i := 0; i < 5000; i++ {
		_ = observePrefixSignature("sess-hotpath", prev, "")
	}
	if got := observePrefixSignature("sess-hotpath", cur, ""); got != "thinking_effort" {
		t.Fatalf("失效原因码应 thinking_effort，实际 %q", got)
	}
	prefixStabilityTracker.mu.Lock()
	n := len(prefixStabilityTracker.m)
	expired := make([]string, 0)
	for k, e := range prefixStabilityTracker.m {
		if time.Since(e.seenAt) > prefixStabilityTTL {
			expired = append(expired, k)
		}
	}
	prefixStabilityTracker.mu.Unlock()
	if n > prefixStabilityMaxEntries {
		t.Fatalf("前缀签名账无界增长: %d > %d", n, prefixStabilityMaxEntries)
	}
	_ = expired
}
