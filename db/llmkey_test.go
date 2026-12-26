package db

import (
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// openTestDB 打开本包的派生测试库；连不上就跳过需要库的用例。
// db 包已有 TestMain，派生库连接串已由它设进 ARTEX_PG_DSN。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	dsn, _, err := DSN()
	if err != nil {
		t.Skipf("无派生测试库（%v）", err)
	}
	d, err := Open(dsn)
	if err != nil {
		t.Skipf("打开测试库失败: %v", err)
	}
	// DB-TESTPOOL-1：Open 会建运行池 + admin 池（各最多 32 空闲连接），
	// 不关闭会让 db.test 在几十个用例后耗尽 PG max_connections（53300），
	// 随后 schema 应用失败引发 42P01 雪崩。每个用例结束必须归还连接。
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// withMasterKey 给用例装一把临时主密钥。
func withMasterKey(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "master.key")
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 7)
	}
	if err := os.WriteFile(p, []byte(hex.EncodeToString(raw)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}

// 写进去的 key 不能以明文留在库里。
func TestSaveProfileEncryptsAPIKey(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)

	id, err := d.SaveProfile(&LLMProfile{
		Name: "enc-p1", Format: "openai", Model: "gpt-x", APIKey: "sk-plaintext-value",
	})
	if err != nil {
		t.Fatal(err)
	}
	var plain, cipherText string
	if err := d.QueryRow(`SELECT COALESCE(api_key,''), COALESCE(api_key_cipher,'') FROM llm_profiles WHERE id=$1`, id).
		Scan(&plain, &cipherText); err != nil {
		t.Fatal(err)
	}
	if plain != "" {
		t.Fatalf("api_key 列不应留明文，得到 %q", plain)
	}
	if cipherText == "" {
		t.Fatal("api_key_cipher 列为空")
	}
	if cipherText == "sk-plaintext-value" {
		t.Fatal("密文等于明文")
	}

	// 读回来必须能用
	got, err := d.ProfileByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKey != "sk-plaintext-value" {
		t.Fatalf("读回的 key 不对: %q", got.APIKey)
	}
}

// 改名后密文仍要解得开（AAD 绑行名，改名必须重加密）。
func TestSaveProfileRenameReencryptsKey(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)

	id, err := d.SaveProfile(&LLMProfile{
		Name: "rename-p1", Format: "openai", Model: "gpt-x", APIKey: "sk-rename-value",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 只改名字、不带 key（保留原 key）
	if _, err := d.SaveProfile(&LLMProfile{
		ID: id, Name: "rename-p2", Format: "openai", Model: "gpt-x",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := d.ProfileByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKey != "sk-rename-value" {
		t.Fatalf("改名后读回的 key 不对: %q", got.APIKey)
	}
}

// 历史明文行必须在迁移后不再以明文留在库里。
func TestMigrateLLMProfileKeys(t *testing.T) {
	d := openTestDB(t)
	withMasterKey(t)

	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_profiles WHERE name='legacy-p1'`)
	})
	// 共享派生库中其它用例可能遗留明文行；先量基线再断言「基线 + 本用例 1 行」，
	// 并核验迁移后全表零明文——语义比硬编码 n==1 更强且顺序无关。
	const plainFilter = `FROM llm_profiles WHERE COALESCE(api_key,'') <> '' AND COALESCE(api_key_cipher,'') = ''`
	var beforePlain int
	if err := d.QueryRow(`SELECT count(*) ` + plainFilter).Scan(&beforePlain); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO llm_profiles(name,format,model,api_key) VALUES ('legacy-p1','openai','m','sk-legacy-plain')`); err != nil {
		t.Fatal(err)
	}
	n, err := d.MigrateLLMProfileKeys()
	if err != nil {
		t.Fatal(err)
	}
	if n != beforePlain+1 {
		t.Fatalf("应迁移 %d 行（基线 %d + 本用例 1 行），得到 %d", beforePlain+1, beforePlain, n)
	}
	var remainPlain int
	if err := d.QueryRow(`SELECT count(*) ` + plainFilter).Scan(&remainPlain); err != nil || remainPlain != 0 {
		t.Fatalf("迁移后仍有明文行: n=%d err=%v", remainPlain, err)
	}
	var plain, cipherText string
	if err := d.QueryRow(`SELECT COALESCE(api_key,''), COALESCE(api_key_cipher,'') FROM llm_profiles WHERE name='legacy-p1'`).
		Scan(&plain, &cipherText); err != nil {
		t.Fatal(err)
	}
	if plain != "" {
		t.Fatalf("迁移后仍有明文: %q", plain)
	}
	if cipherText == "" {
		t.Fatal("迁移后没有密文")
	}
}

// 没有主密钥时不迁移、不报错：既有部署不能因为这次加固起不来。
func TestMigrateLLMProfileKeysWithoutKey(t *testing.T) {
	d := openTestDB(t)
	t.Setenv("ARTEX_MASTER_KEY_FILE", "")
	n, err := d.MigrateLLMProfileKeys()
	if err != nil {
		t.Fatalf("未配主密钥不应报错: %v", err)
	}
	if n != 0 {
		t.Fatalf("未配主密钥不应迁移，得到 %d", n)
	}
}

// 没配主密钥时，行为与加固前一致：key 仍明文落库，且能读回。
func TestSaveProfileWithoutMasterKeyKeepsPlaintext(t *testing.T) {
	d := openTestDB(t)
	t.Setenv("ARTEX_MASTER_KEY_FILE", "")

	// 明文行不清理会残留到 TestMigrateLLMProfileKeys（全表迁移断言恰 1 行），
	// 引发全包顺序敏感的假失败。
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_profiles WHERE name='plain-p1'`)
	})
	id, err := d.SaveProfile(&LLMProfile{
		Name: "plain-p1", Format: "openai", Model: "gpt-x", APIKey: "sk-plain-ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.ProfileByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKey != "sk-plain-ok" {
		t.Fatalf("读回的 key 不对: %q", got.APIKey)
	}
}

var _ = sql.ErrNoRows
