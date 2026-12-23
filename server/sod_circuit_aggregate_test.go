package server

// SOD-LATENCY-1（0.18.127）：sodCircuitList 不得再逐行回查数据库（N+1 回归钉）。
// 参考 auditor_retry_test.go 的源码扫描风格；独立新文件。

import (
	"os"
	"strings"
	"testing"
)

func TestSodCircuitListHasNoPerRowQuery(t *testing.T) {
	raw, err := os.ReadFile("sod_api.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "func (s *Server) sodCircuitList")
	if start < 0 {
		t.Fatal("sodCircuitList 不存在")
	}
	end := strings.Index(src[start:], "\n}\n")
	if end < 0 {
		t.Fatal("找不到函数结尾")
	}
	body := src[start : start+end]
	if strings.Contains(body, "pg.ToolCircuitState(") {
		t.Fatal("sodCircuitList 不得逐行调用 ToolCircuitState（O(N) 次查询）；应使用 EffectiveToolCircuitState 对已取行做读时折算")
	}
	if !strings.Contains(body, "EffectiveToolCircuitState(") {
		t.Fatal("sodCircuitList 应使用读时折算纯函数")
	}
	if !strings.Contains(body, "QueryContext(") {
		t.Fatal("查询必须带 context（客户端断开应取消）")
	}
}
