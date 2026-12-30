package server

// 任务 2.1 纯单测：浏览器 MCP 启动参数隔离装配（不依赖 PG）。
import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/playwrightguard"
)

func TestArch21BrowserMCPArgsIsolation(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("ARTEX_PLAYWRIGHT_STATE_DIR", stateDir)
	raw := json.RawMessage(`["--headless","--user-data-dir=/tmp/shared-profile","--proxy-server","http://127.0.0.1:8788"]`)
	m := &db.MCPServer{Name: browserMCPName, Command: "/usr/bin/playwright-mcp", Args: raw}

	// 无任务身份：纯 --isolated，不注入不存在的 --storage-state，剔除持久化 profile
	got := browserMCPArgs(context.Background(), m)
	if !containsArg(got, "--isolated") || hasArgPrefix(got, "--user-data-dir") || hasArgPrefix(got, "--storage-state") {
		t.Fatalf("无身份时应仅注入 --isolated: %v", got)
	}
	if !containsArg(got, "--headless") || !containsArg(got, "--proxy-server") {
		t.Fatalf("不得破坏既有 headless/proxy 参数: %v", got)
	}

	// 带任务身份且 storage-state 文件存在：按任务注入该路径
	path, ok := playwrightguard.TaskStorageStatePath(stateDir, 42, "")
	if !ok {
		t.Fatal("任务 42 应派生 storage-state 路径")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"cookies":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: 42})
	got = browserMCPArgs(ctx, m)
	if !containsArg(got, "--storage-state="+path) {
		t.Fatalf("应按任务注入已存在的 storage-state: %v", got)
	}
	if !containsArg(got, "--isolated") || hasArgPrefix(got, "--user-data-dir") {
		t.Fatalf("仍须保持隔离且剔除持久化 profile: %v", got)
	}

	// 非浏览器 MCP 参数逐字不变
	other := &db.MCPServer{Name: "custom", Command: "/usr/bin/custom-mcp", Args: json.RawMessage(`["--user-data-dir=/keep"]`)}
	if o := browserMCPArgs(ctx, other); len(o) != 1 || o[0] != "--user-data-dir=/keep" {
		t.Fatalf("非浏览器 MCP 不应被改动: %v", o)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func hasArgPrefix(args []string, prefix string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}
