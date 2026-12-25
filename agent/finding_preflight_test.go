package agent

// PREFLIGHT-FINDING-1：只读预检与 report_finding 门同判据、零指标副作用。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"
)

func runPreflight(t *testing.T, ts *ToolSet, payload map[string]any) findingPreflightOutput {
	t.Helper()
	in, _ := json.Marshal(payload)
	c := ts.findingPreflight()
	if !c.IsReadOnly(in) || !c.IsConcurrencySafe(in) {
		t.Fatal("预检必须只读且并发安全")
	}
	res, err := c.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out findingPreflightOutput
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("预检输出非 JSON: %v", err)
	}
	return out
}

func TestFindingPreflightMatchesGateWithoutMetrics(t *testing.T) {
	ts := NewToolSet(nil, "")
	before := GateMetricsSnapshot()
	good := map[string]any{
		"evidence":  `执行身份：普通用户 user_b。GET /api/order/42 返回他人订单详情，HTTP/1.1 200 {"owner":"user_a"}`,
		"name":      "OA系统-/api/order-越权查询",
		"summary":   "普通用户可读取他人订单详情",
		"vulnclass": "越权",
		"severity":  "high",
	}
	out := runPreflight(t, ts, good)
	if !out.Pass {
		t.Fatalf("合法上报应通过预检: %+v", out)
	}
	bad := map[string]any{
		"evidence":  `short`,
		"name":      "高危漏洞",
		"summary":   "未验证",
		"vulnclass": "SQL注入",
		"severity":  "critical",
	}
	out = runPreflight(t, ts, bad)
	if out.Pass || out.Warning == "" {
		t.Fatalf("违规上报应拦截并带命名告警: %+v", out)
	}
	codes := map[string]bool{}
	for _, c := range out.Checks {
		codes[c.Code] = true
	}
	for _, want := range []string{"severity_invalid", "evidence_too_short", "self_negation", "name_invalid"} {
		if !codes[want] {
			t.Fatalf("缺检查项 %s: %+v", want, out.Checks)
		}
	}
	after := GateMetricsSnapshot()
	if len(before) != len(after) {
		t.Fatal("只读预检不得改变任何闸门指标")
	}
	for _, m := range before {
		for _, n := range after {
			if m.Gate == n.Gate && m.Action == n.Action && m.Value != n.Value {
				t.Fatalf("预检污染指标 %s/%s: %d→%d", m.Gate, m.Action, m.Value, n.Value)
			}
		}
	}
	if name := ts.findingPreflight().Name(); name != "finding_preflight" {
		t.Fatalf("工具名不符: %s", name)
	}
	if !strings.Contains(ts.findingPreflight().Description(), "只读预检") {
		t.Fatal("工具描述应标明只读")
	}
	var _ tool.CoreTool = ts.findingPreflight()
}

func TestFindingPreflightReproductionReadOnly(t *testing.T) {
	ts := NewToolSet(nil, "")
	before := GateMetricsSnapshot()
	good := map[string]any{
		"evidence":  `执行身份：普通用户 user_b。GET /api/order/42 返回他人订单详情，HTTP/1.1 200 {"owner":"user_a"}`,
		"name":      "OA系统-/api/order-越权查询",
		"summary":   "普通用户可读取他人订单详情",
		"vulnclass": "越权",
		"severity":  "high",
	}
	base := runPreflight(t, ts, good)
	if !base.Pass {
		t.Fatalf("缺省 reproduction 也应通过: %+v", base)
	}
	for _, c := range base.Checks {
		if c.Name == "reproduction" {
			t.Fatal("未传 reproduction 时不应产生该检查项")
		}
	}
	withRepro := map[string]any{}
	for k, v := range good {
		withRepro[k] = v
	}
	withRepro["reproduction"] = map[string]any{
		"entry_point": "https://target/login",
		"steps":       []map[string]any{{"request": "GET /api/order/42 HTTP/1.1\r\nHost: target\r\n\r\n", "proves": "越权"}},
	}
	out := runPreflight(t, ts, withRepro)
	if !out.Pass {
		t.Fatalf("合法 reproduction 应通过: %+v", out)
	}
	found := false
	for _, c := range out.Checks {
		if c.Name == "reproduction" && c.Pass {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺 reproduction 通过项: %+v", out.Checks)
	}
	bad := map[string]any{}
	for k, v := range good {
		bad[k] = v
	}
	bad["reproduction"] = map[string]any{"steps": []any{}, "bogus": 1}
	out = runPreflight(t, ts, bad)
	if out.Pass {
		t.Fatalf("非法 reproduction 应拦截: %+v", out)
	}
	found = false
	for _, c := range out.Checks {
		if c.Code == "reproduction_invalid" {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺 reproduction_invalid 检查项: %+v", out.Checks)
	}
	after := GateMetricsSnapshot()
	if len(before) != len(after) {
		t.Fatal("预检 reproduction 不得改变任何闸门指标")
	}
	for _, m := range before {
		for _, n := range after {
			if m.Gate == n.Gate && m.Action == n.Action && m.Value != n.Value {
				t.Fatalf("预检污染指标 %s/%s: %d→%d", m.Gate, m.Action, m.Value, n.Value)
			}
		}
	}
}
