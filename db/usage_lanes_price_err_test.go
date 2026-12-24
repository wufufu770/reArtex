package db

// USAGE-LANES-PRICE-ERR-1：UsageLanesByWindow 读价失败不得降级为 0 成本。

import (
	"database/sql"
	"testing"
)

func TestUsageLanesByWindowFailsOnDBError(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	d := &DB{DB: raw}
	if lanes, missing, err := d.UsageLanesByWindow(0); err == nil {
		t.Fatalf("DB 不可用时应报错，不得返回 0 成本伪结果: lanes=%v missing=%v", lanes, missing)
	}
}
