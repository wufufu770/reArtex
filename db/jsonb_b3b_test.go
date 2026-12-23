package db

// JSONB-B3b（0.18.132）：tools / config / business_graph / edge_run 余下 JSONB
// 写点接入 CleanJSONB 的真库回归。独立新文件，不改既有测试；无 ARTEX_PG_DSN
// 自动跳过（与全包测试同一 skip 口径）。

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// jsonbB3bDB 打开本包的测试库（TestMain 已把派生库连接串放进 ARTEX_PG_DSN）。
func jsonbB3bDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// hasNUL 检查入库文本里是否还残留 NUL（裸字节或 \u0000 转义）。
func hasNUL(s string) bool {
	return strings.ContainsRune(s, 0) || strings.Contains(s, `\u0000`)
}

// jsonbB3bScope 造一个公司 + 范围内的根域资产 + 任务，返回
// (companyID, taskID, assetID)。公司/任务在测试结束时回收。
func jsonbB3bScope(t *testing.T, d *DB) (int64, int64, int64) {
	t.Helper()
	suffix := nowSuffix()
	domain := "jsonb-b3b-" + suffix + ".example.com"
	companyID, _, _, _, _, err := d.Companies().CreateCompanyWithScope(
		"JSONB-B3b 公司"+suffix, "", []ScopeInput{{Kind: "domain", Value: domain}}, "JSONB-B3b 测试造数")
	if err != nil {
		t.Fatalf("create company: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Companies().DeleteCompanyWithAssets(companyID, true) })
	assetID, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{Domain: domain})
	if err != nil {
		t.Fatalf("upsert root domain: %v", err)
	}
	task, err := d.CreateTaskWithOptions("JSONB-B3b 任务 "+suffix, "验证 JSONB 写点清洗",
		TaskCreateOptions{CompanyIDs: []int64{companyID}})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`UPDATE tasks SET deleted_at=now() WHERE id=$1`, task.ID) })
	return companyID, task.ID, assetID
}

// TestJSONBB3bToolsWritePointsCleanNUL 覆盖 db/tools.go 六个写点的 schema/
// agents/exec：含 NUL 转义仍可写；非法 JSON 拒绝且不改行。
func TestJSONBB3bToolsWritePointsCleanNUL(t *testing.T) {
	d := jsonbB3bDB(t)
	key := "jsonb-b3b-" + nowSuffix()
	customKey := key + "-custom"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM tools WHERE key LIKE $1`, key+"%") })

	read := func(k string) *Tool {
		t.Helper()
		tool, err := d.GetTool(k)
		if err != nil || tool == nil {
			t.Fatalf("GetTool(%s): tool=%v err=%v", k, tool, err)
		}
		if hasNUL(string(tool.Schema)) || hasNUL(string(tool.Exec)) {
			t.Fatalf("%s: schema/exec 入库后仍含 NUL: schema=%s exec=%s", k, tool.Schema, tool.Exec)
		}
		for _, a := range tool.Agents {
			if hasNUL(a) {
				t.Fatalf("%s: agents 入库后仍含 NUL: %q", k, tool.Agents)
			}
		}
		return tool
	}

	nulSchema := json.RawMessage(`{"type":"object","properties":{"q":{"description":"a\u0000b"}}}`)
	nulAgents := json.RawMessage(`["auto","\u0000pentest"]`)

	if err := d.SeedTool(key, "B3b seed", nulSchema, nulAgents); err != nil {
		t.Fatalf("SeedTool 含 NUL 的 schema/agents 应清洗后入库: %v", err)
	}
	if tool := read(key); !strings.Contains(string(tool.Schema), `"ab"`) || len(tool.Agents) != 2 || tool.Agents[1] != "pentest" {
		t.Fatalf("SeedTool 清洗结果不符: schema=%s agents=%v", tool.Schema, tool.Agents)
	}

	if err := d.UpdateTool(key, "B3b update", json.RawMessage(`{"x":"\u0000y"}`), json.RawMessage(`["p\u0000q"]`), true); err != nil {
		t.Fatalf("UpdateTool 含 NUL 应清洗后入库: %v", err)
	}
	if tool := read(key); !strings.Contains(string(tool.Schema), `"y"`) || len(tool.Agents) != 1 || tool.Agents[0] != "pq" {
		t.Fatalf("UpdateTool 清洗结果不符: schema=%s agents=%v", tool.Schema, tool.Agents)
	}

	if err := d.UpsertToolForce(key, "B3b force", nulSchema, nulAgents); err != nil {
		t.Fatalf("UpsertToolForce 含 NUL 应清洗后入库: %v", err)
	}
	_ = read(key)

	if err := d.RefreshToolDefaults(key, "B3b refresh", json.RawMessage(`{"r":"\u0000s"}`)); err != nil {
		t.Fatalf("RefreshToolDefaults 含 NUL 应清洗后入库: %v", err)
	}
	_ = read(key)

	if err := d.CreateCustomTool(&Tool{
		Key: customKey, Kind: "script", Enabled: true,
		Schema: json.RawMessage(`{"s":"\u0000x"}`),
		Agents: []string{"a\x00b"},
		Exec:   json.RawMessage(`{"cmd":"x\u0000y"}`),
	}); err != nil {
		t.Fatalf("CreateCustomTool 含 NUL 应清洗后入库: %v", err)
	}
	_ = read(customKey)

	if err := d.UpdateCustomTool(&Tool{
		Key: customKey, Kind: "script", Enabled: true,
		Schema: json.RawMessage(`{"s2":"\u0000x"}`),
		Agents: []string{"c\x00d"},
		Exec:   json.RawMessage(`{"cmd2":"x\u0000y"}`),
	}); err != nil {
		t.Fatalf("UpdateCustomTool 含 NUL 应清洗后入库: %v", err)
	}
	_ = read(customKey)

	// 拒绝路径：非法 JSON 报 ErrJSONBInvalid，且行保持原样（不落半更新）。
	before := read(key)
	if err := d.UpdateTool(key, "不应落库", json.RawMessage(`{bad`), json.RawMessage(`[]`), false); !errors.Is(err, ErrJSONBInvalid) {
		t.Fatalf("非法 schema 应报 ErrJSONBInvalid，got %v", err)
	}
	after := read(key)
	if after.Description != before.Description || after.Enabled != before.Enabled {
		t.Fatalf("非法 schema 的更新不应落行: before=%+v after=%+v", before, after)
	}
}

// TestJSONBB3bConfigProfileJSONBCleaned 覆盖 llm_profiles.models/base_urls：
// 含 NUL 的载荷仍可写；models 列的孤立代理项载荷清洗后可写。
func TestJSONBB3bConfigProfileJSONBCleaned(t *testing.T) {
	d := jsonbB3bDB(t)
	name := "jsonb-b3b-" + nowSuffix()
	p := &LLMProfile{
		Name: name, Format: "openai", Model: "base-model",
		Models:   []string{"m\u0000odel"},
		BaseURLs: []string{"https://example.com/\u0000api"},
	}
	id, err := d.SaveProfile(p)
	if err != nil {
		t.Fatalf("models/base_urls 含 NUL 应清洗后入库: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id) })

	readCols := func() (string, string) {
		t.Helper()
		var models, baseURLs string
		if err := d.QueryRow(`SELECT models::text, base_urls::text FROM llm_profiles WHERE id=$1`, id).Scan(&models, &baseURLs); err != nil {
			t.Fatalf("读回 profile jsonb: %v", err)
		}
		return models, baseURLs
	}
	models, baseURLs := readCols()
	if hasNUL(models) || hasNUL(baseURLs) {
		t.Fatalf("入库后不得残留 NUL: models=%s base_urls=%s", models, baseURLs)
	}
	if !strings.Contains(models, "model") || !strings.Contains(baseURLs, "https://example.com/api") {
		t.Fatalf("清洗不应丢内容: models=%s base_urls=%s", models, baseURLs)
	}

	// 更新路径（ID != 0）同样清洗。
	p.ID = id
	p.Models = []string{"update\u0000model"}
	p.BaseURLs = []string{"https://example.com/\u0000v2"}
	if _, err := d.SaveProfile(p); err != nil {
		t.Fatalf("更新 profile 含 NUL 应清洗后入库: %v", err)
	}
	if models, baseURLs = readCols(); hasNUL(models) || hasNUL(baseURLs) {
		t.Fatalf("更新后不得残留 NUL: models=%s base_urls=%s", models, baseURLs)
	}

	// models 是 []string：Go 的 json.Marshal 已把非法 UTF-8 换成 U+FFFD，孤立代理项
	// 不可能从字符串产生（实测 ["a\xed\xa0\x80b"] → ["a\ufffdb"]）。这里直接构造带
	// 孤立代理项的 models 载荷，验证 CleanJSONB 修复后该列可写（SaveProfile 对
	// modelsJSON 走的是同一个清洗函数）。
	cleaned, err := CleanJSONB([]byte(`["gpt-4","lone\uD800surrogate"]`))
	if err != nil {
		t.Fatalf("CleanJSONB(models 含孤立代理项): %v", err)
	}
	if strings.Contains(string(cleaned), `\uD800`) {
		t.Fatalf("孤立代理项未被修复: %s", cleaned)
	}
	if _, err := d.Exec(`UPDATE llm_profiles SET models=$2::jsonb WHERE id=$1`, id, string(cleaned)); err != nil {
		t.Fatalf("清洗后的 models 应可写: %v", err)
	}
	if models, _ = readCols(); strings.Contains(models, `\uD800`) {
		t.Fatalf("models 读回仍含孤立代理项: %s", models)
	}
}

// TestJSONBB3bConfigMCPArgsJSONB 覆盖 mcp_servers.args/env：原始 JSON 里的孤立
// 代理项与 NUL 转义清洗后仍可写（args/env 是直接进 jsonb 的 RawMessage）。
func TestJSONBB3bConfigMCPArgsJSONB(t *testing.T) {
	d := jsonbB3bDB(t)
	srv := &MCPServer{
		Name: "jsonb-b3b-mcp-" + nowSuffix(), Transport: "stdio", Command: "echo",
		Args: json.RawMessage(`["\uD800"]`),
		Env:  json.RawMessage(`{"K":"v\u0000x"}`),
	}
	id, err := d.SaveMCP(srv)
	if err != nil {
		t.Fatalf("args 含孤立代理项应清洗后入库: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM mcp_servers WHERE id=$1`, id) })

	read := func() (string, string) {
		t.Helper()
		var args, env string
		if err := d.QueryRow(`SELECT args::text, env::text FROM mcp_servers WHERE id=$1`, id).Scan(&args, &env); err != nil {
			t.Fatalf("读回 mcp jsonb: %v", err)
		}
		return args, env
	}
	args, env := read()
	if strings.Contains(args, `\uD800`) || hasNUL(env) {
		t.Fatalf("入库后不得残留坏值: args=%s env=%s", args, env)
	}
	if !strings.Contains(env, "vx") {
		t.Fatalf("清洗不应丢内容: env=%s", env)
	}

	// 更新路径同样清洗。
	srv.ID = id
	srv.Args = json.RawMessage(`["\uDC00x"]`)
	srv.Env = json.RawMessage(`{"K2":"y\u0000z"}`)
	if _, err := d.SaveMCP(srv); err != nil {
		t.Fatalf("更新 mcp 含坏值应清洗后入库: %v", err)
	}
	if args, env = read(); strings.Contains(args, `\uDC00`) || hasNUL(env) {
		t.Fatalf("更新后不得残留坏值: args=%s env=%s", args, env)
	}
}

// TestJSONBB3bBusinessGraphJSONBCleaned 覆盖业务图写点：节点/边 props 含 NUL
// 可写、差异证据清洗、快照含 NUL 可写、非法快照拒绝且不落行。
func TestJSONBB3bBusinessGraphJSONBCleaned(t *testing.T) {
	d := jsonbB3bDB(t)
	companyID, tid, assetID := jsonbB3bScope(t, d)
	if err := d.ensureBizSchema(); err != nil {
		t.Fatalf("ensure biz schema: %v", err)
	}

	nodeID, err := d.UpsertBizNodeInScope(tid, companyID, BizNodeInput{
		Layer: BizLayerDesign, NodeType: BizNodeEntity, Name: "订单实体",
		Props:   map[string]any{"note": "a\u0000b", "nested": map[string]any{"k": "x\u0000y"}},
		Anchors: []int64{assetID},
	})
	if err != nil {
		t.Fatalf("UpsertBizNodeInScope 含 NUL 的 props 应清洗后入库: %v", err)
	}
	var props string
	if err := d.QueryRow(`SELECT props::text FROM biz_nodes WHERE id=$1`, nodeID).Scan(&props); err != nil || hasNUL(props) {
		t.Fatalf("biz_nodes.props 读回异常: %s err=%v", props, err)
	}
	if !strings.Contains(props, "ab") || !strings.Contains(props, "xy") {
		t.Fatalf("清洗不应丢内容: %s", props)
	}

	otherID, err := d.UpsertBizNodeInScope(tid, companyID, BizNodeInput{
		Layer: BizLayerDesign, NodeType: BizNodeAction, Name: "下单动作", Anchors: []int64{assetID},
	})
	if err != nil {
		t.Fatalf("upsert action node: %v", err)
	}
	edgeID, err := d.UpsertBizEdgeInScope(tid, companyID, BizEdgeInput{
		Layer: BizLayerDesign, SrcID: nodeID, DstID: otherID, Rel: "invokes",
		Props: map[string]any{"trace": "e\u0000f"},
	})
	if err != nil {
		t.Fatalf("UpsertBizEdgeInScope 含 NUL 的 props 应清洗后入库: %v", err)
	}
	var edgeProps string
	if err := d.QueryRow(`SELECT props::text FROM biz_edges WHERE id=$1`, edgeID).Scan(&edgeProps); err != nil || hasNUL(edgeProps) {
		t.Fatalf("biz_edges.props 读回异常: %s err=%v", edgeProps, err)
	}

	diffID, err := d.RecordBizDiffInScope(tid, companyID, "missing_validation", "B3b 差异",
		map[string]any{"note": "d\u0000esign"}, map[string]any{"note": "b\u0000ehavior"})
	if err != nil {
		t.Fatalf("RecordBizDiffInScope 含 NUL 的证据应清洗后入库: %v", err)
	}
	var designRef, behaviorRef string
	if err := d.QueryRow(`SELECT design_ref::text, behavior_ref::text FROM biz_layer_diffs WHERE id=$1`, diffID).
		Scan(&designRef, &behaviorRef); err != nil || hasNUL(designRef) || hasNUL(behaviorRef) {
		t.Fatalf("biz_layer_diffs 证据读回异常: design=%s behavior=%s err=%v", designRef, behaviorRef, err)
	}
	if err := d.UpdateBizDiffStatus(diffID, "pushed", map[string]any{"intent_note": "i\u0000d"}); err != nil {
		t.Fatalf("UpdateBizDiffStatus 含 NUL 的 behavior_ref 应清洗后入库: %v", err)
	}
	if err := d.QueryRow(`SELECT behavior_ref::text FROM biz_layer_diffs WHERE id=$1`, diffID).Scan(&behaviorRef); err != nil || hasNUL(behaviorRef) {
		t.Fatalf("更新后 behavior_ref 读回异常: %s err=%v", behaviorRef, err)
	}

	snapshot := json.RawMessage(`{"nodes":[{"name":"n\u0000ame"}]}`)
	version, err := d.SnapshotBizModel(companyID, tid, snapshot, "含 NUL 快照")
	if err != nil {
		t.Fatalf("SnapshotBizModel 含 NUL 应清洗后入库: %v", err)
	}
	var stored string
	if err := d.QueryRow(`SELECT snapshot::text FROM biz_model_versions WHERE company_id=$1 AND version=$2`, companyID, version).Scan(&stored); err != nil || hasNUL(stored) {
		t.Fatalf("biz_model_versions.snapshot 读回异常: %s err=%v", stored, err)
	}

	// 拒绝路径：非法 JSON 报 ErrJSONBInvalid，且不落行。
	var before int
	if err := d.QueryRow(`SELECT count(*) FROM biz_model_versions WHERE company_id=$1`, companyID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SnapshotBizModel(companyID, tid, json.RawMessage(`{"nodes":`), "坏快照"); !errors.Is(err, ErrJSONBInvalid) {
		t.Fatalf("非法快照应报 ErrJSONBInvalid，got %v", err)
	}
	var after int
	if err := d.QueryRow(`SELECT count(*) FROM biz_model_versions WHERE company_id=$1`, companyID).Scan(&after); err != nil || after != before {
		t.Fatalf("拒绝的快照不应落行: before=%d after=%d err=%v", before, after, err)
	}
}

// TestJSONBB3bEdgeRunJSONBCleaned 覆盖 edge_run 余下写点：criterion_state 含
// NUL 可写；criterion_trace 追加含 NUL 可写（0.18.130 已接入，回归不重复改）；
// stop_detail 的 NUL/孤立代理项清洗后收尾仍落 stop_reason。
func TestJSONBB3bEdgeRunJSONBCleaned(t *testing.T) {
	d := jsonbB3bDB(t)
	_, tid, _ := jsonbB3bScope(t, d)
	if err := d.ensureEdgeSchema(); err != nil {
		t.Fatalf("ensure edge schema: %v", err)
	}

	if err := d.UpsertEdgeCell(tid, "cell:1", "pre-mortem", map[string]any{"progress": "a\u0000b"}); err != nil {
		t.Fatalf("UpsertEdgeCell 含 NUL 应清洗后入库: %v", err)
	}
	var criterion string
	if err := d.QueryRow(`SELECT criterion_state::text FROM edge_cells WHERE task_id=$1 AND cell_id='cell:1'`, tid).Scan(&criterion); err != nil || hasNUL(criterion) || !strings.Contains(criterion, "ab") {
		t.Fatalf("criterion_state 读回异常: %s err=%v", criterion, err)
	}

	runID, err := d.StartEdgeRun(tid, "pre-mortem")
	if err != nil {
		t.Fatalf("start edge run: %v", err)
	}
	if err := d.AppendEdgeCriterionTrace(runID, map[string]any{"event": "x\u0000y"}); err != nil {
		t.Fatalf("criterion_trace 含 NUL 应清洗后追加: %v", err)
	}
	var trace string
	if err := d.QueryRow(`SELECT criterion_trace::text FROM edge_runs WHERE id=$1`, runID).Scan(&trace); err != nil || hasNUL(trace) || !strings.Contains(trace, "xy") {
		t.Fatalf("criterion_trace 读回异常: %s err=%v", trace, err)
	}
	if err := d.ConcludeEdgeRun(runID, StopReasonDoctrine, map[string]any{"summary": "a\u0000b"}); err != nil {
		t.Fatalf("ConcludeEdgeRun 含 NUL 的 stop_detail 应收尾: %v", err)
	}
	var reason, detail string
	if err := d.QueryRow(`SELECT stop_reason, stop_detail::text FROM edge_runs WHERE id=$1`, runID).Scan(&reason, &detail); err != nil ||
		reason != StopReasonDoctrine || hasNUL(detail) || !strings.Contains(detail, "ab") {
		t.Fatalf("stop_reason/stop_detail 读回异常: %s %s err=%v", reason, detail, err)
	}

	// stop_detail 里的原始 JSON 孤立代理项同样要修（RawMessage 能带进 \uD800）。
	run2, err := d.StartEdgeRun(tid, "pre-mortem")
	if err != nil {
		t.Fatalf("start edge run 2: %v", err)
	}
	if err := d.ConcludeEdgeRun(run2, StopReasonFailed, map[string]any{"raw": json.RawMessage(`"\uD800"`)}); err != nil {
		t.Fatalf("ConcludeEdgeRun 含孤立代理项应收尾: %v", err)
	}
	if err := d.QueryRow(`SELECT stop_detail::text FROM edge_runs WHERE id=$1`, run2).Scan(&detail); err != nil || strings.Contains(detail, `\uD800`) {
		t.Fatalf("stop_detail 读回仍含孤立代理项: %s err=%v", detail, err)
	}
}
