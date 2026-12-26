package server

// AMBER-WRITE-HONEST-1：200 但非法 JSON / 空 item_id 不得报成写入成功。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

func TestAmberWriteRejectsMalformedSuccessBody(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	// t.Cleanup 在 defer 之后执行；用 t.Cleanup(func() { _ = m.Close() }) 保证 settings 还原先于关库。
	t.Cleanup(func() { _ = m.Close() })
	t.Cleanup(func() {
		agent.ToolAugment = nil
		agent.ToolResolve = nil
	})
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)

	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>gateway error</html>"))
		case "empty-item":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"item_id":"it-1"}}`))
		}
	}))
	defer srv.Close()

	if err := m.pg.SetSetting("amber_base_url", srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetSetting("amber_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.pg.SetSetting("amber_base_url", "")
		_ = m.pg.SetSetting("amber_enabled", "")
	})

	mode = "html"
	if id, werr := s.amberWrite("scope", "body", "sess"); werr == nil || id != "" {
		t.Fatalf("200 HTML 应报写入失败，实际 id=%q err=%v", id, werr)
	}
	mode = "empty-item"
	if id, werr := s.amberWrite("scope", "body", "sess"); werr == nil || id != "" || !strings.Contains(werr.Error(), "item_id") {
		t.Fatalf("缺 item_id 应报写入失败，实际 id=%q err=%v", id, werr)
	}
	mode = "ok"
	if id, werr := s.amberWrite("scope", "body", "sess"); werr != nil || id != "it-1" {
		t.Fatal(fmt.Sprintf("正常响应应成功，实际 id=%q err=%v", id, werr))
	}
}
