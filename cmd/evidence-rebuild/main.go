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
	timeout := fs.Duration("timeout", 5*time.Second, "只读重建总超时（含 DB 连接与本地扫描）")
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

	// -timeout 约束整次只读重建（含 DB Ping、快照引用读取与本地扫描），
	// 不让离线重建在后台无界运行。
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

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
		if err := sqlDB.PingContext(ctx); err != nil {
			fmt.Fprintf(stderr, "只读 DB 连接失败（不回显 DSN）: %v\n", redactErr(err))
			return 1
		}
		querier = sqlDB
	}

	report, err := evidence.VerifyAndRebuildIndexWithDB(ctx, *root, *dryRun, querier)
	if err != nil {
		fmt.Fprintf(stderr, "CAS 索引核查失败: %v\n", redactErr(err))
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
	// 同时覆盖 postgres:// 与 postgresql:// 两种 URI 形态以及反复回显；
	// 游标跳过已替换的 ***@，避免自匹配死循环。
	for _, scheme := range []string{"postgres://", "postgresql://"} {
		for start := 0; start <= len(msg); {
			idx := strings.Index(strings.ToLower(msg[start:]), scheme)
			if idx < 0 {
				break
			}
			idx += start
			relAt := strings.Index(msg[idx+len(scheme):], "@")
			if relAt < 0 {
				break
			}
			at := idx + len(scheme) + relAt
			msg = msg[:idx+len(scheme)] + "***@" + msg[at+1:]
			start = idx + len(scheme) + len("***@")
		}
	}
	// keyword/value DSN（如 password=xxx）同样不得回显凭据；用游标避免重复匹配
	// 已替换的 password=*** 造成死循环。
	const marker = "password=***"
	for start := 0; start <= len(msg); {
		i := strings.Index(strings.ToLower(msg[start:]), "password=")
		if i < 0 {
			break
		}
		i += start
		j := i + len("password=")
		for j < len(msg) && !strings.ContainsRune(" \t\r\n\"'", rune(msg[j])) {
			j++
		}
		msg = msg[:i] + marker + msg[j:]
		start = i + len(marker)
	}
	return msg
}
