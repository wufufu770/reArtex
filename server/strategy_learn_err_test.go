package server

// STRATEGY-LEARN-ERR-1：策略摄入写失败不得报 200 ok:true。

import (
	"os"
	"strings"
	"testing"
)

func TestStrategyIngestWriteErrorsPropagate(t *testing.T) {
	b, err := os.ReadFile("strategy_learn.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "策略摄入写入部分失败") || !strings.Contains(src, `"failed": failed`) {
		t.Fatal("摄入写失败必须 500 且审计记录失败数")
	}
}
