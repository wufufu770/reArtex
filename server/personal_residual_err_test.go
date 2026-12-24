package server

// PERSONAL-RESIDUAL-ERR-1：个人 API 剩余三个 helper 的 SQL 失败必须上抛。

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestPersonalResidualHelpersFailLoudly(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	closed := &db.DB{DB: raw}

	if _, err := personalProjectAgg(closed, 1, time.Now()); err == nil {
		t.Fatal("personalProjectAgg 不得吞错返回 0 活动")
	}
	if _, err := listAllDelegationsFiltered(closed, 0); err == nil {
		t.Fatal("listAllDelegationsFiltered 不得吞错返回空列表（唯一性检查会 fail-open）")
	}
	if _, _, err := delegationTaskSnapshot(closed, 1); err == nil {
		t.Fatal("delegationTaskSnapshot 不得吞错返回空任务")
	}
}
