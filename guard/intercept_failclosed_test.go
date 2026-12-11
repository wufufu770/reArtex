package guard

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/hook"
)

// A6（0.18.5）：拦截规则面读库失败时整条 PreToolUse 必须 block（fail-closed）。
//
// 用「关掉测试库」造出真实的读库失败：旧实现在这里会放行（IsToolEnabled 读 nil
// map 得 false 直接 return hook.Result{}）。
func TestInterceptReadFailureBlocks(t *testing.T) {
	d := openTestDB(t)
	ic := intercept.New(d)
	g := NewWithInterceptor(ic)
	if err := d.Close(); err != nil {
		t.Fatalf("关闭测试库: %v", err)
	}
	ev := hook.Event{ToolName: "Bash", Input: json.RawMessage(`{"command":"ls -la"}`)}
	res := g.preToolUse(context.Background(), ev)
	if res.Decision != "block" {
		t.Fatalf("规则面读库失败必须 fail-closed 拒绝，实际: %+v", res)
	}
}
