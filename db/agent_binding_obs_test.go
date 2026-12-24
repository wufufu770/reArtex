package db

// AGENT-BINDING-OBS-1：绑定计数查询失败必须带表名上下文（含底层 SQLSTATE），
// 不再把裸 42P01 抛给上层后静默显示全 0。

import (
	"database/sql"
	"strings"
	"testing"
)

func TestAgentBindingCountsErrorNamesFailingTable(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	d := &DB{DB: raw}

	_, _, _, err = d.AgentBindingCounts()
	if err == nil {
		t.Fatal("连接已关闭时应报错")
	}
	if !strings.Contains(err.Error(), "MCP 绑定计数") {
		t.Fatalf("错误应点名失败的查询（MCP 绑定计数），实际: %v", err)
	}
}
