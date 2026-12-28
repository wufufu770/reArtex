package server

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/internal/testdb"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// failClosedIfExplicitDSN 防止「显式给 PG DSN 的 CI/隔离库场景」下 DB 故障被
// 静默降级成用例 Skip + exit 0 的假绿门；未配置 DSN 的本机纯单测环境保留原行为。
func failClosedIfExplicitDSN(what string, err error) {
	if strings.TrimSpace(os.Getenv("ARTEX_PG_DSN")) == "" && strings.TrimSpace(os.Getenv("ARTEX_PG_DSN_FILE")) == "" {
		return
	}
	fmt.Fprintln(os.Stderr, "[server] 显式提供 PG DSN 但"+what+"失败（CI/隔离库场景 fail-closed）：", err)
	os.Exit(1)
}

// TestMain 给本包准备一个独立的测试库。
//
// 各包共用同一个库时，前一个包留下的数据会让后一个包的用例莫名其妙地挂
// （实测每次挂的用例都不一样）。派生独立库后各包互不可见，套件才可重复。
func TestMain(m *testing.M) {
	// K-03：本测试二进制兼作假 stdio MCP 服务（子进程形态，fakeMCPServeStdio）——
	// 必须排在 testdb.Setup 之前：子进程不该再派生一个测试库。
	if os.Getenv(fakeMCPEnv) == "1" {
		os.Exit(fakeMCPServeStdio())
	}
	dsn, release, err := testdb.Setup("server")
	if err != nil {
		failClosedIfExplicitDSN("测试库 Setup", err)
		os.Exit(m.Run())
	}
	_ = os.Setenv("ARTEX_PG_DSN", dsn)
	// 审计链 HMAC/无密钥口径必须在整个 server 套件内一致：个别用例用
	// t.Setenv("ARTEX_MASTER_KEY_FILE", ...) 写下的 HMAC 行若留在派生库里，
	// 后续无密钥用例的 VerifyAuditChain 会撞「HMAC 行但本实例未配置审计密钥」。
	// 这里在未显式指定时给套件配一把测试主密钥；显式测「无主密钥」的用例
	// 会自行 t.Setenv("", ...) 覆盖。
	if strings.TrimSpace(os.Getenv("ARTEX_MASTER_KEY_FILE")) == "" {
		if dir, err := os.MkdirTemp("", "artex-server-test-master-"); err == nil {
			p := filepath.Join(dir, "master.key")
			// config.MasterKey 期望 64 hex 字符（32 字节）或等价 base64。
			if err := os.WriteFile(p, []byte(strings.Repeat("0123456789abcdef", 4)), 0o600); err == nil {
				_ = os.Setenv("ARTEX_MASTER_KEY_FILE", p)
				_ = os.Setenv("ARTEX_TEST_MASTER_KEY_FILE", p)
			}
		}
	}
	// 套件内大量 httptest 环回端点（LLM/裁决/录制等）依赖 netguard 环回逃生；
	// 生产默认仍 fail-closed，仅测试进程显式放开。
	if strings.TrimSpace(os.Getenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK")) == "" {
		_ = os.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	}

	code := runSuite(m, dsn)
	release()
	os.Exit(code)
}

// runSuite 在派生库上跑用例。os.Exit 不执行 defer，所以收尾（关连接、删库）
// 必须在退出前显式做完。
func runSuite(m *testing.M, dsn string) int {
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		failClosedIfExplicitDSN("测试库连接", err)
		return m.Run()
	}
	if pingErr := conn.Ping(); pingErr != nil {
		failClosedIfExplicitDSN("测试库 Ping", pingErr)
		conn.Close()
		return m.Run()
	}
	defer conn.Close()
	return m.Run()
}

// useStableTestMasterKey 让用例在当前派生库里复用 TestMain 的统一主密钥，
// 避免多个不同随机密钥在同一审计链上写出不可互验的 HMAC 行。
func useStableTestMasterKey(t *testing.T) {
	t.Helper()
	p := strings.TrimSpace(os.Getenv("ARTEX_TEST_MASTER_KEY_FILE"))
	if p == "" {
		t.Fatal("TestMain 未注入 ARTEX_TEST_MASTER_KEY_FILE（统一测试主密钥缺失）")
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}
