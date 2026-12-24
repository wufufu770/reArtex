package db

// RUN-METRICS-ERR-1：RunMetricsSnapshot 的 SQL 错误必须上抛，不得返回 200 伪 0 快照。

import (
	"database/sql"
	"testing"
)

func TestRunMetricsSnapshotFailsLoudlyOnDBError(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	d := &DB{DB: raw}
	if snap, err := d.RunMetricsSnapshot(1); err == nil {
		t.Fatalf("DB 不可用时应报错，不得返回伪 0 快照: %+v", snap)
	}
}
