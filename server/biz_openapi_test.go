package server

// L-05（0.15.243）业务建模 OpenAPI 导出：真实路由表+JWT+PG 集成测试。
// 卡面验收算式按实测词表推广为守恒式（paths_nodes+schemas_nodes+unmapped_nodes
// = 节点总数，机器可查挂在 info["x-reartex"]["exported"]）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"gopkg.in/yaml.v3"
)

// seedBizExportGraph 给一家公司种一张形状齐全的图：2 个带完整 HTTP 痕迹的节点
// （method+path 与 method+route 各一）、3 个 entity（fields 齐/inferred/缺 fields）、
// role 与 state 各一（无痕迹）、一条只有 path 缺 method 的痕迹不全节点；边：
// invokes（操作→实体→tags）、owns（实体→实体→x-reartex-relations）、trusts
// （role→state 两端解析不了→Unmapped）。共 8 节点 3 边。
func seedBizExportGraph(t *testing.T, s *Server, companyID, taskID, assetID int64) map[string]int64 {
	t.Helper()
	pg := s.m.pg
	up := func(layer, nodeType, name string, props map[string]any, confidence string) int64 {
		id, err := pg.UpsertBizNodeInScope(taskID, companyID, db.BizNodeInput{
			Layer: layer, NodeType: nodeType, Name: name, RawName: name,
			Props: props, Confidence: confidence, Anchors: []int64{assetID},
		})
		if err != nil {
			t.Fatalf("种节点 %s: %v", name, err)
		}
		return id
	}
	ids := map[string]int64{
		"postOrders": up("behavior", "biz_action", "下单接口", map[string]any{"method": "POST", "path": "/api/orders", "fact_id": 1}, "observed"),
		"getReports": up("design", "biz_dataflow", "报表导出", map[string]any{"method": "get", "route": "reports"}, "inferred"),
		"order":      up("design", "biz_entity", "订单", map[string]any{"fields": map[string]any{"id": map[string]any{"type": "string"}, "amount": map[string]any{"type": "number"}}}, "observed"),
		"user":       up("design", "biz_entity", "用户", map[string]any{"fields": map[string]any{"name": map[string]any{"type": "string"}}}, "inferred"),
		"voucher":    up("design", "biz_entity", "凭证", map[string]any{}, "observed"),
		"role":       up("design", "biz_role", "管理员", nil, "observed"),
		"onlyPath":   up("behavior", "biz_action", "只见路径的接口", map[string]any{"path": "/only-path"}, "inferred"),
		"state":      up("design", "biz_state", "待支付", nil, "inferred"),
	}
	edge := func(src, dst int64, rel string) {
		if _, err := pg.UpsertBizEdgeInScope(taskID, companyID, db.BizEdgeInput{Layer: "design", SrcID: src, DstID: dst, Rel: rel}); err != nil {
			t.Fatalf("种边 %s: %v", rel, err)
		}
	}
	edge(ids["postOrders"], ids["order"], "invokes")
	edge(ids["order"], ids["user"], "owns")
	edge(ids["role"], ids["state"], "trusts")
	return ids
}

// TestBizOpenAPIExportHTTP 全链走真实路由表（JWT 过 requireAuth）。
func TestBizOpenAPIExportHTTP(t *testing.T) {
	s, _, request := trafficEvidenceServer(t)
	pg := s.m.pg

	// 公司 A（资产挂公司——公司范围读按 assets.company_id 收口）+ 范围资产 + 任务。
	companyA, _, _, _, _, cerr := pg.Companies().CreateCompanyWithScope("导出测试甲公司", "", nil, "L-05 测试")
	if cerr != nil {
		t.Fatal(cerr)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM companies WHERE id=$1`, companyA) }) //nolint:errcheck
	if _, err := pg.Exec(`INSERT INTO assets(type,root_domain,company_id,last_seen) VALUES ('ip','export-a.test',$1,now())`, companyA); err != nil {
		t.Fatal(err)
	}
	var assetA int64
	if err := pg.QueryRow(`SELECT id FROM assets WHERE root_domain='export-a.test' ORDER BY id DESC LIMIT 1`).Scan(&assetA); err != nil {
		t.Fatal(err)
	}
	task, err := s.m.CreateTask("导出范围任务", "L-05", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var taskID int64
	if _, err := fmt.Sscan(task.ID, &taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO task_scope(task_id,kind,asset_id,source,reason) VALUES ($1,'asset',$2,'manual','L-05 范围')`, taskID, assetA); err != nil {
		t.Fatal(err)
	}
	seedBizExportGraph(t, s, companyA, taskID, assetA)

	// 校验面：company_id 必填 400（bizGraphHandler 同口径）；format 非法 400。
	if c := request(http.MethodGet, "/api/business-graph/export", "").Code; c != 400 {
		t.Fatalf("无 company_id 应 400: %d", c)
	}
	if c := request(http.MethodGet, "/api/business-graph/export?company_id="+fmt.Sprint(companyA)+"&format=xml", "").Code; c != 400 {
		t.Fatalf("format=xml 应 400: %d", c)
	}

	// YAML 导出（默认 format）：Content-Disposition + 可被 yaml 解析。
	resp := request(http.MethodGet, "/api/business-graph/export?company_id="+fmt.Sprint(companyA), "")
	if resp.Code != 200 {
		t.Fatalf("yaml 导出应 200: %d body=%s", resp.Code, resp.Body.String()[:min(200, resp.Body.Len())])
	}
	if ct := resp.Header().Get("Content-Type"); !strings.Contains(ct, "yaml") {
		t.Fatalf("yaml 导出 Content-Type 应含 yaml: %q", ct)
	}
	if cd := resp.Header().Get("Content-Disposition"); !strings.Contains(cd, "reartex-openapi-") || !strings.Contains(cd, ".yaml") {
		t.Fatalf("Content-Disposition 应是 reartex-openapi-*.yaml: %q", cd)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(resp.Body.Bytes(), &doc); err != nil {
		t.Fatalf("导出 YAML 解析失败（Swagger/openapi-generator 入口门槛）: %v", err)
	}
	assertBizExportShape(t, doc, companyA, taskID)

	// JSON 导出：同构（同一份数据源两种编码）。
	respJ := request(http.MethodGet, "/api/business-graph/export?company_id="+fmt.Sprint(companyA)+"&format=json", "")
	if respJ.Code != 200 {
		t.Fatalf("json 导出应 200: %d", respJ.Code)
	}
	var docJ map[string]any
	if err := json.Unmarshal(respJ.Body.Bytes(), &docJ); err != nil {
		t.Fatalf("导出 JSON 解析失败: %v", err)
	}
	assertBizExportShape(t, docJ, companyA, taskID)

	// 确定性（验收②）：同一图导出两次，除 info.version 时间戳外深等。
	resp2 := request(http.MethodGet, "/api/business-graph/export?company_id="+fmt.Sprint(companyA), "")
	var doc2 map[string]any
	if err := yaml.Unmarshal(resp2.Body.Bytes(), &doc2); err != nil {
		t.Fatal(err)
	}
	stripBizVersion(doc)
	stripBizVersion(doc2)
	if !reflect.DeepEqual(doc, doc2) {
		t.Fatal("同一张图两次导出（除 info.version）应深等——键序或切片序不确定")
	}
}

// assertBizExportShape 钉住映射语义与守恒式（yaml/json 两种编码共用）。
func assertBizExportShape(t *testing.T, doc map[string]any, companyID, taskID int64) {
	t.Helper()
	if doc["openapi"] != "3.0.3" {
		t.Fatalf("openapi 版本应 3.0.3: %v", doc["openapi"])
	}
	paths, _ := doc["paths"].(map[string]any)
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)

	// 痕迹优先：method+path 成操作；method+route（既有约定键）等价。
	orders, ok := paths["/api/orders"].(map[string]any)
	if !ok || orders["post"] == nil {
		t.Fatalf("/api/orders 应有 post 操作: %v", paths)
	}
	// invokes 边 → 操作 tags 引用实体 schema。
	tags := orders["post"].(map[string]any)["tags"]
	if !reflect.DeepEqual(tags, []any{"订单"}) {
		t.Fatalf("post 操作 tags 应引用实体「订单」: %v", tags)
	}
	if paths["/reports"] == nil || paths["/reports"].(map[string]any)["get"] == nil {
		t.Fatalf("props.route 应等价 path: %v", paths)
	}

	// entity → schemas；fields → properties；inferred 标 low（不静默丢弃）。
	orderSchema, ok := schemas["订单"].(map[string]any)
	if !ok || orderSchema["properties"] == nil {
		t.Fatalf("订单 schema 应带 properties: %v", schemas)
	}
	userSchema, ok := schemas["用户"].(map[string]any)
	if !ok || userSchema["x-reartex-confidence"] != "low" {
		t.Fatalf("inferred 实体应标 x-reartex-confidence: low: %v", userSchema)
	}
	if _, low := orderSchema["x-reartex-confidence"]; low {
		t.Fatal("observed 实体不应标 low")
	}
	// owns 边 → x-reartex-relations $ref。
	if orderSchema["x-reartex-relations"] == nil {
		t.Fatal("owns 边应落 x-reartex-relations")
	}
	// 缺 fields 的 entity：空 schema 照常导出 + Unmapped 备注（不丢不捏造）。
	if _, ok := schemas["凭证"]; !ok {
		t.Fatal("缺 fields 的 entity 应导出为空 schema 而不是被丢弃")
	}

	unmapped := doc["x-reartex-unmapped"].([]any)
	joined := fmt.Sprint(unmapped)
	for _, want := range []string{"props.fields 缺失", "biz_role", "edge trusts"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Unmapped 应含 %q: %v", want, unmapped)
		}
	}

	// 守恒式（机器可查）：paths_nodes+schemas_nodes+unmapped_nodes == nodes。
	// JSON 解码数字是 float64、YAML 是 int——统一走 asInt。
	xr := doc["info"].(map[string]any)["x-reartex"].(map[string]any)
	exported := xr["exported"].(map[string]any)
	sum := asInt(exported["paths_nodes"]) + asInt(exported["schemas_nodes"]) + asInt(exported["unmapped_nodes"])
	if sum != asInt(xr["nodes"]) {
		t.Fatalf("守恒式破：exported 三桶和 %d ≠ 节点总数 %v", sum, xr["nodes"])
	}
	if asInt(exported["paths_nodes"]) != 2 || asInt(exported["schemas_nodes"]) != 3 || asInt(exported["unmapped_nodes"]) != 3 {
		t.Fatalf("三桶计数应 2/3/3: %v", exported)
	}
}

// asInt 把解码出来的数字统一成 int（yaml.v3 → int，encoding/json → float64）。
func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return -1 // 类型不对让守恒式显式红，不静默当 0
	}
}

// stripBizVersion 摘掉 info.version 时间戳（验收②的唯一豁免字段）。
func stripBizVersion(doc map[string]any) {
	if info, ok := doc["info"].(map[string]any); ok {
		delete(info, "version")
	}
}

// TestBizOpenAPIExportScopeIsolation 范围口径：无权限的公司导出空图而非他人
// 数据（跨公司隔离 + task 范围配错公司也不泄漏）。
func TestBizOpenAPIExportScopeIsolation(t *testing.T) {
	s, _, request := trafficEvidenceServer(t)
	pg := s.m.pg

	companyA, _, _, _, _, err := pg.Companies().CreateCompanyWithScope("隔离甲", "", nil, "L-05 测试")
	if err != nil {
		t.Fatal(err)
	}
	companyB, _, _, _, _, err := pg.Companies().CreateCompanyWithScope("隔离乙", "", nil, "L-05 测试")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM companies WHERE id IN ($1,$2)`, companyA, companyB) }) //nolint:errcheck
	if _, err := pg.Exec(`INSERT INTO assets(type,root_domain,company_id,last_seen) VALUES ('ip','iso-a.test',$1,now())`, companyA); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO assets(type,root_domain,company_id,last_seen) VALUES ('ip','iso-b.test',$1,now())`, companyB); err != nil {
		t.Fatal(err)
	}
	var assetA, assetB int64
	if err := pg.QueryRow(`SELECT id FROM assets WHERE root_domain='iso-a.test'`).Scan(&assetA); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`SELECT id FROM assets WHERE root_domain='iso-b.test'`).Scan(&assetB); err != nil {
		t.Fatal(err)
	}
	task, err := s.m.CreateTask("隔离任务", "L-05", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var taskID int64
	if _, err := fmt.Sscan(task.ID, &taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO task_scope(task_id,kind,asset_id,source,reason) VALUES ($1,'asset',$2,'manual','L-05')`, taskID, assetA); err != nil {
		t.Fatal(err)
	}
	// 甲公司一张带痕迹的图；乙公司空图。
	aid, err := pg.UpsertBizNodeInScope(taskID, companyA, db.BizNodeInput{
		Layer: "behavior", NodeType: "biz_action", Name: "甲公司专有接口", RawName: "甲公司专有接口",
		Props: map[string]any{"method": "POST", "path": "/a-only"}, Confidence: "observed", Anchors: []int64{assetA},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = aid

	// 乙公司导出：不出现甲的节点（公司隔离）。
	respB := request(http.MethodGet, "/api/business-graph/export?company_id="+fmt.Sprint(companyB), "")
	if respB.Code != 200 || strings.Contains(respB.Body.String(), "甲公司专有接口") {
		t.Fatalf("乙公司导出不得含甲公司节点: %d %s", respB.Code, respB.Body.String()[:min(300, respB.Body.Len())])
	}
	// task 配了甲的资产、company 传乙：双条件交叉也只出乙（=空），不借任务范围泄漏甲。
	respX := request(http.MethodGet, fmt.Sprintf("/api/business-graph/export?company_id=%d&task_id=%d", companyB, taskID), "")
	if respX.Code != 200 || strings.Contains(respX.Body.String(), "甲公司专有接口") {
		t.Fatalf("跨公司 task 交叉导出不得泄漏甲节点: %d", respX.Code)
	}
	// 甲自己的范围导出照常拿到。
	respA := request(http.MethodGet, fmt.Sprintf("/api/business-graph/export?company_id=%d&task_id=%d", companyA, taskID), "")
	if respA.Code != 200 || !strings.Contains(respA.Body.String(), "/a-only") {
		t.Fatalf("甲公司范围导出应含自己的节点: %d", respA.Code)
	}
}
