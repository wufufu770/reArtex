package db

import (
	"os"
	"strings"
	"testing"
)

// resetDSNCacheForTest 清空包级 DSN 缓存并在用例结束时还原，避免用例间互相污染。
func resetDSNCacheForTest(t *testing.T) {
	t.Helper()
	prevCached, prevSource := dsnCached, dsnSource
	dsnCached, dsnSource = "", ""
	t.Cleanup(func() { dsnCached, dsnSource = prevCached, prevSource })
}

// 本用例刻意排在 TestDSNUnsetsProcessEnv（同包按文件名排序先执行）之后：
// 验证它结束后缓存/环境变量被正确还原，后续用例仍能拿到派生库连接串，
// 而不是陷入「缓存空 + 环境空」而被闸门拦住（或旧逻辑回落 config.json）。
func TestDSNAvailableAfterEnvUnsetTest(t *testing.T) {
	dsn, _, err := DSN()
	if err != nil {
		t.Fatalf("TestDSNUnsetsProcessEnv 之后 DSN() 仍应可用: %v", err)
	}
	name, err := testDSNDatabaseName(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, testDSNRequiredPrefix) {
		t.Fatalf("TestDSNUnsetsProcessEnv 之后拿到的不是派生库: %q", name)
	}
}

// 测试进程内、env 为空时不得回落 config.json；即使 config.json 配了 DSN 也返回错误。
func TestDSNGateRejectsConfigFallback(t *testing.T) {
	resetDSNCacheForTest(t)
	t.Setenv("ARTEX_PG_DSN", "")
	t.Setenv("ARTEX_PG_DSN_FILE", "")

	dsn, _, err := DSN()
	if err == nil {
		t.Fatal("测试期 env 为空时 DSN() 不应回落配置文件（返回了连接串，已隐去）")
	}
	if dsn != "" {
		t.Fatal("测试期 DSN() 出错时也必须返回空连接串（已隐去）")
	}
	if !strings.Contains(err.Error(), "测试期禁止回落配置文件") {
		t.Fatalf("错误文案未指明测试期禁止回落配置文件: %v", err)
	}
}

// 测试进程内 env 指向非派生库（库名 artex）必须被拒。
func TestDSNGateRejectsNonDerivedDatabase(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
	}{
		{"url", "postgres://test:test@127.0.0.1:5432/artex"},
		{"kv", "host=127.0.0.1 port=5432 user=test password=test dbname=artex"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDSNCacheForTest(t)
			t.Setenv("ARTEX_PG_DSN", tc.dsn)
			t.Setenv("ARTEX_PG_DSN_FILE", "")

			dsn, _, err := DSN()
			if err == nil {
				t.Fatal("测试期 DSN() 应拒绝非派生库 artex")
			}
			if dsn != "" {
				t.Fatal("被拒时 DSN() 必须返回空连接串")
			}
			if !strings.Contains(err.Error(), "测试期禁止连接非派生库") {
				t.Fatalf("错误文案未指明测试期禁止连接非派生库: %v", err)
			}
		})
	}
}

// 测试进程内 env 指向派生库 artex_test / artex_test_* 正常返回。
func TestDSNGateAcceptsDerivedDatabase(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want string
	}{
		{"base", "postgres://test:test@127.0.0.1:5432/artex_test", "artex_test"},
		{"per_pkg", "postgres://test:test@127.0.0.1:5432/artex_test_db", "artex_test_db"},
		{"kv_form", "host=127.0.0.1 port=5432 user=test password=test dbname=artex_test_other", "artex_test_other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDSNCacheForTest(t)
			t.Setenv("ARTEX_PG_DSN", tc.dsn)
			t.Setenv("ARTEX_PG_DSN_FILE", "")

			dsn, _, err := DSN()
			if err != nil {
				t.Fatalf("测试期派生库应被接受: %v", err)
			}
			name, err := testDSNDatabaseName(dsn)
			if err != nil {
				t.Fatal(err)
			}
			if name != tc.want {
				t.Fatalf("库名=%q want %q", name, tc.want)
			}
			if os.Getenv("ARTEX_PG_DSN") != "" {
				t.Fatal("读入后 ARTEX_PG_DSN 仍留在进程环境里")
			}
		})
	}
}

// 包级缓存里若是非派生库也必须被拒（防止绕过 env 分支）。
func TestDSNGateRejectsCachedNonDerivedDatabase(t *testing.T) {
	resetDSNCacheForTest(t)
	t.Setenv("ARTEX_PG_DSN", "")
	t.Setenv("ARTEX_PG_DSN_FILE", "")
	dsnCached, dsnSource = "postgres://test:test@127.0.0.1:5432/artex", "test"

	if _, _, err := DSN(); err == nil {
		t.Fatal("缓存的非派生库连接串也必须被闸门拒绝")
	}
}

// Open / OpenRuntime 在任何连接建立之前同样执行闸门。
func TestOpenGateRejectsNonDerivedDatabase(t *testing.T) {
	bad := "postgres://test:test@127.0.0.1:1/artex"
	if _, err := Open(bad); err == nil || !strings.Contains(err.Error(), "测试期禁止连接非派生库") {
		t.Fatalf("Open 应拒绝非派生库: %v", err)
	}
	if _, err := OpenRuntime(bad); err == nil || !strings.Contains(err.Error(), "测试期禁止连接非派生库") {
		t.Fatalf("OpenRuntime 应拒绝非派生库: %v", err)
	}
}
