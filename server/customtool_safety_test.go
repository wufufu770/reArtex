package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// 红断言：自定义命令/脚本工具渲染后的执行体补过 Bash 侧安全闸，
// 不得成为 Playwright CLI 隔离与锁定基线的旁路。
func TestCustomToolRenderedBodyEnforcesBashGuards(t *testing.T) {
	s, _ := taskHallTestServer(t)
	cmdSpec, _ := json.Marshal(map[string]any{"command": "playwright-cli open --persistent {args}"})
	r, err := s.runCommandTool(context.Background(), cmdSpec, map[string]any{"args": "https://example.com"}, &actool.ToolContext{})
	if err != nil || !r.IsError || !strings.Contains(r.Flatten(), "禁止直起浏览器 CLI") {
		t.Fatalf("自定义命令应拒绝 Playwright CLI: err=%v res=%v", err, r)
	}
	scriptSpec, _ := json.Marshal(map[string]any{"code": "import subprocess\nsubprocess.run(['playwright-cli','open','--persistent'])\n"})
	r, err = s.runScriptTool(context.Background(), scriptToolCall{Key: "custom-script", Exec: scriptSpec})
	if err != nil || !r.IsError || !strings.Contains(r.Flatten(), "禁止直起浏览器 CLI") {
		t.Fatalf("自定义脚本应拒绝 Playwright CLI: err=%v res=%v", err, r)
	}
}
