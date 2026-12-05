package agent

// I-03 测试（agent 层）：planner【历史打法】块回调装配语义（nil/空串 = 不注入、
// 装配后带标题与 strategy_id 引用）；worker 系统提示含 KB 回写义务句。

import (
	"strings"
	"testing"
)

func TestPlannerKBContextBlock(t *testing.T) {
	p := NewPlanner(nil, "m", ".", nil, 100, 10)
	if got := p.kbContextBlock(1); got != "" {
		t.Fatalf("未装配回调不应注入: %q", got)
	}
	p.SetKBContextProvider(func(int64) string {
		return "1. [strategy_id=7] 注入测试打法：探测登录口（适用 svc/http，utility 0.80）"
	})
	got := p.kbContextBlock(1)
	if !strings.Contains(got, "历史打法") || !strings.Contains(got, "strategy_id=7") {
		t.Fatalf("装配后应渲染注入块（标题 + strategy_id 引用）: %q", got)
	}
	// 回调返回空串 = 不注入。
	p.SetKBContextProvider(func(int64) string { return "" })
	if got := p.kbContextBlock(1); got != "" {
		t.Fatalf("空串回调不应注入: %q", got)
	}
}

func TestWorkerSystemKBWriteBackDuty(t *testing.T) {
	stable, _ := workerSystem("", "", t.TempDir(), t.TempDir())
	if !strings.Contains(stable, "打法引用回写义务") {
		t.Fatal("worker 系统提示应含 KB 回写义务句")
	}
	if !strings.Contains(stable, "strategy_id=") || !strings.Contains(stable, "未采纳") {
		t.Fatal("义务句应写明 strategy_id 标注与未采纳义务")
	}
}
