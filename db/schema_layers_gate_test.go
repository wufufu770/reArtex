package db

import (
	"context"
	"database/sql"
	"testing"
)

// 卡21 回归：全量 DDL 层的目录指纹闸。
//
// 为什么需要它：指纹 SQL 一旦算失败（类型歧义、权限、拼写），Open 会静默退回
// 全量重放——闸等于没装，而所有既有测试照样绿（它们只关心「列被补回来了」，
// 不关心是不是重放换来的）。本文件把两条判据直接钉住：
//  1. 指纹必须**算得出来**（算不出来即闸静默失效）；
//  2. 目录漂移（建表 / 丢列 / 建索引 / 丢索引）必须**改变指纹**（否则自愈契约
//     会被闸吃掉）。
//
// 共享库卫生：临时对象一律用 zzfpg 前缀，t.Cleanup 里删干净；本测试只会让后续
// Open 多跑一次全量重放（幂等），不改变任何既有断言。

func zzfpgFingerprint(t *testing.T, dsn string) string {
	t.Helper()
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("开连接: %v", err)
	}
	defer sqlDB.Close()
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("取连接: %v", err)
	}
	defer conn.Close()
	fp, err := schemaCatalogFingerprint(context.Background(), conn)
	if err != nil {
		t.Fatalf("目录指纹必须算得出来——算不出来时 Open 会静默退回全量重放，闸等于没装: %v", err)
	}
	if fp == "" {
		t.Fatal("目录指纹不得为空串")
	}
	return fp
}

// TestSchemaCatalogFingerprintComputable 钉住「指纹算得出来且稳定」。
func TestSchemaCatalogFingerprintComputable(t *testing.T) {
	dsn := testDSN(t)
	d, err := Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	d.Close()

	fp1 := zzfpgFingerprint(t, dsn)
	fp2 := zzfpgFingerprint(t, dsn)
	if fp1 != fp2 {
		t.Fatalf("目录未变时指纹必须稳定: %s != %s", fp1, fp2)
	}
}

// TestSchemaCatalogFingerprintDetectsDrift 钉住「漂移必被检出」：建表、丢列、
// 建索引、丢索引四种漂移都必须让指纹变化，否则 schemaLayersApplied 闸会吃掉
// 自愈契约（db/auto_migration_acceptance_test.go 依赖「丢列后下一个 Open 把列
// 补回来」）。
func TestSchemaCatalogFingerprintDetectsDrift(t *testing.T) {
	dsn := testDSN(t)
	d, err := Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	base := zzfpgFingerprint(t, dsn)

	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS zzfpg_drift (id int primary key, note text)`); err != nil {
		t.Fatalf("建临时表: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DROP TABLE IF EXISTS zzfpg_drift`) })
	afterCreate := zzfpgFingerprint(t, dsn)
	if afterCreate == base {
		t.Fatal("新建表必须改变目录指纹（否则漂移检不出 ⇒ 闸会吃掉自愈契约）")
	}

	if _, err := d.Exec(`ALTER TABLE zzfpg_drift DROP COLUMN IF EXISTS note`); err != nil {
		t.Fatalf("丢列: %v", err)
	}
	afterDropCol := zzfpgFingerprint(t, dsn)
	if afterDropCol == afterCreate {
		t.Fatal("丢列必须改变目录指纹（自愈契约的最小判据）")
	}

	if _, err := d.Exec(`CREATE INDEX IF NOT EXISTS zzfpg_drift_idx ON zzfpg_drift (id)`); err != nil {
		t.Fatalf("建索引: %v", err)
	}
	afterIdx := zzfpgFingerprint(t, dsn)
	if afterIdx == afterDropCol {
		t.Fatal("建索引必须改变目录指纹")
	}
	if _, err := d.Exec(`DROP INDEX IF EXISTS zzfpg_drift_idx`); err != nil {
		t.Fatalf("丢索引: %v", err)
	}
	afterDropIdx := zzfpgFingerprint(t, dsn)
	if afterDropIdx == afterIdx {
		t.Fatal("丢索引必须改变目录指纹")
	}
	if afterDropIdx != afterDropCol {
		t.Fatalf("删掉索引后指纹应回到丢列后的值: %s != %s", afterDropIdx, afterDropCol)
	}

	if _, err := d.Exec(`DROP TABLE IF EXISTS zzfpg_drift`); err != nil {
		t.Fatalf("删临时表: %v", err)
	}
	if got := zzfpgFingerprint(t, dsn); got != base {
		t.Fatalf("临时对象清理后指纹应回到基线: %s != %s", got, base)
	}
}
