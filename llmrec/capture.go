package llmrec

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

type captureContextKey struct{}

const (
	// 录制总字节上限：流式响应可能极长，镜像超过预算后只透传、不再缓存，
	// 保证单条 llm_records 不会无限膨胀。
	maxCaptureResponseBytes = 2 << 20 // 2 MiB（所有 attempt 合计）
	maxCaptureRequestBytes  = 2 << 20 // 2 MiB（请求体快照）
	captureTruncatedMarker  = "\n[llmrec: 响应录制超出字节上限，已截断]\n"
)

// Capture collects the untouched wire bodies of one logical LLM call. The
// Recorder creates it and puts it on the context; the HTTP transport that norma
// dials through (agent.quotaAwareTransport) finds it there and fills it in.
//
// This exists because everything the Recorder itself sees is already normalized:
// llm.CompletionRequest is re-serialized rather than the body buildBody() sent,
// and the response arrives as decoded StreamEvents, not the SSE frames. For
// debugging a live provider, the bytes on the wire are the only ground truth.
//
// norma's doStream retries the request-establishment phase, so one Stream can
// issue several HTTP attempts. Each attempt is kept: the discarded ones (see
// norma/llm/retry.go, which closes non-final bodies unread) are exactly what
// makes rate-limit and gateway failures diagnosable.
//
// The transport writes from norma's stream-reading goroutine while the Recorder
// snapshots at stream end, so all state is mutex-guarded.
type Capture struct {
	mu        sync.Mutex
	request   string
	attempts  []*attempt
	respBytes int  // 已镜像的响应字节总数（所有 attempt 合计）
	truncated bool // 响应体是否因超过总字节上限被截断
}

type attempt struct {
	status  int
	body    []byte
	pending []byte // 跨 Read 的未闭合 UTF-8 尾字节（最多 3 字节）
}

// NewCapture returns a context carrying a fresh Capture, plus the Capture itself.
func NewCapture(ctx context.Context) (context.Context, *Capture) {
	c := &Capture{}
	return context.WithValue(ctx, captureContextKey{}, c), c
}

// CaptureFrom returns the Capture attached to ctx, or nil when raw capture is
// off. Callers must tolerate nil — recording is a toggle, and non-recorded
// providers dial through the same transport.
func CaptureFrom(ctx context.Context) *Capture {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(captureContextKey{}).(*Capture)
	return c
}

// trimUTF8Cap truncates s to at most cap bytes without splitting a UTF-8 rune:
// when cap lands inside a multi-byte character, walk back to utf8.RuneStart.
// PG text columns reject invalid UTF-8; a sliced rune would make InsertLLMRecord
// fail (and that error is swallowed), losing the entire recording.
func trimUTF8Cap(s []byte, capBytes int) []byte {
	if len(s) <= capBytes {
		return s
	}
	end := capBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	// 若本次读取恰从多字节字符中间开始，丢掉开头的孤立续字节，避免镜像正文
	// 在截断处留下非法 UTF-8（未截断的原样透传，跨 Read 的字节仍按序拼合）。
	start := 0
	for start < end && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:end]
}

// completeUTF8PrefixLen 返回 b 中最长合法 UTF-8 前缀的长度；末尾未闭合的
// 多字节 rune 不写入镜像正文，交给下一次 Read 补齐或于截断时丢弃。
func completeUTF8PrefixLen(b []byte) int {
	for len(b) > 0 {
		r, size := utf8.DecodeLastRune(b)
		if r != utf8.RuneError || size > 1 {
			return len(b)
		}
		b = b[:len(b)-1]
	}
	return 0
}

// SetRequest stores the outgoing request body. Retries re-send identical bytes,
// so only the first attempt's body is kept.
func (c *Capture) SetRequest(body string) {
	if c == nil || body == "" {
		return
	}
	body = string(trimUTF8Cap([]byte(body), maxCaptureRequestBytes))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.request == "" {
		c.request = body
	}
}

// TeeResponse opens a new attempt and wraps rc so everything read from it is
// mirrored into that attempt. It tees rather than reads because a successful
// response is an SSE stream that must keep streaming to the caller.
func (c *Capture) TeeResponse(status int, rc io.ReadCloser) io.ReadCloser {
	if c == nil || rc == nil {
		return rc
	}
	a := &attempt{status: status}
	c.mu.Lock()
	c.attempts = append(c.attempts, a)
	c.mu.Unlock()
	return &teeBody{rc: rc, c: c, a: a}
}

// RawRequest returns the request body as sent, or "" if nothing was captured.
func (c *Capture) RawRequest() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.request
}

// RawResponse returns the response bytes as received. A single attempt yields
// the untouched original (copy-pasteable straight into a replay); multiple
// attempts are concatenated behind per-attempt header lines so a retry sequence
// stays readable.
func (c *Capture) RawResponse() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch len(c.attempts) {
	case 0:
		return ""
	case 1:
		s := string(c.attempts[0].body)
		if c.truncated {
			s += captureTruncatedMarker
		}
		return s
	}
	var b strings.Builder
	for i, a := range c.attempts {
		fmt.Fprintf(&b, "===== attempt %d/%d — HTTP %d =====\n", i+1, len(c.attempts), a.status)
		body := string(a.body)
		b.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			b.WriteByte('\n')
		}
	}
	if c.truncated {
		b.WriteString(captureTruncatedMarker)
	}
	return b.String()
}

// Attempt is one HTTP round trip's status code and response bytes.
type Attempt struct {
	Status int
	Body   string
}

// Attempts returns every round trip in order. Unlike RawResponse — which drops
// the header line for a lone attempt so the bytes stay replayable — this always
// carries the status code, for callers that must report "HTTP 401 + body".
func (c *Capture) Attempts() []Attempt {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Attempt, 0, len(c.attempts))
	for i, a := range c.attempts {
		body := string(a.body)
		if c.truncated && i == len(c.attempts)-1 {
			body += captureTruncatedMarker
		}
		out = append(out, Attempt{Status: a.status, Body: body})
	}
	return out
}

// teeBody mirrors reads into a Capture attempt, guarded by the Capture's mutex
// so a snapshot taken mid-stream never races the writer.
type teeBody struct {
	rc io.ReadCloser
	c  *Capture
	a  *attempt
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 {
		t.c.mu.Lock()
		remaining := maxCaptureResponseBytes - t.c.respBytes
		if remaining > 0 {
			chunk := make([]byte, 0, len(t.a.pending)+n)
			chunk = append(chunk, t.a.pending...)
			chunk = append(chunk, p[:n]...)
			t.a.pending = nil
			if len(chunk) > remaining {
				chunk = trimUTF8Cap(chunk, remaining)
				t.c.truncated = true
			}
			keep := completeUTF8PrefixLen(chunk)
			t.a.body = append(t.a.body, chunk[:keep]...)
			t.c.respBytes += keep
			// 未闭合的尾部 rune 暂存待下一次 Read 补齐；已截断则直接丢弃。
			if keep < len(chunk) && !t.c.truncated {
				t.a.pending = append(t.a.pending, chunk[keep:]...)
			}
		} else {
			t.c.truncated = true
		}
		t.c.mu.Unlock()
	}
	return n, err
}

func (t *teeBody) Close() error { return t.rc.Close() }
