package db

import (
	"strings"
	"testing"
)

// resetAdminDSNCacheForTest 清空迁移连接串的包级缓存并在用例结束时还原，
// 避免污染同包其它用例（AdminDSN 读 env 后会 os.Unsetenv 并写包级缓存）。
func resetAdminDSNCacheForTest(t *testing.T) {
	t.Helper()
	prevCached, prevSource := adminDSNCached, adminDSNSource
	adminDSNCached, adminDSNSource = "", ""
	t.Cleanup(func() { adminDSNCached, adminDSNSource = prevCached, prevSource })
}

const adminGateFakePassword = "ADMINPW_DO_NOT_LEAK_9f3a"

// 测试期 admin DSN 指向非派生库必须被 Open 的硬闸门拒绝，
// 且错误文案不泄露 DSN 原文或口令。
func TestOpenGateRejectsNonDerivedAdminDSN(t *testing.T) {
	derived := "postgres://runner:" + adminGateFakePassword + "@127.0.0.1:1/artex_test_admin_gate?sslmode=disable"
	cases := []struct {
		name string
		dsn  string
	}{
		{
			name: "url",
			dsn:  "postgres://adminuser:" + adminGateFakePassword + "@127.0.0.1:1/artex?sslmode=disable",
		},
		{
			name: "kv",
			dsn:  "host=127.0.0.1 port=1 user=adminuser password=" + adminGateFakePassword + " dbname=artex",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAdminDSNCacheForTest(t)
			t.Setenv("ARTEX_PG_ADMIN_DSN", tc.dsn)
			t.Setenv("ARTEX_PG_ADMIN_DSN_FILE", "")

			_, err := Open(derived)
			if err == nil {
				t.Fatal("测试期 admin DSN 指向非派生库时必须被闸门拒绝")
			}
			msg := err.Error()
			if !strings.Contains(msg, "测试期禁止连接非派生库") {
				t.Fatal("错误不是迁移连接闸门拒绝")
			}
			if strings.Contains(msg, adminGateFakePassword) || strings.Contains(msg, "postgres://") {
				t.Fatal("错误文案泄露了 admin DSN 原文或口令")
			}
		})
	}
}

// admin DSN 指向派生库时不被闸门拒绝（纯判定层 + Open 路径）。
// 端口 1 无服务：Open 后续连接失败属预期，只要不是闸门拒绝即可，无需本机数据库。
func TestOpenGateAcceptsDerivedAdminDSN(t *testing.T) {
	resetAdminDSNCacheForTest(t)
	const derivedAdmin = "postgres://adminuser:" + adminGateFakePassword + "@127.0.0.1:1/artex_test_admin_gate?sslmode=disable"
	t.Setenv("ARTEX_PG_ADMIN_DSN", derivedAdmin)
	t.Setenv("ARTEX_PG_ADMIN_DSN_FILE", "")

	if err := enforceTestDSNGate(derivedAdmin); err != nil {
		t.Fatal("指向派生库的 admin DSN 不应被闸门拒绝")
	}
	if err := enforceTestDSNGate("host=127.0.0.1 port=1 user=u password=" + adminGateFakePassword + " dbname=artex_test_admin_gate"); err != nil {
		t.Fatal("指向派生库的 kv 形态 admin DSN 不应被闸门拒绝")
	}

	derived := "postgres://runner:" + adminGateFakePassword + "@127.0.0.1:1/artex_test_admin_gate?sslmode=disable"
	_, err := Open(derived)
	if err != nil && strings.Contains(err.Error(), "测试期禁止连接非派生库") {
		t.Fatal("Open 对派生库 admin DSN 误报闸门拒绝")
	}
}

// admin DSN 为空串时行为不变：AdminDSN 返回 ("", "", nil)，Open 照旧走运行期连接。
func TestOpenGateAllowsEmptyAdminDSN(t *testing.T) {
	resetAdminDSNCacheForTest(t)
	t.Setenv("ARTEX_PG_ADMIN_DSN", "")
	t.Setenv("ARTEX_PG_ADMIN_DSN_FILE", "")

	dsn, source, err := AdminDSN()
	if err != nil {
		t.Fatal("未配置迁移连接时 AdminDSN 不应报错")
	}
	if dsn != "" || source != "" {
		t.Fatal("未配置迁移连接时 AdminDSN 应返回空串")
	}

	derived := "postgres://runner:" + adminGateFakePassword + "@127.0.0.1:1/artex_test_admin_gate?sslmode=disable"
	_, err = Open(derived)
	if err != nil && strings.Contains(err.Error(), "测试期禁止") {
		t.Fatal("未配置 admin DSN 时 Open 不应触发测试期闸门拒绝")
	}
}
