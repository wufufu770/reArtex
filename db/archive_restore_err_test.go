package db

// ARCHIVE-RESTORE-ERR-1：rowExists / liveTaskExists 的 SQL 错误必须上抛，
// 不得吞成 exists=false 导致还原静默丢弃关联。

import (
	"database/sql"
	"strings"
	"testing"
)

func TestArchiveExistsHelpersPropagateSQLErrors(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	tx, err := raw.Begin()
	if err != nil {
		t.Skipf("无法开启事务: %v", err)
	}
	// 回滚后 tx 已失效 ⇒ QueryRow 返回 sql.ErrTxDone；函数必须上抛而非吞成 false。
	_ = tx.Rollback()
	if _, e := rowExists(tx, "companies", 1); e == nil || !strings.Contains(e.Error(), "检查 companies 行 1") {
		t.Fatalf("rowExists 应带落点返回错误，实际 %v", e)
	}
	if _, e := liveTaskExists(tx, 1); e == nil || !strings.Contains(e.Error(), "检查存活任务 1") {
		t.Fatalf("liveTaskExists 应带落点返回错误，实际 %v", e)
	}
}
