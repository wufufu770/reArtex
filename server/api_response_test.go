package server

// SOD-LATENCY-1（0.18.127）：writeJSON 不得留下「200 + 空 body」。独立新文件。

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteJSONNormal(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, 200, map[string]any{"ok": true})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("正常响应: %d %q", rec.Code, rec.Body.String())
	}
}

func TestWriteJSONMarshalFailureIs500(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, 200, map[string]any{"bad": make(chan int)}) // chan 不可序列化
	if rec.Code != 500 {
		t.Fatalf("序列化失败必须 500，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "error") {
		t.Fatalf("500 响应必须带错误正文，实际 %q", rec.Body.String())
	}
}
