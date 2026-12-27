package agent

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/llmrec"
)

// W4D-7：429 配额判定的流式扫描上界从 64KiB 提到 1MiB；
// 扫描有界、响应体替换有界、IsQuotaExhaustedMessage 402 归一化语义不变。

// w4dLazyErrorBody 惰性生成大响应体，避免测试自己先 OOM，同时精确统计被读取字节数。
type w4dLazyErrorBody struct {
	padLeft int
	tail    string
	read    int
}

func (b *w4dLazyErrorBody) Read(p []byte) (int, error) {
	if b.padLeft > 0 {
		n := min(len(p), b.padLeft)
		for i := range p[:n] {
			p[i] = 'x'
		}
		b.padLeft -= n
		b.read += n
		return n, nil
	}
	if b.tail != "" {
		n := copy(p, b.tail)
		b.tail = b.tail[n:]
		b.read += n
		return n, nil
	}
	return 0, io.EOF
}

func (b *w4dLazyErrorBody) Close() error { return nil }

func w4dRoundTrip429(body io.ReadCloser) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Status:     "429 Too Many Requests",
		Body:       body,
		Header:     make(http.Header),
	}, nil
}

// TestW4DQuota429StreamScanBeyond64KiB 钉住：配额文案在 64KiB 之后、1MiB 之内时
// 仍应归一化为 402；替换给上层的响应体保持 64KiB 有界，不会把整份大正文常驻。
func TestW4DQuota429StreamScanBeyond64KiB(t *testing.T) {
	const pad = 128 << 10 // 128KiB > 旧 64KiB 上界
	marker := `{"error":{"code":"insufficient_quota"}}`
	body := &w4dLazyErrorBody{padLeft: pad, tail: marker}

	transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return w4dRoundTrip429(body)
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || resp.Status != "402 Payment Required" {
		t.Fatalf("status=%d %q, want 402", resp.StatusCode, resp.Status)
	}
	if body.read > 1<<20 {
		t.Fatalf("扫描超过 1MiB 上界: %d", body.read)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 64<<10 {
		t.Fatalf("替换后的响应体未保持 64KiB 有界: %d", len(got))
	}
	if !strings.HasPrefix(string(got), strings.Repeat("x", min(len(got), 64))) {
		t.Fatal("替换后的响应体头部内容被破坏")
	}
}

// TestW4DQuota429StreamScanCappedAtOneMiB 钉住：超出 1MiB 的正文必须停读，
// 既不 OOM，也不会把 1MiB 之后的配额文案误判为 402。
func TestW4DQuota429StreamScanCappedAtOneMiB(t *testing.T) {
	const big = 8 << 20
	body := &w4dLazyErrorBody{padLeft: big, tail: `insufficient_quota`}
	transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return w4dRoundTrip429(body)
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body.read > 1<<20 {
		t.Fatalf("底层响应体读取超过 1MiB 上界: %d", body.read)
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("超出扫描上界的正文不得归一化: status=%d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 64<<10 {
		t.Fatalf("替换后的响应体超过 64KiB: %d", len(got))
	}
}

// TestW4DQuota429StreamScanRespectsVetoAfterPositive 钉住流式扫描保持
// IsQuotaExhaustedMessage 的完整语义：后续出现的负向否决条件仍然生效。
func TestW4DQuota429StreamScanRespectsVetoAfterPositive(t *testing.T) {
	body := strings.Repeat("x", 100<<10) + `status 401: insufficient_quota`
	transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return w4dRoundTrip429(io.NopCloser(strings.NewReader(body)))
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("负向否决条件应阻止 402 归一化: status=%d", resp.StatusCode)
	}
}

// TestW4DQuota429StreamScanWithCapture 钉住带 llmrec Capture 时大 429 响应体
// 仍能被录制（受 llmrec 自身上界保护）且替换体可读。
func TestW4DQuota429StreamScanWithCapture(t *testing.T) {
	pad := 100 << 10
	body := strings.Repeat("x", pad) + `insufficient_quota`
	transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return w4dRoundTrip429(io.NopCloser(strings.NewReader(body)))
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, capt := llmrec.NewCapture(req.Context())
	resp, err := transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status=%d, want 402", resp.StatusCode)
	}
	if !strings.Contains(capt.RawResponse(), "insufficient_quota") {
		t.Fatal("429 大响应体的配额文案未进入审计录制")
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("替换后的响应体不可读: %v", err)
	}
}
