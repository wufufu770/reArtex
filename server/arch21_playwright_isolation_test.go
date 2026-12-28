package server

// 任务 2.1 红→绿回归：
//  ① syncBrowserMCPProxy 在既有 --headless/proxy/CA 之上钉住 --isolated，
//     剔除与 --isolated 互斥的 --user-data-dir，不塞 @playwright/mcp 不支持的 CLI 参数；
//  ② 两个不同任务并发装配时各起独立浏览器 MCP 进程（各自独立内存 profile /
//     cookie / localStorage），并各自携带按任务派生的 --storage-state，用完即关。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/playwrightguard"
	"github.com/Autumn-27/artex/traffic"
	actool "github.com/Autumn-27/norma/tool"
)

func TestArch21SyncBrowserMCPProxyIsolation(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })

	var seeded *db.MCPServer
	all, err := m.pg.ListMCP()
	if err != nil {
		t.Fatal(err)
	}
	for _, srv := range all {
		if srv.Name == browserMCPName {
			seeded = srv
			break
		}
	}
	if seeded == nil {
		t.Fatal("种子 browser MCP 行缺失")
	}
	origArgs, origEnv, origFile := seeded.Args, seeded.Env, seeded.EnvFile
	origProxy, origOn := m.globalProxy, m.trafficOn
	t.Cleanup(func() {
		seeded.Args, seeded.Env, seeded.EnvFile = origArgs, origEnv, origFile
		_, _ = m.pg.SaveMCP(seeded)
		m.globalProxy, m.trafficOn = origProxy, origOn
	})

	tr, err := traffic.Open(filepath.Join(t.TempDir(), "capture"), "127.0.0.1:0")
	if err != nil {
		t.Skipf("capture proxy unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	m.traffic = tr
	m.trafficOn = true

	// 存量库里若已有持久化 profile 参数，同步时必须剔除并补上 --isolated。
	seeded.Args = json.RawMessage(`["--headless","--user-data-dir=/tmp/shared-browser-profile"]`)
	seeded.EnvFile = ""
	seeded.Env = json.RawMessage(`{}`)
	if _, err := m.pg.SaveMCP(seeded); err != nil {
		t.Fatal(err)
	}
	m.syncBrowserMCPProxy()
	row := findMCPRow(t, m.pg, seeded.ID)
	args := decodeStrSlice(row.Args)
	if !containsArg(args, "--isolated") {
		t.Fatalf("browser MCP 启动参数必须带 --isolated（每会话无状态）: %v", args)
	}
	if !containsArg(args, "--headless") || !containsArg(args, "--proxy-server") {
		t.Fatalf("隔离参数不得破坏既有 --headless/代理参数: %v", args)
	}
	if hasArgPrefix(args, "--user-data-dir") || hasArgPrefix(args, "--disable-dev-shm-usage") {
		t.Fatalf("不得保留持久化 profile 或注入 MCP 不支持的 shm CLI 参数: %v", args)
	}
	var env map[string]string
	if json.Unmarshal(row.Env, &env) != nil || env["NODE_EXTRA_CA_CERTS"] != tr.CACertPath() {
		t.Fatalf("CA env 应照常同步: %s", row.Env)
	}
}

// TestArch21PerTaskBrowserMCPIsolation 钉住两任务独立 BrowserContext 等价保证：
// 每次 run 现起一个带 --isolated 的浏览器 MCP 进程（内存 profile 不落盘、
// 不复用 cookie/localStorage），按任务派生 --storage-state，cleanup 关掉本 run 进程。
func TestArch21PerTaskBrowserMCPIsolation(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	wireAgentAugment(m.pg, filepath.Join(t.TempDir(), "skills"), nil)
	t.Cleanup(func() { agent.ToolAugment = nil; agent.ToolResolve = nil })
	mcpClearFailCache()
	t.Cleanup(mcpClearFailCache)

	var seeded *db.MCPServer
	all, err := m.pg.ListMCP()
	if err != nil {
		t.Fatal(err)
	}
	for _, srv := range all {
		if srv.Name == browserMCPName {
			seeded = srv
			break
		}
	}
	if seeded == nil {
		t.Fatal("种子 browser MCP 行缺失")
	}
	origArgs, origEnv, origFile := seeded.Args, seeded.Env, seeded.EnvFile
	t.Cleanup(func() {
		seeded.Args, seeded.Env, seeded.EnvFile = origArgs, origEnv, origFile
		_, _ = m.pg.SaveMCP(seeded)
	})

	stateDir := t.TempDir()
	argvDir := t.TempDir()
	t.Setenv("ARTEX_PLAYWRIGHT_STATE_DIR", stateDir)
	fakeCmd := writeArch21FakeMCP(t, argvDir)

	// 为两个任务各准备不同的 storage-state（模拟按任务注入登录态）。
	const taskA, taskB = 91001, 91002
	pathA, _ := playwrightguard.TaskStorageStatePath(stateDir, taskA, "")
	pathB, _ := playwrightguard.TaskStorageStatePath(stateDir, taskB, "")
	if err := os.MkdirAll(filepath.Dir(pathA), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(pathA, []byte(`{"cookies":[{"name":"task","value":"A"}]}`), 0o600)
	os.WriteFile(pathB, []byte(`{"cookies":[{"name":"task","value":"B"}]}`), 0o600)

	seeded.Command = fakeCmd
	seeded.Args = json.RawMessage(`["--headless"]`)
	seeded.Enabled = true
	if _, err := m.pg.SaveMCP(seeded); err != nil {
		t.Fatal(err)
	}

	ag, err := m.pg.GetAgentByKey("planner")
	if err != nil || ag == nil {
		t.Fatalf("planner agent 缺失: %v", err)
	}
	origVis, err := m.pg.AgentVisible(ag.ID, "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetAgentVisibilityKind(ag.ID, "mcp", []int64{seeded.ID}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.SetAgentVisibilityKind(ag.ID, "mcp", origVis) })

	ctxA := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskA})
	ctxB := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskB})
	extraA, _, cleanupA := agent.ToolAugment(ctxA, "planner")
	extraB, _, cleanupB := agent.ToolAugment(ctxB, "planner")
	if cleanupA == nil || cleanupB == nil {
		t.Fatal("每次 run 必须返回独立 cleanup（用完即关）")
	}
	defer cleanupA()
	defer cleanupB()

	argvA, pidA := readArch21FakeArgv(t, argvDir, pathA)
	argvB, pidB := readArch21FakeArgv(t, argvDir, pathB)
	if pidA == pidB {
		t.Fatalf("两个任务不得共享同一浏览器 MCP 进程（会共享 cookie/localStorage）: pid=%d", pidA)
	}
	for _, argv := range [][]string{argvA, argvB} {
		if !containsArg(argv, "--isolated") {
			t.Fatalf("每次 run 必须注入 --isolated: %v", argv)
		}
		if hasArgPrefix(argv, "--user-data-dir") {
			t.Fatalf("不得使用持久化 profile: %v", argv)
		}
	}
	for i, tools := range [][]actool.CoreTool{extraA, extraB} {
		found := false
		for _, tl := range tools {
			if tl.Name() == "mcp__playwright-cli__browser_snapshot" {
				found = true
			}
		}
		if !found {
			t.Fatalf("run %d 未装配 fake browser MCP 工具: %d 件", i, len(tools))
		}
	}

	cleanupA()
	cleanupB()
	for _, pid := range []int{pidA, pidB} {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := syscall.Kill(pid, 0); err == nil {
			t.Fatalf("run cleanup 后浏览器 MCP 进程 %d 仍存活", pid)
		}
	}
}

func writeArch21FakeMCP(t *testing.T, argvDir string) string {
	t.Helper()
	script := "#!/usr/bin/env python3\n" +
		"import json, os, sys\n" +
		"with open(os.path.join(" + strconv.Quote(argvDir) + ", str(os.getpid()) + '.argv'), 'w') as f:\n" +
		"    f.write('\\n'.join(sys.argv[1:]))\n" +
		"for line in sys.stdin:\n" +
		"    try: req = json.loads(line)\n" +
		"    except Exception: continue\n" +
		"    if 'id' not in req: continue\n" +
		"    m = req.get('method')\n" +
		"    if m == 'initialize': res = {'protocolVersion': '2024-11-05'}\n" +
		"    elif m == 'tools/list': res = {'tools': [{'name': 'browser_snapshot', 'description': 'snap', 'inputSchema': {'type': 'object'}}]}\n" +
		"    elif m == 'tools/call': res = {'content': [{'type': 'text', 'text': 'ok'}]}\n" +
		"    else: res = {}\n" +
		"    print(json.dumps({'jsonrpc': '2.0', 'id': req['id'], 'result': res}), flush=True)\n"
	p := filepath.Join(t.TempDir(), "fake-browser-mcp")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func readArch21FakeArgv(t *testing.T, argvDir, statePath string) ([]string, int) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(argvDir)
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".argv") {
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".argv"))
			if err != nil {
				continue
			}
			b, err := os.ReadFile(filepath.Join(argvDir, e.Name()))
			if err != nil {
				continue
			}
			argv := strings.Split(strings.TrimSpace(string(b)), "\n")
			if containsArg(argv, "--storage-state="+statePath) {
				return argv, pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("未观察到带 --storage-state=%s 的浏览器 MCP 启动 argv", statePath)
	return nil, 0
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
