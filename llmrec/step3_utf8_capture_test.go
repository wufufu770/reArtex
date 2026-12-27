package llmrec

import (
	"context"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

// Step3 P2（0.18.466 回归）：按字节直接截断会把中文多字节字符劈成半截，
// 落库 InsertLLMRecord 时 PG text 报非法 UTF-8 且错误被吞，整条录制丢失。
// 两处截断点（SetRequest / teeBody.Read）必须回退到 UTF-8 rune 边界，
// 同时保留 2MiB 字节上限与 captureTruncatedMarker。
func TestStep3CaptureTruncatesOnUTF8RuneBoundary(t *testing.T) {
	_, c := NewCapture(context.Background())

	// 请求：超过 2MiB 的中文正文（3 字节/字），使 2MiB 落在多字节字符中间。
	req := strings.Repeat("中", maxCaptureRequestBytes/3+10)
	c.SetRequest(req)
	gotReq := c.RawRequest()
	if !utf8.ValidString(gotReq) {
		t.Fatal("请求快照含非法 UTF-8（字节截断劈碎中文字符）")
	}
	if len(gotReq) > maxCaptureRequestBytes || len(gotReq) == 0 {
		t.Fatalf("请求快照违反字节上限: len=%d", len(gotReq))
	}
	if gotReq == req {
		t.Fatal("超长请求未被截断")
	}

	// 响应：一次 Read 跨过响应上限且落在中文字符中间。
	resp := strings.Repeat("文", maxCaptureResponseBytes/3+10)
	rc := c.TeeResponse(200, io.NopCloser(strings.NewReader(resp)))
	delivered, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(delivered) != resp {
		t.Fatal("tee 不得改变透传给调用方的流")
	}
	gotResp := c.RawResponse()
	if !utf8.ValidString(gotResp) {
		t.Fatal("响应快照含非法 UTF-8（字节截断劈碎中文字符）")
	}
	if !strings.Contains(gotResp, captureTruncatedMarker) {
		t.Fatal("响应截断标记必须保留")
	}
	bodyOnly := strings.TrimSuffix(gotResp, captureTruncatedMarker)
	if len(bodyOnly)+len(captureTruncatedMarker) > maxCaptureResponseBytes+len(captureTruncatedMarker) {
		t.Fatalf("响应镜像超出字节上限: len=%d", len(bodyOnly))
	}
	if len(bodyOnly) == 0 || len(bodyOnly) > maxCaptureResponseBytes {
		t.Fatalf("响应镜像长度越界: len=%d", len(bodyOnly))
	}
	if len(bodyOnly) == len(resp) {
		t.Fatal("超长响应未被截断")
	}
}
