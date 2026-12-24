package server

// ARB-RESOLVE-ERR-1：仲裁落笔读冲突对/压制败方失败必须中止并回滚，不谎报完成。

import (
	"os"
	"strings"
	"testing"
)

func TestArbiterResolveErrorsPropagate(t *testing.T) {
	b, err := os.ReadFile("intent_arbitration.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "读取冲突意图对失败（仲裁已中止）") ||
		!strings.Contains(src, "败方意图 %d 压制失败（已回滚仲裁裁决）") {
		t.Fatal("仲裁冲突对读取与败方压制失败必须上抛并回滚")
	}
	if strings.Contains(src, `log.Printf("[arbitration] 败方意图压制失败 conflict=%d loser=%d: %v", conflictID`) {
		t.Fatal("arbiter_resolve 路径不得再吞掉压制失败")
	}
}
