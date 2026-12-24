package server

// BIZ-STOP-STATS-ERR-1：偏锋 stop_reason 分布读失败不得降级成空字典 {}。

import (
	"os"
	"strings"
	"testing"
)

func TestBizStopStatsErrorsPropagate(t *testing.T) {
	b, err := os.ReadFile("biz_api.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "读取偏锋 stop 统计失败") ||
		!strings.Contains(src, "扫描偏锋 stop 统计失败") ||
		!strings.Contains(src, "遍历偏锋 stop 统计失败") {
		t.Fatal("stop_stats 的 Query/Scan/rows.Err 必须上抛，不得静默降级成 {}")
	}
}
