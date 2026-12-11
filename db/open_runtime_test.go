package db

import (
	"database/sql"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// open_runtime_test.go 钉住「运行期开库不跑 DDL、启动期开库照旧自愈」这条分界。
//
// 缺陷面：agent/bg_task.go 的后台命令账本在**运行期**调 db.Open ⇒ 每次都在活库
// 上重跑全量 DDL（80 余个 Ensure*Schema，其中 ALTER TABLE ... ADD COLUMN IF NOT
// EXISTS 对热表拿 ACCESS EXCLUSIVE）。
//
// 修法不是给 Open 加进程级一次性闸：那是项目刻意保留的自愈契约（见
// db/auto_migration_acceptance_test.go：丢列后下一个 Open 必须把列补回来）。
// 实测加闸后 db 包整片红（tasks.difficulty_mode 42703），因为自愈没了。
// 正确做法是分入口：Open（启动期，补 schema）+ OpenRuntime（运行期，不碰 DDL）。
//
// 观测手段：拿一张只由某层 Ensure*Schema 建的表当哨兵（db/thinking_flag.go 的
// llm_capability_flags）——全量 DDL 跑过 ⇒ 表被重建；没跑 ⇒ 表保持被删。本包内
// 没有别的用例依赖它（只有 thinking_flag.go 与 server 侧消费），也不在
// coreSchemaPresent 的探针表集里。

// runtimeSentinel 是「全量 DDL 有没有真的跑」的哨兵表。
const runtimeSentinel = "llm_capability_flags"

// rawPool 开一条直连池做哨兵表的删/建（绕开 db.Open，避免与被测路径互相干扰）。
// PG 不可达时跳过。
func rawPool(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	if err := pool.Ping(); err != nil {
		pool.Close()
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	return pool
}

// sentinelPresent 报告哨兵表在不在（只认基表，索引不算）。
func sentinelPresent(t *testing.T, pool *sql.DB) bool {
	t.Helper()
	var n int
	err := pool.QueryRow(`SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = $1 AND c.relkind = 'r'`, runtimeSentinel).Scan(&n)
	if err != nil {
		t.Fatalf("查哨兵表 %s: %v", runtimeSentinel, err)
	}
	return n > 0
}

// dropSentinel 删掉哨兵表（=「如果 DDL 又跑了，它会被重建」的起点）。
func dropSentinel(t *testing.T, pool *sql.DB) {
	t.Helper()
	if _, err := pool.Exec(`DROP TABLE IF EXISTS ` + runtimeSentinel); err != nil {
		t.Skipf("删哨兵表失败（当前角色可能无 DDL 权限）: %v — skipping", err)
	}
}

// restoreSentinel 按原 DDL 建回哨兵表（幂等；用例之间互不影响）。
func restoreSentinel(t *testing.T, pool *sql.DB) {
	t.Helper()
	if _, err := pool.Exec(thinkingFlagSchema); err != nil {
		t.Errorf("恢复哨兵表 %s 失败: %v", runtimeSentinel, err)
	}
}

// TestOpenRuntimeDoesNotApplySchema 钉不变量：运行期开库一次 DDL 都不跑，
// 而启动期入口 Open 仍然自愈。
func TestOpenRuntimeDoesNotApplySchema(t *testing.T) {
	dsn := testDSN(t)
	pool := rawPool(t, dsn)
	// 池在 t.Cleanup 里才关：defer 先于 Cleanup 执行，用 defer 关池会让下面的
	// 恢复动作打在已关闭的句柄上（实测报 sql: database is closed）。
	t.Cleanup(func() { pool.Close() })

	startup, err := Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer startup.Close()
	if !sentinelPresent(t, pool) {
		t.Skip("哨兵表不在（该库没应用过全量 DDL？）— skipping")
	}

	dropSentinel(t, pool)
	t.Cleanup(func() { restoreSentinel(t, pool) })

	rt, err := OpenRuntime(dsn)
	if err != nil {
		t.Fatalf("OpenRuntime 失败: %v", err)
	}
	defer rt.Close()

	if sentinelPresent(t, pool) {
		t.Fatalf("OpenRuntime 在活库上跑了 DDL（哨兵表 %s 被重建）——运行期开库不得碰 schema", runtimeSentinel)
	}

	// 对照腿：启动期入口仍必须自愈，否则就是用「不重跑」换掉了升级能力。
	again, err := Open(dsn)
	if err != nil {
		t.Fatalf("对照 Open 失败: %v", err)
	}
	defer again.Close()
	if !sentinelPresent(t, pool) {
		t.Fatalf("Open 不再自愈补 schema（哨兵表 %s 没被重建）——破坏了 auto_migration_acceptance_test 依赖的契约", runtimeSentinel)
	}
}

// TestOpenRuntimeMarksSchemasReady 钉不变量：OpenRuntime 必须给新池打上各层
// 「已就位」标记，并且不开迁移连接。
func TestOpenRuntimeMarksSchemasReady(t *testing.T) {
	dsn := testDSN(t)
	startup, err := Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer startup.Close()

	rt, err := OpenRuntime(dsn)
	if err != nil {
		t.Fatalf("OpenRuntime 失败: %v", err)
	}
	defer rt.Close()

	// 各层 memo 的键 = 连接池指针。新池不标记 ⇒ 首次访问会懒执行 DDL：
	// 受限运行角色下 42501，单 DSN 部署下则又是一次活库 DDL。
	if _, ok := quotaSchemaReady.Load(rt.DB); !ok {
		t.Fatal("OpenRuntime 没给新池打「已就位」标记 ⇒ 运行期首次访问会懒执行 DDL")
	}
	if rt.admin != nil {
		t.Fatal("OpenRuntime 不该开迁移连接（超级用户凭据不该在运行期多开一条）")
	}
}
