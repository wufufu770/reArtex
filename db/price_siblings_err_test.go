package db

// PRICE-ERR-SIBLINGS-1：成本归因与 token intel 读价失败不得降级为 0 成本。

import (
	"database/sql"
	"testing"
)

func TestPriceSiblingReadersFailLoudlyOnDBError(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	d := &DB{DB: raw}
	if rows, missing, err := d.attributionRows("1", false); err == nil {
		t.Fatalf("attributionRows 应报错，不得返回 0 成本: rows=%v missing=%v", rows, missing)
	}
	if res, err := d.UsageByModelTop(5); err == nil {
		t.Fatalf("UsageByModelTop 应报错，不得返回 0 成本: %+v", res)
	}
}
