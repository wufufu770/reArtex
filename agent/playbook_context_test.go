package agent

// I-02 planner 注入点测试：playbookContext 回调未装配 = 不注入；装配后块带标题。

import (
	"strings"
	"testing"
)

func TestPlannerPlaybookContextBlock(t *testing.T) {
	p := NewPlanner(nil, "m", ".", nil, 100, 10)
	if got := p.playbookContextBlock(1); got != "" {
		t.Fatalf("未装配回调不应注入: %q", got)
	}
	p.SetPlaybookContextProvider(func(int64) string { return "1. [playbook_id=9][critical] RCE：攻击链=…" })
	got := p.playbookContextBlock(1)
	if !strings.Contains(got, "历史攻击链先例") || !strings.Contains(got, "playbook_id=9") {
		t.Fatalf("装配后应渲染注入块: %q", got)
	}
	// 回调返回空串 = 不注入。
	p.SetPlaybookContextProvider(func(int64) string { return "" })
	if got := p.playbookContextBlock(1); got != "" {
		t.Fatalf("空串回调不应注入: %q", got)
	}
}
