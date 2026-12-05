package agent

// J-01（0.15.219）planner 的 Owner 偏好回调块：未装配=nil 守卫、provider 空串
// 不注入、有值成块（与 strategyContext/playbook/kb 同款装配形态）。

import (
	"strings"
	"testing"
)

func TestPlannerOwnerContextBlock(t *testing.T) {
	p := NewPlanner(nil, "fixture", t.TempDir(), nil, 0, 0)
	if got := p.ownerContextBlock(1); got != "" {
		t.Fatalf("未装配回调应返回空串: %q", got)
	}
	p.SetOwnerContextProvider(func(int64) string { return "  " })
	if got := p.ownerContextBlock(1); got != "" {
		t.Fatalf("provider 空白串应返回空串: %q", got)
	}
	p.SetOwnerContextProvider(func(int64) string { return "【Owner 偏好（宿主注入，只读）】report_language=zh" })
	got := p.ownerContextBlock(1)
	if !strings.Contains(got, "Owner 偏好") || !strings.HasPrefix(got, "\n\n") {
		t.Fatalf("provider 有值应成注入块（\\n\n 前缀）: %q", got)
	}
}
