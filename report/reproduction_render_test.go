package report

// RC-4 纯函数单测：reproduction 确定性直通、手工 report 不覆盖、
// .http 相对路径与步骤号、evidence_version/report_stale 保留。零 DB。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

const reproFixture = `{
	"entry_point": "POST /api/order/42",
	"prerequisites": ["已登录普通用户 A", "存在他人的订单 42"],
	"steps": [
		{
			"request": "GET /api/order/42 HTTP/1.1\r\nHost: target.local\r\n\r\n",
			"response": "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"owner\":\"B\"}",
			"expected": "返回订单 42",
			"proves": "A 可读 B 的订单"
		},
		{
			"request": "PUT /api/order/42 HTTP/1.1\r\nHost: target.local\r\n\r\n{\"owner\":\"A\"}",
			"response": "HTTP/1.1 200 OK\r\n\r\n{\"updated\":true}",
			"expected": "修改成功",
			"proves": "A 可改写 B 的订单"
		}
	],
	"provenance": "reporter 确定性复现"
}`

func reproFindingFixture() *db.DBFinding {
	return &db.DBFinding{
		ID: 7, VulnClass: "idor", Name: "订单越权", Severity: "high", Status: "confirmed",
		Summary: "A 号会话可读写 B 号订单", Evidence: "GET /api/order/42 → 200",
		Reproduction:    json.RawMessage(reproFixture),
		EvidenceVersion: 3, ReportEvidenceVersion: 2,
		TrafficBindings: []db.FindingTrafficBinding{
			{ID: 11, StepIndex: 1, Role: "proof", Snapshot: db.TrafficEvidenceSnapshot{Method: "GET", URL: "http://target.local/api/order/42", Status: 200}},
			{ID: 12, StepIndex: 2, Role: "verification", Snapshot: db.TrafficEvidenceSnapshot{Method: "PUT", URL: "http://target.local/api/order/42", Status: 200}},
		},
	}
}

func TestReproductionMarkdownPassthrough(t *testing.T) {
	f := reproFindingFixture()
	md := ReproductionMarkdown(f.ID, f.Reproduction, ReproductionBindingIDs(f))
	for _, want := range []string{
		"## 复现过程", "**入口点**：POST /api/order/42", "**前置条件**：",
		"1. 已登录普通用户 A", "2. 存在他人的订单 42",
		"### 步骤 1", "### 步骤 2",
		"**预期**：返回订单 42", "**证明**：A 可读 B 的订单",
		"**预期**：修改成功", "**证明**：A 可改写 B 的订单",
		"GET /api/order/42 HTTP/1.1", "Host: target.local", `{"owner":"B"}`,
		"PUT /api/order/42 HTTP/1.1", `{"owner":"A"}`,
		"`evidence/7/11/request.http`", "(evidence/7/11/request.http)",
		"(evidence/7/12/response.http)", "(evidence/7/11/replay.http)",
		"**来源**：reporter 确定性复现",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("ReproductionMarkdown 缺少 %q:\n%s", want, md)
		}
	}
	// 仅将 CRLF 归一化为 LF，其余报文内容逐字保留。
	if !strings.Contains(md, "HTTP/1.1 200 OK\nContent-Type: application/json\n\n{\"owner\":\"B\"}") {
		t.Fatal("响应头/正文未按逐字内容渲染")
	}
}

func TestReproductionExportEmptyManualReport(t *testing.T) {
	f := reproFindingFixture()
	f.Report = ""
	now := time.Unix(0, 0).UTC()
	single := SingleFindingMarkdown(f, now)
	summary := FindingsMarkdown([]*db.DBFinding{f}, now)
	for name, md := range map[string]string{"single": single, "summary": summary} {
		for _, want := range []string{
			"## 复现过程", "### 步骤 1", "### 步骤 2",
			"GET /api/order/42 HTTP/1.1", `{"owner":"B"}`,
			"PUT /api/order/42 HTTP/1.1", `{"owner":"A"}`,
			"evidence/7/11/request.http",
			"步骤 1 · 证据 #11", "步骤 2 · 证据 #12",
			"证据版本：3；绑定数量：2。",
		} {
			if !strings.Contains(md, want) {
				t.Fatalf("%s 导出缺少 %q:\n%s", name, want, md)
			}
		}
	}
	if strings.Contains(single, "## 详细报告") {
		t.Fatal("手工报告为空时不应凭空产出详细报告段")
	}
}

func TestReproductionExportDoesNotOverwriteManualReport(t *testing.T) {
	f := reproFindingFixture()
	f.Report = "## 手工结论\n\n参数化查询可修复；证据 #11 已人工核对。"
	md := SingleFindingMarkdown(f, time.Unix(0, 0).UTC())
	iRepro, iManual := strings.Index(md, "## 复现过程"), strings.Index(md, "## 详细报告")
	if iRepro < 0 || iManual < 0 || iRepro > iManual {
		t.Fatalf("reproduction 段与手工 report 段须并列且保留顺序: repro=%d manual=%d\n%s", iRepro, iManual, md)
	}
	if !strings.Contains(md, "## 手工结论\n\n参数化查询可修复；证据 #11 已人工核对。") {
		t.Fatal("已有手工 report 被覆盖或改写")
	}
	if !strings.Contains(md, "A 可改写 B 的订单") {
		t.Fatal("reproduction 段丢失")
	}
	if !strings.Contains(md, "证据已变更，详细报告待更新。") {
		t.Fatal("report_stale 警示丢失")
	}
}

func TestReproductionMarkdownEmptyInvalidAndBindingPriority(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage(""), json.RawMessage("null"), json.RawMessage(`{bad`), json.RawMessage(`{}`)} {
		if got := ReproductionMarkdown(7, raw, nil); got != "" {
			t.Fatalf("空/非法 reproduction 应返回空串，得到 %q", got)
		}
	}
	// reproduction.steps[].binding_ids 优先于 step_index 兜底；
	// 非法引用被忽略，不会污染步骤映射。
	f := &db.DBFinding{
		ID:           9,
		Reproduction: json.RawMessage(`{"steps":[{"request":"GET /1 HTTP/1.1","binding_ids":["bad"]},{"request":"GET /2 HTTP/1.1","binding_ids":["21"]},{"request":"GET /3 HTTP/1.1"}]}`),
		TrafficBindings: []db.FindingTrafficBinding{
			{ID: 31, StepIndex: 1}, {ID: 32, StepIndex: 3},
		},
	}
	ids := ReproductionBindingIDs(f)
	if len(ids) != 3 || ids[0] != 31 || ids[1] != 21 || ids[2] != 32 {
		t.Fatalf("步骤绑定映射不符: %v", ids)
	}
	md := FindingReproductionMarkdown(f)
	if !strings.Contains(md, "evidence/9/31/request.http") || !strings.Contains(md, "evidence/9/21/request.http") || !strings.Contains(md, "evidence/9/32/request.http") {
		t.Fatalf("每步 .http 相对路径不全:\n%s", md)
	}
}

func TestReproCodeBlockFenceAndStepCaption(t *testing.T) {
	raw := "GET / HTTP/1.1\n```\nbody\n```"
	block := reproCodeBlock(raw)
	if !strings.Contains(block, "````http\n") || !strings.Contains(block, "```\nbody\n```") {
		t.Fatalf("围栏应随内容加长且逐字保留正文:\n%s", block)
	}
	caption := ReproductionStepCaption(json.RawMessage(reproFixture), 2)
	if caption != "步骤2：A 可改写 B 的订单" {
		t.Fatalf("图注不符: %q", caption)
	}
	// proves 为空时回退 expected。
	if got := ReproductionStepCaption(json.RawMessage(`{"steps":[{"expected":"首行\n次行"}]}`), 1); got != "步骤1：首行" {
		t.Fatalf("expected 回退不符: %q", got)
	}
	if got := ReproductionStepCaption(json.RawMessage(reproFixture), 9); got != "" {
		t.Fatalf("越界步骤应返回空串: %q", got)
	}
}
