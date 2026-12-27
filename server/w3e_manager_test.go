package server

// W3E manager 日志凭据脱敏回归：syncBrowserMCPProxy 的 [mcp] 日志不得回显
// env_file 路径、代理 URL userinfo/query 或错误原文里的凭据。

import (
	"bytes"
	"log"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

// captureSyncLogs 捕获 syncBrowserMCPProxy 期间的标准库日志文本。
func captureSyncLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	origOut, origFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	defer func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	}()
	fn()
	return buf.String()
}

// TestSyncBrowserMCPProxyLogsRedactCredentials 钉住 env_file 路径、CA 路径、
// 代理地址与错误脱敏后均不泄漏凭据。
func TestSyncBrowserMCPProxyLogsRedactCredentials(t *testing.T) {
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

	const secret = "W3E_SUPER_SECRET_KEY"
	// CA 路径也带秘密标记：验证 env_file 日志行的 cert 参数同样脱敏。
	trafficDir := filepath.Join(t.TempDir(), "capture-"+secret)
	tr, err := traffic.Open(trafficDir, "127.0.0.1:0")
	if err != nil {
		t.Skipf("capture proxy unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	m.traffic = tr
	m.trafficOn = true
	seeded.EnvFile = "/tmp/env-" + secret + "/browser.json?api_key=" + secret
	if _, err := m.pg.SaveMCP(seeded); err != nil {
		t.Fatal(err)
	}

	logs := captureSyncLogs(t, func() { m.syncBrowserMCPProxy() })
	if !strings.Contains(logs, "[mcp]") {
		t.Fatalf("未捕获到 [mcp] 日志: %q", logs)
	}
	if strings.Contains(logs, secret) {
		t.Fatalf("[mcp] env_file/CA 日志泄漏凭据: %s", logs)
	}
	if !strings.Contains(logs, "[REDACTED]") {
		t.Fatalf("env_file 路径应被显式打码: %s", logs)
	}

	// 捕获关闭态：globalProxy 的 userinfo + ?api_key 也不得进日志。
	seeded.EnvFile = ""
	if _, err := m.pg.SaveMCP(seeded); err != nil {
		t.Fatal(err)
	}
	m.trafficOn = false
	m.globalProxy = "http://user:" + secret + "@proxy.example.com:8080/?api_key=" + secret
	logs = captureSyncLogs(t, func() { m.syncBrowserMCPProxy() })
	if !strings.Contains(logs, "[mcp]") {
		t.Fatalf("未捕获到 [mcp] 日志: %q", logs)
	}
	if strings.Contains(logs, secret) || strings.Contains(logs, "proxy.example.com:8080/?") {
		t.Fatalf("[mcp] 代理地址日志泄漏凭据: %s", logs)
	}
}
