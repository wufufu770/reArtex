package server

import (
	"database/sql"
	"fmt"
	"os"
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
