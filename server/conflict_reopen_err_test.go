package server

// CONFLICT-REOPEN-ERR-1：冲突重开的压制意图释放错误不得被吞成 ok:true。

import (
	"os"
	"strings"
	"testing"
)

func TestConflictReopenReleaseErrorsPropagate(t *testing.T) {
	b, err := os.ReadFile("intent_arbitration_api.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "_ = pg.ReleaseIntentForArbitration") {
		t.Fatal("压制意图释放错误不得静默吞掉")
	}
	if !strings.Contains(src, "冲突已重开但压制意图释放失败") {
		t.Fatal("释放失败必须 500 带落点")
	}
}
