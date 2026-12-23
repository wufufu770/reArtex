package sod

// RETEST-SOD-1（0.18.110）：复测工具登记为任务内写。
// 独立新文件，不改既有测试。

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

func TestRetestTaskInternalToolsClassified(t *testing.T) {
	for _, name := range []string{"get_finding_retest_context", "record_finding_retest_result"} {
		if !TaskInternalWrite(name) {
			t.Fatalf("%s 应登记为任务内写", name)
		}
		// 仍进链（不是 NotGatedTools 放行清单）。
		if !GatedTool(name) {
			t.Fatalf("%s 仍应进 SoD 链（GatedTool=true）", name)
		}
	}
	// 精确查表：相近名不得被顺带豁免。
	for _, name := range []string{"get_finding_retest", "record_finding_retest", "record_finding_retest_results"} {
		if TaskInternalWrite(name) {
			t.Fatalf("%s 不应被登记", name)
		}
	}
	// deferred 形态按内层名判定。
	payload := []byte(`{"tool_name":"record_finding_retest_result","params":{}}`)
	if got := deferredInnerName("ExecuteExtraTool", payload); got != "record_finding_retest_result" {
		t.Fatalf("内层名解包失败: %s", got)
	}
	if !TaskInternalWrite(deferredInnerName("ExecuteExtraTool", payload)) {
		t.Fatal("deferred 内层复测工具应视为任务内写")
	}
}

func TestMergedVerdictRetestTaskInternalPass(t *testing.T) {
	adj := func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error) {
		t.Fatal("任务内写不应送 auditor")
		return AuditorVerdict{}, nil
	}
	c := mergedHarness(t, sodpolicy.MergedGateEnforce, nil, adj, map[string]int{})
	for _, tc := range []struct{ name, body string }{
		{"get_finding_retest_context", `{}`},
		{"record_finding_retest_result", `{"verdict":"fixed","summary":"s","evidence":"GET http://example.com/x"}`},
	} {
		d := c.mergedVerdict(context.Background(), chainCallFor(19, tc.name, tc.body), tc.name)
		if d.kind != "gate" || d.gateIn.ScopePassReason != "task_internal_write" || d.markers["bypassed_normalizer"] != "true" {
			t.Fatalf("%s: kind=%s reason=%q markers=%v", tc.name, d.kind, d.gateIn.ScopePassReason, d.markers)
		}
	}

	// 反向控制：未登记的工具不被豁免。空载荷 ⇒ 分类器无种类 ⇒ 必须进 auditor 路由。
	sent := false
	c2 := mergedHarness(t, sodpolicy.MergedGateEnforce, nil, func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error) {
		sent = true
		return AuditorVerdict{}, nil
	}, map[string]int{})
	d := c2.mergedVerdict(context.Background(), chainCallFor(19, "Bash", ""), "Bash")
	if d.markers["bypassed_normalizer"] == "true" {
		t.Fatal("非任务内工具不得带 bypassed_normalizer")
	}
	if !sent {
		t.Fatal("非任务内工具应走 auditor 路由")
	}
}
