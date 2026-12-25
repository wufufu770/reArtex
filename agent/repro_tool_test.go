package agent

// REPRO-TOOL-1：report_finding 就地接收并原子落库 reproduction；
// reproduction 不参与任何门控/分级/验证队列裁决，未传时输出与旧版逐字节等价。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
)

const reproToolEvidence = `执行身份：普通用户 user_b。GET /api/order/42 返回他人订单详情，HTTP/1.1 200 {"owner":"user_a"}`
const reproToolPayload = `"steps":[{"request":"GET /api/order/42 HTTP/1.1\r\nHost: target\r\n\r\n","response":"HTTP/1.1 200 OK\r\n\r\n{\"owner\":\"user_a\"}","expected":"返回他人订单","proves":"越权读取"}],"provenance":"worker"`

func reproToolSetup(t *testing.T) (*ToolSet, *db.DB, int64) {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTask("repro tool "+t.Name(), "fixture", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DeleteFindingsByTask(task.ID); d.DeleteTask(task.ID) })
	ts := NewToolSet(nil, "")
	ts.ts, ts.taskID, ts.worker = d.Exploration(task.ExplorationID), task.ID, "fixture"
	ts.SetFindingRecorder(evidence.New(d, nil, t.TempDir()))
	return ts, d, task.ID
}

func TestReportFindingReproductionSchemaAndGuidance(t *testing.T) {
	ts := NewToolSet(nil, "")
	tool := ts.addFinding()
	schema, _ := json.Marshal(tool.InputSchema())
	for _, want := range []string{`"reproduction"`, `"entry_point"`, `"prerequisites"`, `"steps"`, `"request"`, `"response"`, `"expected"`, `"proves"`, `"provenance"`, "标准 HTTP 报文", "非 curl"} {
		if !strings.Contains(string(schema), want) {
			t.Fatalf("schema 缺少 %s: %s", want, schema)
		}
	}
	var parsed struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(schema, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, req := range parsed.Required {
		if req == "reproduction" {
			t.Fatal("reproduction 必须是可选参数")
		}
	}
	if !strings.Contains(findingTrafficGuidance, "可同时用 reproduction 就地记录分步复现") ||
		!strings.Contains(findingTrafficGuidance, "不要猜测 ID") {
		t.Fatal("提示语应追加就地复现说明且保留反猜测口径")
	}
}

func TestReportFindingReproductionGatesAndAtomicWrite(t *testing.T) {
	ts, d, taskID := reproToolSetup(t)
	call := func(body string) string {
		t.Helper()
		res, err := ts.addFinding().Call(t.Context(), json.RawMessage(body), nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.Flatten()
	}
	count := func() int {
		t.Helper()
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM findings WHERE task_id=$1`, taskID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	base := `"vulnclass":"越权","severity":"high","summary":"普通用户可读取他人订单详情","evidence":` + mustJSON(reproToolEvidence)

	// 门拒绝优先于 reproduction 校验，零落库。
	got := call(`{"vulnclass":"越权","severity":"critical","summary":"未验证","evidence":"short","reproduction":{"steps":[],"bogus":1}}`)
	if !strings.Contains(got, "report_finding 预检拒绝[") || strings.Contains(got, "reproduction_invalid") {
		t.Fatalf("门拒绝应优先: %s", got)
	}
	if count() != 0 {
		t.Fatal("门拒绝必须零落库")
	}

	// 过门后 reproduction 不合规：仅工具错误，绝不落库。
	got = call(`{` + base + `,"reproduction":{"steps":[],"bogus":1}}`)
	if !strings.Contains(got, "reproduction_invalid") {
		t.Fatalf("非法 reproduction 应给工具错误: %s", got)
	}
	if count() != 0 {
		t.Fatal("非法 reproduction 必须零落库")
	}

	// 未传与 null 传参输出结构逐字节等价（仅去掉自增的 finding/node ID），且不含 reproduction 字段。
	legacy := call(`{` + base + `}`)
	legacyNull := call(`{` + base + `,"reproduction":null}`)
	if stripAllocatedIDs(legacy) != stripAllocatedIDs(legacyNull) {
		t.Fatalf("未传与 null 应逐字节等价:\n%s\n%s", legacy, legacyNull)
	}
	if strings.Contains(legacy, `"reproduction"`) || strings.Contains(legacyNull, `"reproduction"`) {
		t.Fatalf("旧版输出不应含 reproduction: %s", legacy)
	}

	// 合法 reproduction 就地落库，且不影响等级/证据态/验证态。
	withRepro := call(`{` + base + `,"reproduction":{"entry_point":"https://target/login",` + reproToolPayload + `}}`)
	if !strings.Contains(withRepro, `"reproduction":`) {
		t.Fatalf("合法 reproduction 应出现在返回中: %s", withRepro)
	}
	var baseOut, reproOut struct {
		db.RecordedFinding
		EvidenceStatus string `json:"evidence_status"`
	}
	parse := func(s string, dst any) {
		t.Helper()
		lines := strings.SplitN(s, "\n", 2)
		if len(lines) != 2 {
			t.Fatalf("返回格式不符: %s", s)
		}
		if err := json.Unmarshal([]byte(lines[1]), dst); err != nil {
			t.Fatal(err)
		}
	}
	parse(legacy, &baseOut)
	parse(withRepro, &reproOut)
	if reproOut.ImpactLevel != baseOut.ImpactLevel || reproOut.EvidenceLevel != baseOut.EvidenceLevel ||
		reproOut.EvidenceLevelRequested != baseOut.EvidenceLevelRequested || reproOut.EvidenceStatus != baseOut.EvidenceStatus {
		t.Fatalf("reproduction 不应改变分级或证据态: legacy=%+v withRepro=%+v", baseOut, reproOut)
	}
	if count() != 3 {
		t.Fatalf("期望 3 条 finding，实际 %d", count())
	}
	f, err := d.GetFinding(reproOut.FindingID)
	if err != nil || f == nil {
		t.Fatalf("详情回读失败: %+v %v", f, err)
	}
	var gotRepro db.Reproduction
	if err := json.Unmarshal(f.Reproduction, &gotRepro); err != nil || len(gotRepro.Steps) != 1 || gotRepro.Steps[0].Proves != "越权读取" {
		t.Fatalf("reproduction 未落库: %q %v", f.Reproduction, err)
	}
	if f.Status != "pending" || f.EvidenceStatus != "na" {
		t.Fatalf("reproduction 不应绕过 SoD/验证队列初态: %+v", f)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// stripAllocatedIDs 抹掉每次上报都会变化的自增 ID，保留其余输出逐字节比对。
func stripAllocatedIDs(s string) string {
	lines := strings.SplitN(s, "\n", 2)
	if len(lines) != 2 {
		return s
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &raw); err != nil {
		return s
	}
	delete(raw, "finding_id")
	delete(raw, "finding_node_id")
	if traffic, ok := raw["traffic"].(map[string]any); ok {
		delete(traffic, "finding_id")
	}
	canonical, _ := json.Marshal(raw)
	return string(canonical)
}
