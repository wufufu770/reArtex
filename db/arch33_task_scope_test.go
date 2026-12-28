package db

// ARCH-3.3 createTask 强制 scope 红→绿断言（db 层归一化）：
// NormalizeTaskCompanyIDs 空输入不再 return nil,nil 静默通过。

import (
	"errors"
	"testing"
)

func TestArch33NormalizeTaskCompanyIDsRejectsEmptyScope(t *testing.T) {
	if got, err := NormalizeTaskCompanyIDs(nil); err == nil {
		t.Fatalf("空 scope 必须报错，不得静默返回 nil,nil（got=%v）", got)
	} else if !errors.Is(err, ErrTaskCompanyIDsInvalid) {
		t.Fatalf("空 scope 错误应归入 ErrTaskCompanyIDsInvalid 家族: %v", err)
	}
	if got, err := NormalizeTaskCompanyIDs([]int64{}); err == nil {
		t.Fatalf("空切片 scope 必须报错（got=%v）", got)
	}
}
