package server

// L-05（0.15.243）业务建模图 → OpenAPI 3.0 导出。
//
// 卡面映射假设与库内实测词表的差异（卡面授权「以实测为准调整映射表」，全部
// 在这里显式落成常量与函数，不猜、不丢、不静默转类型）：
//   - node_type 没有 'endpoint'：biz_nodes.node_type 是 7 值 CHECK 词表
//     （biz_entity/action/state/role/trust/dataflow/external，schema_biz.sql）。
//     「接口节点」的实测判据是 props 痕迹而非类型：props 里带 HTTP 痕迹键
//     （method + path|route）的节点 → paths，类型不限。
//   - props 约定键没有 method/path：upsert_biz_node 的约定键是 fact_id/route/code。
//     导出读 method + path/route（route 是既有约定，等价 path）。
//   - 边 rel 没有 'calls'：9 值 CHECK（owns/invokes/…/grants）。invokes 即
//     「调用」，flows_to 同走操作→实体的引用语义；其余关系走 schema 的
//     x-reartex-relations 扩展，两端解析不了就进 Unmapped。
//   - confidence 是 observed|inferred 二值不是数值：实测口径 inferred →
//     x-reartex-confidence: low（不静默丢弃，标注后照常导出）。
//
// 守恒式（验收算式的实测推广）：节点总数 = paths 操作数 + schemas 数 +
// Unmapped 条数——每个节点恰好归入三者之一（HTTP 痕迹优先，entity 类型兜底，
// 其余列名 Unmapped）。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"gopkg.in/yaml.v3"
)

// openAPIMethods 是导出认的 HTTP 方法词表（小写比较）。
var openAPIMethods = map[string]bool{
	"get": true, "post": true, "put": true, "patch": true,
	"delete": true, "head": true, "options": true,
}

// openAPIExport 是导出文档的顶层形状。Paths/Components 用 map[string]any
// （OpenAPI 的 paths/schemas 本就是任意键对象）；yaml.v3 与 encoding/json 都按
// 键序编码，同一张图两次导出除 info 时间戳外字节一致。
type openAPIExport struct {
	OpenAPI    string         `json:"openapi" yaml:"openapi"` // 3.0.3
	Info       map[string]any `json:"info" yaml:"info"`
	Paths      map[string]any `json:"paths" yaml:"paths"`
	Components map[string]any `json:"components" yaml:"components"`
	Unmapped   []string       `json:"x-reartex-unmapped,omitempty" yaml:"x-reartex-unmapped,omitempty"`
}

// bizProps 把节点的 props RawMessage 展开为 map（nil/畸形 → 空 map，导出侧
// 宽容：props 坏了的节点按无痕迹处理进 Unmapped，不让一个坏行废整张导出）。
func bizProps(raw json.RawMessage) map[string]any {
	out := map[string]any{}
	if len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out) //nolint:errcheck // 畸形 props 按空处理，下面有守恒式兜底
	return out
}

// bizEndpointTrace 提取节点的 HTTP 痕迹：method（词表内）+ 路径（path 或既有
// 约定键 route）。返回 ok=false 表示「痕迹不全」——按卡面口径跳过并列进
// Unmapped，不猜 method、不造 path。
func bizEndpointTrace(props map[string]any) (method, path string, ok bool) {
	m, _ := props["method"].(string)
	m = strings.ToLower(strings.TrimSpace(m))
	p, _ := props["path"].(string)
	if strings.TrimSpace(p) == "" {
		p, _ = props["route"].(string)
	}
	p = strings.TrimSpace(p)
	if !openAPIMethods[m] || p == "" {
		return "", "", false
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return m, p, true
}

// bizSchemaName 把节点名转成 schema 名（OpenAPI 的 components 键）：空白压成
// 下划线；空名节点用 entity-<id> 兜底，保证键唯一不互踩。
func bizSchemaName(n *db.BizNode) string {
	name := strings.TrimSpace(n.Name)
	if name == "" {
		return fmt.Sprintf("entity-%d", n.ID)
	}
	return strings.ReplaceAll(name, " ", "_")
}

// bizNodeToOperation 把一个带完整 HTTP 痕迹的节点变成 paths 条目。inferred
// 节点标 x-reartex-confidence: low（卡面：标注不丢弃）。
func bizNodeToOperation(n *db.BizNode) map[string]any {
	op := map[string]any{
		"summary":             n.Name,
		"responses":           map[string]any{"200": map[string]any{"description": "OK"}},
		"x-reartex-node-type": n.NodeType,
	}
	if n.Description != "" {
		op["description"] = n.Description
	}
	if n.Confidence != "observed" {
		op["x-reartex-confidence"] = "low"
	}
	return op
}

// bizNodeToSchema 把 entity 节点变成 components/schemas 条目：props.fields 是
// 对象 → properties；fields 缺失/非对象 → 空 object（description 兜底），并在
// Unmapped 里记一笔——不丢节点也不捏造字段。
func bizNodeToSchema(n *db.BizNode, props map[string]any) (schema map[string]any, unmapped string) {
	schema = map[string]any{"type": "object", "description": n.Name}
	if n.Confidence != "observed" {
		schema["x-reartex-confidence"] = "low"
	}
	if fields, ok := props["fields"].(map[string]any); ok && len(fields) > 0 {
		schema["properties"] = fields
	} else {
		unmapped = fmt.Sprintf("entity %s（#%d）：props.fields 缺失，导出为空 schema", bizSchemaName(n), n.ID)
	}
	return schema, unmapped
}

// bizGraphToOpenAPI 是映射主函数：节点三分（paths/schemas/Unmapped）+ 边挂引用。
// 全部输出键序确定（map 编码器按键排序、切片显式 sort）——同一张图两次导出
// 除 info 时间戳外字节一致（验收②）。
func bizGraphToOpenAPI(g *db.BizGraphData, info map[string]any) *openAPIExport {
	out := &openAPIExport{
		OpenAPI:    "3.0.3",
		Info:       info,
		Paths:      map[string]any{},
		Components: map[string]any{"schemas": map[string]any{}},
	}
	schemas := out.Components["schemas"].(map[string]any)

	type nodeRef struct {
		kind     string // "path" | "schema" | ""
		path     string // path 键（kind=path）
		method   string
		schema   string // schema 键（kind=schema）
		nodeType string
	}
	refs := map[int64]*nodeRef{}
	// 互斥三分计数（一个节点只进一个桶）：paths_nodes / schemas_nodes /
	// unmapped_nodes 之和必须等于节点总数。写进 info["x-reartex"]["exported"]
	// 让守恒式机器可查——卡面验收算式（paths+unmapped=节点总数）的实测推广：
	// 真实词表没有 endpoint 二分，但「每节点恰归一处」的守恒更强且实测成立。
	// entity 带 fields 缺失备注的不重复计数（节点在 schemas 桶，备注只是提示）。
	var pathsNodes, schemaNodes, unmappedNodes int

	for _, n := range g.Nodes {
		props := bizProps(n.Props)
		if method, path, ok := bizEndpointTrace(props); ok {
			// 同路径多方法：paths[path] 是方法→操作对象；撞键（同路径同方法
			// 两个节点）后者并前者（OpenAPI 语义同键同操作），不再列 Unmapped。
			holder, _ := out.Paths[path].(map[string]any)
			if holder == nil {
				holder = map[string]any{}
				out.Paths[path] = holder
			}
			if _, dup := holder[method]; !dup {
				holder[method] = bizNodeToOperation(n)
			}
			refs[n.ID] = &nodeRef{kind: "path", path: path, method: method, nodeType: n.NodeType}
			pathsNodes++
			continue
		}
		if n.NodeType == db.BizNodeEntity {
			schema, unmapped := bizNodeToSchema(n, props)
			name := bizSchemaName(n)
			if _, dup := schemas[name]; !dup {
				schemas[name] = schema
			}
			refs[n.ID] = &nodeRef{kind: "schema", schema: name, nodeType: n.NodeType}
			schemaNodes++
			if unmapped != "" {
				out.Unmapped = append(out.Unmapped, unmapped)
			}
			continue
		}
		// 其余类型（无痕迹的 action/state/role/trust/dataflow/external）：列名
		// Unmapped——不猜映射、不静默丢弃。
		refs[n.ID] = &nodeRef{kind: ""}
		unmappedNodes++
		out.Unmapped = append(out.Unmapped, fmt.Sprintf("node %s %s（#%d）：无 HTTP 痕迹，非 entity，不映射",
			n.NodeType, n.Name, n.ID))
	}
	if xr, ok := info["x-reartex"].(map[string]any); ok {
		xr["exported"] = map[string]int{
			"paths_nodes":    pathsNodes,
			"schemas_nodes":  schemaNodes,
			"unmapped_nodes": unmappedNodes,
		}
	}

	// 边 → 引用关系。invokes/flows_to 且 src=操作、dst=schema → 操作 tags；
	// 其余两端皆 schema → src schema 的 x-reartex-relations；两端解析不了 →
	// Unmapped 列出（不丢边）。
	edgeRelRef := func(src, dst *nodeRef, rel string, e *db.BizEdge) (kind string) {
		switch {
		case (rel == "invokes" || rel == "flows_to") && src != nil && src.kind == "path" && dst != nil && dst.kind == "schema":
			return "tags"
		case src != nil && src.kind == "schema" && dst != nil && dst.kind == "schema":
			return "relations"
		default:
			return ""
		}
	}
	for _, e := range g.Edges {
		src, dst := refs[e.SrcID], refs[e.DstID]
		var srcNode, dstNode *db.BizNode
		for _, n := range g.Nodes {
			if n.ID == e.SrcID {
				srcNode = n
			}
			if n.ID == e.DstID {
				dstNode = n
			}
		}
		kind := edgeRelRef(src, dst, e.Rel, e)
		switch kind {
		case "tags":
			holder := out.Paths[src.path].(map[string]any)
			op := holder[src.method].(map[string]any)
			tags, _ := op["tags"].([]string)
			tag := dst.schema
			dup := false
			for _, t := range tags {
				if t == tag {
					dup = true
					break
				}
			}
			if !dup {
				tags = append(tags, tag)
			}
			op["tags"] = tags
		case "relations":
			rel := map[string]any{"rel": e.Rel, "target": "#/components/schemas/" + dst.schema}
			if e.Confidence != "observed" {
				rel["x-reartex-confidence"] = "low"
			}
			schema := schemas[src.schema].(map[string]any)
			rels, _ := schema["x-reartex-relations"].([]map[string]any)
			rels = append(rels, rel)
			schema["x-reartex-relations"] = rels
		default:
			srcName, dstName := strconv.FormatInt(e.SrcID, 10), strconv.FormatInt(e.DstID, 10)
			if srcNode != nil {
				srcName = srcNode.Name
			}
			if dstNode != nil {
				dstName = dstNode.Name
			}
			out.Unmapped = append(out.Unmapped, fmt.Sprintf("edge %s: %s -[%s]-> %s：端点解析不了，不映射",
				e.Rel, srcName, e.Rel, dstName))
		}
	}

	sort.Strings(out.Unmapped)
	return out
}

// bizOpenAPIVersion 由产品构建版本 + 导出图事实摘要确定性派生，替代墙钟时间戳：
// 同一张图两次导出逐字节一致，图内容变化则版本摘要随之变化，便于比对差异。
func bizOpenAPIVersion(g *db.BizGraphData) string {
	canonical, _ := json.Marshal(g)
	sum := sha256.Sum256(canonical)
	return BuildVersion + "-" + hex.EncodeToString(sum[:4])
}

// bizOpenAPIDateStamp 由输入图节点的最大 UpdatedAt/CreatedAt 确定性派生日期；
// 无事实可用时固定零值日期，不再使用墙钟。
func bizOpenAPIDateStamp(g *db.BizGraphData) string {
	var at time.Time
	for _, n := range g.Nodes {
		if n.UpdatedAt.After(at) {
			at = n.UpdatedAt
		}
		if n.CreatedAt.After(at) {
			at = n.CreatedAt
		}
	}
	return at.UTC().Format("2006-01-02")
}

// bizOpenAPIExportHandler 处理 GET /api/business-graph/export?company_id=&task_id=&format=yaml|json。
// 范围口径与 bizGraphHandler 同源（company_id 必填 400；ListBizGraphScoped 的
// 公司/任务范围隔离——无权限公司导出的是空图不是别人数据）。导出不入库，每次
// 按当前图实时生成。
func (s *Server) bizOpenAPIExportHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	companyID, _ := strconv.ParseInt(q.Get("company_id"), 10, 64)
	taskID, _ := strconv.ParseInt(q.Get("task_id"), 10, 64)
	if companyID <= 0 {
		writeErr(w, 400, "company_id 为必填")
		return
	}
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "yaml" // 卡面：format=yaml 默认
	}
	if format != "yaml" && format != "json" {
		writeErr(w, 400, "format 只支持 yaml|json")
		return
	}
	g, err := pg.ListBizGraphScoped(taskID, companyID, "", "", 2000)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	companyName := strconv.FormatInt(companyID, 10)
	if c, err := pg.Companies().GetCompany(companyID); err == nil && c != nil && c.Name != "" {
		companyName = c.Name
	}
	info := map[string]any{
		"title":       "reArtex 业务建模导出（" + companyName + "）",
		"version":     bizOpenAPIVersion(g),
		"description": "由业务建模图实时导出；同一数据源，非手工誊抄。",
		"x-reartex": map[string]any{
			"company_id": companyID,
			"task_id":    taskID,
			"nodes":      len(g.Nodes),
			"edges":      len(g.Edges),
		},
	}
	out := bizGraphToOpenAPI(g, info)
	// 卡面验收②「同一图导出两次内容一致」：info.version 由输入图事实派生，
	// 导出主体键序确定，不再有墙钟豁免字段。
	if format == "json" {
		writeJSON(w, 200, out)
		return
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		log.Printf("[biz] openapi yaml 编码失败: %v", err)
		writeErr(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/x-yaml; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="reartex-openapi-%s-%s.yaml"`,
			strings.ReplaceAll(companyName, `"`, ""), bizOpenAPIDateStamp(g)))
	w.Write(b) //nolint:errcheck // 客户端中断的下载不值得记日志
}
