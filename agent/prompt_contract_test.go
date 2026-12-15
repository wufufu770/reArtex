package agent

import (
	"strings"
	"testing"
)

// 本文件钉住 planner 提示词与工具描述和实现契约的对齐（0.18.53）：
// 不再列出不存在的字段/工具、不再指示 planner 调不可用工具、并把已存在但
// 此前未告知的态势字段（冷区 / hints / related_tasks / coverage null 口径）
// 写进模型可见文本。改动任一文案请同步核对实现。
func TestPlannerPromptContractAligned(t *testing.T) {
	tmpl := plannerDefaultTmpl
	mustNot := []string{
		"sites_without_endpoints",
		"资产计数",
		"asset_neighbors",
		"派生自某上游意图",
		"record_fact",
		"采信前先 node_detail(id) 看 evidence",
		"q 搜索、type/company_id/task_id 过滤",
	}
	for _, s := range mustNot {
		if strings.Contains(tmpl, s) {
			t.Errorf("planner 提示词仍含陈旧/必然失败的契约 %q", s)
		}
	}
	must := []string{
		"cold_digests_more",
		"body_truncated",
		"body_full_via",
		"expand_digest(id)",
		"hints（人类/主 agent 的战略提示）",
		"text_truncated",
		"traffic_refs_truncated",
		"related_tasks（直接来源任务的只读继承视图）",
		"summary_truncated:true",
		"coverage.pct=null",
		"只能填已存在的 fact/finding 节点 id",
		"state=verified/refuted",
	}
	for _, s := range must {
		if !strings.Contains(tmpl, s) {
			t.Errorf("planner 提示词缺少契约说明 %q", s)
		}
	}
}

func TestToolDescriptionsContractAligned(t *testing.T) {
	ts := NewToolSet(nil, "planner")
	desc := map[string]string{}
	for _, tl := range ts.PlannerTools() {
		desc[tl.Name()] = tl.Description()
	}
	cases := []struct{ tool, banned, want string }{
		{"graph_overview", "资产计数", "cold_digests"},
		{"graph_overview", "无接口的站点", "related_tasks"},
		{"graph_overview", "无接口的站点", "pct=null"},
		{"list_findings", "【确认漏洞】", "不过滤验证态"},
		{"list_facts", "摘要过长会截断", "summary_truncated:true"},
		{"node_detail", "asset_neighbors", "list_assets"},
		{"expand_digest", "返回它折叠的成员紧凑列表", "完整正文"},
	}
	for _, c := range cases {
		d, ok := desc[c.tool]
		if !ok {
			t.Errorf("planner 工具面缺少 %s", c.tool)
			continue
		}
		if strings.Contains(d, c.banned) {
			t.Errorf("%s 描述仍含陈旧契约 %q: %s", c.tool, c.banned, d)
		}
		if !strings.Contains(d, c.want) {
			t.Errorf("%s 描述缺少契约说明 %q: %s", c.tool, c.want, d)
		}
	}
}
