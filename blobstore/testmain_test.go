package blobstore

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/internal/testdb"
)

// TestMain 给 blobstore 包派生独立测试库（artex_test_blobstore），
// 与 server/llmrec 等包的隔离库口径一致：绝不触碰配置里的现役库。
func TestMain(m *testing.M) {
	dsn, release, err := testdb.Setup("blobstore")
	if err == nil {
		_ = os.Setenv("ARTEX_PG_DSN", dsn)
	} else if strings.TrimSpace(os.Getenv("ARTEX_PG_DSN")) != "" || strings.TrimSpace(os.Getenv("ARTEX_PG_DSN_FILE")) != "" {
		fmt.Fprintln(os.Stderr, "[blobstore] 显式提供 PG DSN 但测试库 Setup 失败（fail-closed）：", err)
		os.Exit(1)
	}
	code := m.Run()
	if release != nil {
		release()
	}
	os.Exit(code)
}
