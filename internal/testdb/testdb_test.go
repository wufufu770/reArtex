package testdb

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testDerivedBaseDSN 从进程环境 ARTEX_PG_DSN 取一个已指向派生库的基库 DSN；
// 未设置或指向非派生库时跳过，绝不为了测试去连现役库 artex。
func testDerivedBaseDSN(t *testing.T) string {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN"))
	if base == "" {
		t.Skip("ARTEX_PG_DSN 未设置 —— 跳过需要数据库的用例")
	}
	u, err := url.Parse(base)
	if err != nil || !strings.HasPrefix(strings.TrimPrefix(u.Path, "/"), "artex_test") {
		t.Skip("ARTEX_PG_DSN 未指向派生测试库 —— 跳过，绝不连接现役库")
	}
	return base
}

func isGateRejection(err error) bool {
	return err != nil && strings.Contains(err.Error(), "测试期禁止")
}

// 指向派生库的基库时 Setup 正常工作，返回 artex_test_ 开头的派生库 DSN；
// 本机无库时优雅跳过（不因连不上库误红），但闸门拒绝必须失败。
func TestSetupAcceptsDerivedDatabase(t *testing.T) {
	base := testDerivedBaseDSN(t)
	t.Setenv("ARTEX_PG_DSN", base)
	t.Setenv("ARTEX_PG_DSN_FILE", "")

	dsn, release, err := Setup("testdbgate")
	if err != nil {
		if isGateRejection(err) {
			t.Fatal("指向派生库的基库不应被闸门拒绝")
		}
		t.Skip("postgres 不可用 —— 跳过")
	}
	defer release()

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("Setup 返回的连接串无法解析")
	}
	name := strings.TrimPrefix(u.Path, "/")
	want := derivedDBNamePrefix + sanitize("testdbgate")
	if !strings.HasPrefix(name, derivedDBNamePrefix) {
		t.Fatalf("Setup 返回的库名 %q 不是派生命名", name)
	}
	if name != want {
		t.Fatalf("Setup 返回库名 %q want %q", name, want)
	}
}

// 闸 A：env 为空且存在配置文件时，Setup 必须被闸门拒绝（文案可识别），
// 且错误文案绝不回显 DSN 原文或口令。
func TestSetupRejectsConfigFallback(t *testing.T) {
	const fakePassword = "fake_pw_for_gate_a_test"
	cases := []struct {
		name string
		cfg  map[string]any
	}{
		{
			name: "database.dsn",
			cfg: map[string]any{
				"database": map[string]any{
					"dsn": "postgres://testuser:" + fakePassword + "@127.0.0.1:1/artex?sslmode=disable",
				},
			},
		},
		{
			name: "database_fields",
			cfg: map[string]any{
				"database": map[string]any{
					"host":     "127.0.0.1",
					"port":     1,
					"user":     "testuser",
					"password": fakePassword,
					"dbname":   "artex",
					"sslmode":  "disable",
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.json")
			b, err := json.Marshal(tc.cfg)
			if err != nil {
				t.Fatal("构造测试配置失败")
			}
			if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
				t.Fatal("写入测试配置失败")
			}

			t.Setenv("ARTEX_CONFIG", cfgPath)
			t.Setenv("ARTEX_PG_DSN", "")
			t.Setenv("ARTEX_PG_DSN_FILE", "")

			dsn, release, err := Setup("gatea")
			if release == nil {
				t.Fatal("Setup 出错时仍应返回非 nil 的 release")
			}
			release()
			if err == nil {
				t.Fatal("测试期 env 为空且存在配置文件时 Setup 必须被闸门拒绝")
			}
			if dsn != "" {
				t.Fatal("被拒时 Setup 必须返回空连接串")
			}
			msg := err.Error()
			if !strings.Contains(msg, "测试期禁止回落配置文件") {
				t.Fatal("错误文案未指出测试期禁止回落配置文件")
			}
			if !strings.Contains(msg, cfgPath) {
				t.Fatal("错误文案应指明配置路径（仅路径，不含 DSN）")
			}
			if strings.Contains(msg, fakePassword) || strings.Contains(msg, "postgres://") {
				t.Fatal("错误文案泄露了 DSN 原文或口令")
			}
		})
	}
}

// 纯函数级断言：只有 source 以「配置文件」开头才拒绝。
func TestRejectConfigFallback(t *testing.T) {
	cases := []struct {
		name   string
		source string
		reject bool
	}{
		{"env", "环境变量 ARTEX_PG_DSN", false},
		{"file", "文件 /tmp/x (读入后已删除)", false},
		{"config_dsn", "配置文件 /x/config.json (database.dsn)", true},
		{"config_fields", "配置文件 /x/config.json (database 字段)", true},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectConfigFallback(tc.source)
			if tc.reject && err == nil {
				t.Fatal("配置文件来源必须被拒绝")
			}
			if !tc.reject && err != nil {
				t.Fatal("非配置文件来源不应被拒绝")
			}
			if err != nil {
				if !strings.Contains(err.Error(), "ARTEX_PG_DSN") || !strings.Contains(err.Error(), "ARTEX_PG_DSN_FILE") {
					t.Fatal("拒绝文案应提示显式设置 ARTEX_PG_DSN 或 ARTEX_PG_DSN_FILE")
				}
			}
		})
	}
}

// 闸 B：即将被 DROP/CREATE 的派生库名必须带 artex_test_ 前缀。
func TestValidateDerivedDBName(t *testing.T) {
	cases := []struct {
		name   string
		dbName string
		ok     bool
	}{
		{"derived_x", "artex_test_x", true},
		{"derived_pkg", "artex_test_server", true},
		{"derived_empty_suffix", "artex_test_", true},
		{"bare_test_base", "artex_test", false},
		{"active_db", "artex", false},
		{"no_underscore", "artex_testing", false},
		{"case_sensitive", "ARTEX_TEST_X", false},
		{"prefixed_other", "other_artex_test_x", false},
		{"empty", "", false},
		{"postgres_maintenance", "postgres", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDerivedDBName(tc.dbName)
			if tc.ok && err != nil {
				t.Fatalf("派生库名 %q 应通过校验", tc.dbName)
			}
			if !tc.ok && err == nil {
				t.Fatalf("非派生库名 %q 必须被拒绝", tc.dbName)
			}
		})
	}
}
