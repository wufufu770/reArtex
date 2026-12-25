package agent

// STALL-LINT-ERRSTREAK-1：工具连续失败（不同参数）确定性冻结，阻断烧 token 循环。

import (
	"fmt"
	"strings"
	"testing"
)

func TestIdleStopErrorStreakHaltsAndResetsOnSuccess(t *testing.T) {
	s := NewIdleStop()
	for i := 0; i < errorStreakHaltCalls-1; i++ {
		s.ObserveResult("Bash", []byte(fmt.Sprintf(`{"command":"try-%d"}`, i)), true)
	}
	if s.Frozen() {
		t.Fatal("未达阈值不应冻结")
	}
	// 成功一次即清零连击（允许恢复中的任务继续）。
	s.ObserveResult("Bash", []byte(`{"command":"ok"}`), false)
	for i := 0; i < errorStreakHaltCalls-1; i++ {
		s.ObserveResult("Bash", []byte(fmt.Sprintf(`{"command":"try-%d"}`, i)), true)
	}
	if s.Frozen() {
		t.Fatal("清零后未达阈值不应冻结")
	}
	s.ObserveResult("Bash", []byte(`{"command":"last"}`), true)
	if !s.Frozen() {
		t.Fatal("连续错误达阈值必须冻结")
	}
	blocked, msg := s.ObserveCall()
	if !blocked || !strings.Contains(msg, "返回错误") {
		t.Fatalf("冻结文案应点名错误连击: blocked=%v msg=%q", blocked, msg)
	}
}
