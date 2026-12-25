// evidence-rebuild 是 CAS blob 索引离线核查/重建 CLI。
// 默认纯本地文件操作（零出网、不接任务/凭据/工具执行）；仅当显式传入 -dsn
// 或 ARTEX_EVIDENCE_REBUILD_DSN 时才对指定库发起只读 SELECT 比对 blob 引用。
// 绝不删除 blob、绝不覆盖已有有效索引行、绝不执行 DDL/DML。
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	_ "github.com/jackc/pgx/v5/stdlib"
)

const envRebuildDSN = "ARTEX_EVIDENCE_REBUILD_DSN"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("evidence-rebuild", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "", "证据根目录（包含 blobs/<hash[:2]>/<hash>.bin）")
	dryRun := fs.Bool("dry-run", true, "默认 true：只输出报告不写文件；false 时仅追加缺失索引条目")
	dsn := fs.String("dsn", "", "可选只读 PG DSN；不传则纯本地模式（也可设 "+envRebuildDSN+"）")
	timeout := fs.Duration("timeout", 5*time.Second, "只读 DB 连接超时")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*root) == "" {
		fmt.Fprintln(stderr, "错误：必须显式指定 -root（例如 -root ./data/evidence）")
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "错误：-timeout 必须大于 0")
		return 2
	}

	var querier db.BlobRefQuerier
	resolvedDSN := strings.TrimSpace(*dsn)
	if resolvedDSN == "" {
		resolvedDSN = strings.TrimSpace(os.Getenv(envRebuildDSN))
	}
	if resolvedDSN != "" {
		sqlDB, err := sql.Open("pgx", resolvedDSN)
		if err != nil {
			fmt.Fprintf(stderr, "只读 DB 打开失败（不回显 DSN）: %v\n", redactErr(err))
			return 1
		}
		defer sqlDB.Close()
		dbCtx, cancel := context.WithTimeout(context.Background(), *timeout)
		err = sqlDB.PingContext(dbCtx)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "只读 DB 连接失败（不回显 DSN）: %v\n", redactErr(err))
			return 1
		}
		querier = sqlDB
	}

	report, err := evidence.VerifyAndRebuildIndexWithDB(context.Background(), *root, *dryRun, querier)
	if err != nil {
		fmt.Fprintf(stderr, "CAS 索引核查失败: %v\n", err)
		return 1
	}
	_, _ = io.WriteString(stdout, report.String())
	return 0
}

// redactErr 防止底层驱动在错误里回显带凭据的 DSN。
func redactErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if idx := strings.Index(msg, "postgres://"); idx >= 0 {
		rest := msg[idx:]
		if at := strings.Index(rest, "@"); at >= 0 {
			prefix := msg[:idx] + "postgres://***@"
			msg = prefix + rest[at+1:]
		}
	}
	return msg
}
