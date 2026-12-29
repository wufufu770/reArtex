package llm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// maxErrBodyBytes 是非 200 错误体的读取上限，防异常/恶意上游用超大响应体
	// 撑爆内存或把错误文本 / 错误分类（“status NNN: …”）撑到不可读。
	maxErrBodyBytes = 64 << 10 // 64 KiB
)

// readCappedBody 以 cap 为硬上限读取响应体，返回已读内容、是否触顶与读错误；
// 触顶时多读 1 字节用于判定，因此调用方拿到的内容绝不超过 cap。
func readCappedBody(r io.Reader, cap int64) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(r, cap+1))
	if int64(len(data)) > cap {
		return data[:cap], true, err
	}
	return data, false, err
}

// doStream sends the streaming request with retries on transient failures and
// returns a 200 response (caller reads + closes the body). Only the request
// establishment phase is retried — connection reset / timeout / 429 / 5xx before
// any stream data is consumed — so retrying is safe (it can't duplicate
// partially-streamed assistant output). A mid-stream drop is the caller's to
// surface. Context cancellation is never retried and interrupts the backoff.
// Count comes from cfg.retries(), the wait between attempts from
// cfg.retryDelay() (exponential by default, fixed when Config.RetryInterval is set).
func doStream(ctx context.Context, cfg Config, url string, body []byte, setHeaders func(*http.Request), errPrefix string) (*http.Response, error) {
	// Rate limit once per logical request (outside the retry loop, so retries do
	// not consume additional tokens). Shared across all callers of this provider.
	if err := cfg.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	retries := cfg.retries()
	client := cfg.HTTPClient
	if client == nil {
		// P2-17：避免回退 http.DefaultClient（Timeout=0）导致上游黑洞挂死请求。
		client = &http.Client{Timeout: 120 * time.Second}
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		setHeaders(req)

		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		retryable := false
		switch {
		case err != nil:
			retryable = ctx.Err() == nil // transient network error (not cancellation)
		case isRetryableStatus(resp.StatusCode):
			retryable = true
		}
		if attempt >= retries || !retryable {
			if err != nil {
				return nil, err
			}
			data, truncated, _ := readCappedBody(resp.Body, maxErrBodyBytes)
			resp.Body.Close()
			msg := strings.TrimSpace(string(data))
			if truncated {
				msg += " [错误体超过 64KiB 已截断]"
			}
			return nil, fmt.Errorf("%s: status %d: %s", errPrefix, resp.StatusCode, msg)
		}
		if resp != nil {
			// 重试前有限排空，让上游可复用 TCP 连接，不让未读响应体堆积。
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}
		if !backoffSleep(ctx, cfg.retryDelay(attempt)) {
			return nil, ctx.Err() // context cancelled during backoff
		}
	}
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, // 408
		http.StatusTooManyRequests,     // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout:      // 504
		return true
	}
	return false
}

// expBackoff is the default retry ladder: 0.5s, 1s, 2s, … capped at 8s. Used
// whenever the caller did not pin a fixed interval on the Config.
func expBackoff(attempt int) time.Duration {
	d := 500 * time.Millisecond * (1 << attempt)
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

// backoffSleep waits d, interruptible by ctx. Returns false if the context was
// cancelled (or d is non-positive, which never happens for a real wait).
func backoffSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
