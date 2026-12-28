package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/ingestsanitize"
	"github.com/Autumn-27/artex/traffic"
	actool "github.com/Autumn-27/norma/tool"
)

// assetInterceptCandidates 提取一条待插入资产输入项的 域名/IP/URL 候选串，用于资产拦截匹配。
// URL 的 host 会拆出归类，使「只带 URL」的服务/端点资产也能被 域名/IP 规则命中。
func assetInterceptCandidates(item assetInputItem) (domains, ips, urls []string) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	add(&domains, item.Domain)
	for _, d := range item.BoundDomains {
		add(&domains, d)
	}
	add(&ips, item.IP)
	add(&ips, item.ServiceIP)
	add(&urls, item.URL)
	if item.URL != "" {
		if u, err := url.Parse(item.URL); err == nil {
			if h := u.Hostname(); h != "" {
				if net.ParseIP(h) != nil {
					add(&ips, h)
				} else {
					add(&domains, h)
				}
			}
		}
	}
	return domains, ips, urls
}

// assetGateRules 载入资产拦截闸门规则（拦截 = 全局 ∪ 任务级 block；允许 = 任务级 allow）。
// 与 server/task_scope_guard.go 同口径：任一读取失败一律上抛，由调用方 fail-closed
// 拒绝写入，绝不用 nil 规则集放行。
func assetGateRules(as *db.AssetStore, taskID int64) (blockRules, allowRules []db.AssetInterceptRule, err error) {
	if as == nil {
		return nil, nil, fmt.Errorf("资产存储未初始化，资产拦截闸门不可用")
	}
	blockRules, err = as.ListAssetInterceptRules()
	if err != nil {
		return nil, nil, fmt.Errorf("读取全局资产拦截规则失败（fail-closed）: %w", err)
	}
	if taskID > 0 {
		taskBlock, taskAllow, err := as.TaskInterceptRulesSplit(taskID)
		if err != nil {
			return nil, nil, fmt.Errorf("读取任务资产拦截规则失败（fail-closed）: %w", err)
		}
		blockRules = append(blockRules, taskBlock...)
		allowRules = taskAllow
	}
	return blockRules, allowRules, nil
}

// assetInputLabel 返回一条待插入资产的简短标识，用于拦截说明消息。
func assetInputLabel(item assetInputItem) string {
	typ := strings.TrimSpace(item.Type)
	var target string
	switch {
	case strings.TrimSpace(item.Domain) != "":
		target = strings.TrimSpace(item.Domain)
	case strings.TrimSpace(item.URL) != "":
		target = strings.TrimSpace(item.URL)
	case strings.TrimSpace(item.IP) != "":
		target = strings.TrimSpace(item.IP)
	case strings.TrimSpace(item.ServiceIP) != "":
		target = strings.TrimSpace(item.ServiceIP)
	default:
		target = "(未知)"
	}
	if typ != "" {
		return fmt.Sprintf("[%s] %s", typ, target)
	}
	return target
}

// ---------- T7（方案 v10 §6 三期）：外部来源字段消毒 ----------

// sanitizeAssetInput 对一条 insert_assets 输入项的文本字段过消毒链。
//
// insert_assets 是 agent 把【外部来源】发现（被动情报源、web 搜索结果、目标页
// 提取内容）落库的通道——字段值是不可信输入，可藏提示注入/控制字符。处理：
//   - HIGH 特征（明确注入形态）→ 丢整条（返回 false + 原因，fail-closed）；
//   - SOFT 特征 → 消毒后放行 + 告警留痕（log + ingestsanitize 计数）；
//   - 全部文本字段就地替换为消毒后的值（控制/零宽字符剥离，IP/域名的合法
//     形态不受影响）。结构化数值字段（port/status_code）不经文本消毒。
func sanitizeAssetInput(item *assetInputItem) (bool, string) {
	type strField struct {
		name string
		get  func() string
		set  func(string)
	}
	fields := []strField{
		{"domain", func() string { return item.Domain }, func(v string) { item.Domain = v }},
		{"icp", func() string { return item.ICP }, func(v string) { item.ICP = v }},
		{"record_type", func() string { return item.RecordType }, func(v string) { item.RecordType = v }},
		{"ip", func() string { return item.IP }, func(v string) { item.IP = v }},
		{"app_name", func() string { return item.AppName }, func(v string) { item.AppName = v }},
		{"bundle_id", func() string { return item.BundleID }, func(v string) { item.BundleID = v }},
		{"category", func() string { return item.Category }, func(v string) { item.Category = v }},
		{"description", func() string { return item.Description }, func(v string) { item.Description = v }},
		{"app_icp", func() string { return item.AppICP }, func(v string) { item.AppICP = v }},
		{"url", func() string { return item.URL }, func(v string) { item.URL = v }},
		{"page_title", func() string { return item.PageTitle }, func(v string) { item.PageTitle = v }},
		{"favicon_mmh3", func() string { return item.FaviconMMH3 }, func(v string) { item.FaviconMMH3 = v }},
		{"service_name", func() string { return item.ServiceName }, func(v string) { item.ServiceName = v }},
		{"service_ip", func() string { return item.ServiceIP }, func(v string) { item.ServiceIP = v }},
		{"method", func() string { return item.Method }, func(v string) { item.Method = v }},
	}
	for _, f := range fields {
		orig := f.get()
		if strings.TrimSpace(orig) == "" {
			continue
		}
		clean, action, err := ingestsanitize.Sanitize("insert_assets", []byte(orig))
		switch action {
		case ingestsanitize.ActionDropped:
			return false, fmt.Sprintf("字段 %s 消毒失败（%v）", f.name, err)
		case ingestsanitize.ActionWarned:
			log.Printf("[insert_assets] %s 字段 %s 命中注入软特征，消毒后放行", ingestsanitize.Marker("insert_assets"), f.name)
		}
		f.set(string(clean))
	}
	// 数组字段逐条消毒（丢失一条比丢整项轻；域名/DNS 记录/指纹不含逗号，逐条
	// 处理也不会拆散值）。
	for i, v := range item.RecordValue {
		clean, action, err := ingestsanitize.Sanitize("insert_assets", []byte(v))
		switch action {
		case ingestsanitize.ActionDropped:
			return false, fmt.Sprintf("字段 record_value[%d] 消毒失败（%v）", i, err)
		case ingestsanitize.ActionWarned:
			log.Printf("[insert_assets] %s 字段 record_value[%d] 命中注入软特征，消毒后放行", ingestsanitize.Marker("insert_assets"), i)
		}
		item.RecordValue[i] = string(clean)
	}
	for i, v := range item.BoundDomains {
		if clean, action, err := ingestsanitize.Sanitize("insert_assets", []byte(v)); action != ingestsanitize.ActionDropped {
			item.BoundDomains[i] = string(clean)
		} else {
			return false, fmt.Sprintf("字段 bound_domains[%d] 消毒失败（%v）", i, err)
		}
	}
	for i, v := range item.Technologies {
		if clean, action, err := ingestsanitize.Sanitize("insert_assets", []byte(v)); action != ingestsanitize.ActionDropped {
			item.Technologies[i] = string(clean)
		} else {
			return false, fmt.Sprintf("字段 technologies[%d] 消毒失败（%v）", i, err)
		}
	}
	return true, ""
}

// =====================================================================
// Unified asset insertion tools
// =====================================================================

// SetAssetStore wires the asset store and company store onto this ToolSet
// so the insert_assets, add_company_scope, and list_assets tools are active.
func (t *ToolSet) SetAssetStore(as *db.AssetStore, cs *db.CompanyStore) {
	t.as = as
	t.cs = cs
}

// assetInputItem is one element of the insert_assets "assets" array.
type assetInputItem struct {
	Type string `json:"type"` // root_domain|ip|subdomain|app|service|endpoint

	// ---- root_domain / subdomain ----
	Domain      string   `json:"domain"`
	ICP         string   `json:"icp"`
	RecordType  string   `json:"record_type"`
	RecordValue []string `json:"record_value"`

	// ---- ip ----
	IP           string           `json:"ip"`
	BoundDomains []string         `json:"bound_domains"`
	OpenPorts    []db.PortService `json:"open_ports"`

	// ---- app ----
	AppName     string `json:"app_name"`
	BundleID    string `json:"bundle_id"`
	Category    string `json:"category"`
	Description string `json:"description"`
	AppICP      string `json:"app_icp"`
	CompanyID   *int64 `json:"company_id"` // explicit company link (app only; others auto-attribute via scope)

	// ---- service (http) ----
	URL           string           `json:"url"`
	Technologies  []string         `json:"technologies"`
	StatusCode    *int             `json:"status_code"`
	ContentLength *int64           `json:"content_length"`
	PageTitle     string           `json:"page_title"`
	FaviconMMH3   string           `json:"favicon_mmh3"`
	Auth          []map[string]any `json:"auth"`
	ServiceName   string           `json:"service_name"`
	ServiceIP     string           `json:"service_ip"` // optional enrichment IP

	// ---- service (other) ----
	Port  int    `json:"port"`
	Proto string `json:"proto"`

	// ---- endpoint ----
	Method string           `json:"method"`
	Params []map[string]any `json:"params"`
}

// insertAssets is the unified insert_assets agent tool.
func (t *ToolSet) insertAssets() actool.CoreTool {
	return writeTool(
		"insert_assets",
		"批量登记新发现的资产，一次可混合多种类型（type 见枚举）。\n"+
			"各类型必填字段：root_domain→domain；ip→ip（须为 IPv4/IPv6，非主机名）；subdomain→domain；app→app_name；service(HTTP)→url；service(非HTTP)→service_name+port（ip/domain 至少填一个）；endpoint→url+method。其余字段含义见各自说明。\n"+
			"auth/technologies/params 为追加合并(append)，不覆盖原值。\n"+
			"返回：{results:[{index,id,type}], errors:[{index,error}]}",
		obj(map[string]any{
			// task_id 不暴露给模型：worker 归属哪个 task 由程序经 SetTaskID 权威赋值(见 handler)。
			"assets": map[string]any{
				"type":        "array",
				"description": "资产数组，每个元素对应一条资产记录",
				"items": obj(map[string]any{
					"type": map[string]any{
						"type":        "string",
						"enum":        []string{"root_domain", "ip", "subdomain", "app", "service", "endpoint"},
						"description": "资产类型",
					},
					// root_domain / subdomain
					"domain":      str("根域名或子域名（root_domain/subdomain 必填）"),
					"icp":         str("ICP 备案号（可选）"),
					"record_type": str("DNS 解析类型：A/AAAA/CNAME/MX 等（subdomain 可选）"),
					"record_value": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "DNS 解析值列表（subdomain 可选，如 [\"1.2.3.4\",\"2.3.4.5\"]）",
					},
					// ip
					"ip": str("IP 地址，必须是 IPv4/IPv6 地址，不能填主机名（主机名请用 type=subdomain 的 domain 字段）；ip 类型必填；service/endpoint 类型可填，用于关联 IP"),
					"bound_domains": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "该 IP 绑定的域名列表（ip 类型可选）",
					},
					"open_ports": map[string]any{
						"type":        "array",
						"description": "开放端口列表（ip 类型可选）",
						"items": obj(map[string]any{
							"port":    intp("端口号"),
							"service": str("服务名称，如 http/ssh/mysql 等（可选）"),
						}, "port"),
					},
					// app
					"app_name":    str("应用名称（app 类型必填）"),
					"bundle_id":   str("Bundle ID（app 类型可选）"),
					"category":    str("应用分类（可选）"),
					"description": str("应用描述（可选）"),
					"app_icp":     str("应用 ICP 备案（可选）"),
					"company_id":  intp("归属企业 id（app 类型可选；app 无法靠 scope 自动归因，需显式指定。id 由 add_company_scope 返回）"),
					// service (http)
					"url":         str("完整 URL，含协议和端口（HTTP 服务必填；service_type 自动设为 http）"),
					"status_code": intp("HTTP 响应状态码，如 200/301/403/404（可选）"),
					"content_length": map[string]any{
						"type":        "integer",
						"description": "HTTP 响应体字节数（可选）",
					},
					"page_title":   str("页面 <title> 内容（可选）"),
					"favicon_mmh3": str("favicon MMH3 哈希（可选）"),
					"technologies": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "指纹/技术栈列表，如 [\"Nginx\",\"Vue\",\"Bootstrap\"]（可选）",
					},
					"auth": map[string]any{
						"type":        "array",
						"description": "发现的认证信息列表，每条含 type/username/password 等字段（可选，追加不覆盖）",
						"items":       map[string]any{"type": "object"},
					},
					// service (other，非 HTTP)
					"service_name": str("服务名称，如 ssh/mysql/redis（service 非 HTTP 时必填）"),
					"port":         intp("端口号（service 非 HTTP 时必填）"),
					// endpoint
					"method": str("HTTP 方法：GET/POST/PUT/PATCH/DELETE 等（endpoint 必填）"),
					"params": map[string]any{
						"type":        "array",
						"description": "请求参数列表，每条含 location(query/body/header/path)/name/value/type（可选，追加不覆盖）",
						"items":       map[string]any{"type": "object"},
					},
				}, "type"),
			},
		}, "assets"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("insert_assets 未启用: AssetStore 未初始化"), nil
			}
			var a struct {
				Assets []assetInputItem `json:"assets"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			// task_id 由程序权威赋值(worker: SetTaskID)，不接受模型传入——避免模型漏传/错传
			// 导致资产未归任务或归错任务。无任务上下文的调用方(auto/pentest/chat)其 t.taskID=0。
			taskID := t.taskID

			type result struct {
				Index int    `json:"index"`
				ID    int64  `json:"id"`
				Type  string `json:"type"`
			}
			type errEntry struct {
				Index int    `json:"index"`
				Error string `json:"error"`
			}

			var results []result
			var errs []errEntry

			// 资产闸门规则一次性载入；读错即 fail-closed 拒绝整批写入
			// （与 server/task_scope_guard.go 的 guardTaskScopeInputs 同口径）。
			blockRules, allowRules, err := assetGateRules(t.as, taskID)
			if err != nil {
				return actool.Errorf("资产拦截闸门不可用，已拒绝写入：" + err.Error()), nil
			}

			for i, item := range a.Assets {
				// 资产闸门：先拦截后允许，被拒的资产禁止插入（跳过 Upsert 及后续副作用）。
				domains, ips, urls := assetInterceptCandidates(item)
				if d := db.EvaluateAssetGate(blockRules, allowRules, domains, ips, urls); !d.Allowed {
					errs = append(errs, errEntry{
						Index: i,
						Error: fmt.Sprintf("资产 %s %s，已禁止插入", assetInputLabel(item), d.Reason),
					})
					continue
				}

				// T7（方案 v10 §6 三期）：外部来源消毒——本工具是 agent 把外部
				// 发现（被动情报源/web 搜索/目标页提取）落库的通道，文本字段先过
				// 消毒链：HIGH 注入特征丢该条；SOFT 消毒后放行并告警留痕。
				if ok, dropReason := sanitizeAssetInput(&item); !ok {
					errs = append(errs, errEntry{
						Index: i,
						Error: fmt.Sprintf("资产 %s %s", assetInputLabel(item), dropReason),
					})
					continue
				}

				typ := strings.TrimSpace(item.Type)
				var id int64
				var err error

				switch typ {
				case "root_domain":
					id, err = t.as.UpsertRootDomain(db.UpsertRootDomainReq{
						Domain: item.Domain,
						ICP:    item.ICP,
						TaskID: taskID,
					})

				case "ip":
					id, err = t.as.UpsertIP(db.UpsertIPReq{
						IP:           item.IP,
						BoundDomains: item.BoundDomains,
						OpenPorts:    item.OpenPorts,
						TaskID:       taskID,
					})

				case "subdomain":
					id, err = t.as.UpsertSubdomain(db.UpsertSubdomainReq{
						Domain:      item.Domain,
						RecordType:  item.RecordType,
						RecordValue: item.RecordValue,
						ICP:         item.ICP,
						TaskID:      taskID,
					})

				case "app":
					id, err = t.as.UpsertApp(db.UpsertAppReq{
						Name:        item.AppName,
						BundleID:    item.BundleID,
						Category:    item.Category,
						Description: item.Description,
						ICP:         item.AppICP,
						CompanyID:   item.CompanyID,
						TaskID:      taskID,
					})

				case "service":
					// distinguish HTTP vs other by presence of url
					if item.URL != "" {
						// agent may send "ip" or "service_ip" for the enrichment IP; accept both
						svcIP := item.ServiceIP
						if svcIP == "" {
							svcIP = item.IP
						}
						id, err = t.as.UpsertHTTPService(db.UpsertHTTPServiceReq{
							URL:           item.URL,
							Technologies:  item.Technologies,
							StatusCode:    item.StatusCode,
							ContentLength: item.ContentLength,
							PageTitle:     item.PageTitle,
							FaviconMMH3:   item.FaviconMMH3,
							Auth:          item.Auth,
							IP:            svcIP,
							TaskID:        taskID,
						})
					} else {
						id, err = t.as.UpsertOtherService(db.UpsertOtherServiceReq{
							Domain:      item.Domain,
							IP:          item.IP,
							Port:        item.Port,
							ServiceName: item.ServiceName,
							Auth:        item.Auth,
							TaskID:      taskID,
						})
					}

				case "endpoint":
					id, err = t.as.UpsertEndpoint(db.UpsertEndpointReq{
						URL:    item.URL,
						Method: item.Method,
						Params: item.Params,
						IP:     item.ServiceIP,
						TaskID: taskID,
					})

				default:
					errs = append(errs, errEntry{Index: i, Error: "unknown type: " + typ})
					continue
				}

				if err != nil {
					errs = append(errs, errEntry{Index: i, Error: err.Error()})
					continue
				}
				results = append(results, result{Index: i, ID: id, Type: typ})
				t.writes.Assets++
				// 自动入测试范围(source='auto')：只对 worker 顶层显式插入的这一项，按其
				// 类型加保守范围；side-effect 派生的资产不经此处，故范围不盲目扩大。taskID=0 时无操作。
				// 与覆盖度开关无关：task_scope 是任务的范围边界(list/查询的过滤基准)，
				// 覆盖度开关只决定要不要把它当分母去算指标，不决定要不要累积范围本身。
				// 顺序有讲究：范围必须先落库，锚点写入才可能通过范围判定（锚点只允许
				// 落在范围内的资产，见 ToolSet.anchorOwner）。
				{
					svcIP := item.ServiceIP
					if svcIP == "" {
						svcIP = item.IP
					}
					if err := t.as.AddAutoScope(taskID, typ, item.Domain, item.URL, svcIP); err == nil {
						// EGRESS-CACHE-INVALIDATE-1：资产已入范围 ⇒ 立刻清出网允许集缓存，
						// 不等 10s TTL，避免紧接着访问新资产被假 scope_deny。
						traffic.InvalidateEgressHosts(taskID)
					}
				}
				t.anchorOwner(id)
				if taskID > 0 {
					var sourceNodeID *int64
					if t.ownerNode > 0 {
						nodeID := t.ownerNode
						sourceNodeID = &nodeID
					}
					summary := "Agent 通过 insert_assets 登记"
					if t.ownerNode > 0 {
						summary = fmt.Sprintf("Worker 意图 #%d 通过 insert_assets 登记", t.ownerNode)
					}
					_ = t.as.SetTaskAssetSource(taskID, id, "agent", summary, sourceNodeID)
				}
			}

			return jsonResult(map[string]any{
				"results": results,
				"errors":  errs,
			})
		},
	)
}

// importAssetsFromFile 从工作区的 xlsx/csv 文件提取真实资产并入库（E2-5，方案
// v10 §9）：解析文件内容得到 host/IP，逐条走 UpsertSubdomain/UpsertIP（db 层
// 域名校验兜底），关联当前任务。这是「文件里的资产」的正规通路——不要再把
// 文件名塞进 insert_assets 的 domain。
func (t *ToolSet) importAssetsFromFile() actool.CoreTool {
	return writeTool("import_assets_from_file", "从 xlsx/csv 文件提取资产（域名/IP/URL）并登记到当前任务。传文件的工作区绝对路径（上传文件在 <工作区>/uploads/ 下）。文件名本身不是资产——本工具解析文件【内容】；解析出的每条都会过域名校验。返回 imported/skipped 计数与样例。", obj(map[string]any{
		"path": str("xlsx/csv 文件的工作区绝对路径"),
	}, "path"), func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
		var a struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(in, &a); err != nil {
			return actool.Errorf(err.Error()), nil
		}
		if t.as == nil {
			return actool.Errorf("资产存储不可用"), nil
		}
		path := strings.TrimSpace(a.Path)
		hits, err := ParseTabularHostsCtx(ctx, path)
		if err != nil {
			log.Printf("[agent] import_assets_from_file 解析失败 path=%s: %v", path, err)
			return actool.Errorf("解析失败: " + err.Error()), nil
		}
		// P1-8：与 insert_assets 同一套资产拦截闸门；读错或任一命中拦截即整批
		// 拒绝，不落库任何一行（不存在「文件导入绕过闸门」的逃生口）。
		blockRules, allowRules, err := assetGateRules(t.as, t.taskID)
		if err != nil {
			return actool.Errorf("资产拦截闸门不可用，已拒绝导入：" + err.Error()), nil
		}
		var denied []string
		for _, h := range hits {
			var domains, ips, urls []string
			if h.Kind == "ip" || net.ParseIP(h.Host) != nil {
				ips = append(ips, h.Host)
			} else {
				domains = append(domains, h.Host)
			}
			if h.Kind == "url" && strings.HasPrefix(strings.ToLower(h.Raw), "http") {
				urls = append(urls, h.Raw)
			}
			if d := db.EvaluateAssetGate(blockRules, allowRules, domains, ips, urls); !d.Allowed {
				msg := fmt.Sprintf("%s：%s", h.Host, d.Reason)
				denied = append(denied, msg)
				if len(denied) <= 5 {
					log.Printf("[agent] import_assets_from_file 资产闸门拒绝 %s: %s", h.Host, d.Reason)
				}
			}
		}
		if len(denied) > 0 {
			detail := strings.Join(denied, "; ")
			if len(denied) > 5 {
				detail += fmt.Sprintf("（另有 %d 条被拒）", len(denied)-5)
			}
			return actool.Errorf(fmt.Sprintf("资产拦截闸门拒绝导入（%d 条被拒，未写入任何资产）: %s", len(denied), detail)), nil
		}
		imported, skipped := 0, 0
		sample := []string{}
		skippedNotes := []string{}
		for _, h := range hits {
			// 与 insert_assets 同口径：资产入库成功后按类型补保守自动范围，
			// 并立即清出网允许集缓存（不等 10s TTL），否则紧接着访问新资产会被假 scope_deny。
			scopeType, scopeIP, scopeDomain := "subdomain", "", h.Host
			if h.Kind == "ip" {
				scopeType, scopeIP, scopeDomain = "ip", h.Host, ""
			}
			switch h.Kind {
			case "ip":
				if _, err := t.as.UpsertIP(db.UpsertIPReq{IP: h.Host, TaskID: t.taskID}); err != nil {
					skipped++
					if len(skippedNotes) < 5 {
						skippedNotes = append(skippedNotes, h.Host+": "+err.Error())
					}
					continue
				}
			default: // domain | url → subdomain（副作用自动建根域，域名校验在 db 层）
				if _, err := t.as.UpsertSubdomain(db.UpsertSubdomainReq{Domain: h.Host, TaskID: t.taskID}); err != nil {
					skipped++
					if len(skippedNotes) < 5 {
						skippedNotes = append(skippedNotes, h.Host+": "+err.Error())
					}
					continue
				}
			}
			if err := t.as.AddAutoScope(t.taskID, scopeType, scopeDomain, h.Raw, scopeIP); err == nil {
				traffic.InvalidateEgressHosts(t.taskID)
			}
			imported++
			if len(sample) < 10 {
				sample = append(sample, h.Host)
			}
		}
		t.writes.Assets += imported
		return jsonResult(map[string]any{
			"imported": imported, "skipped": skipped, "sample": sample, "skipped_notes": skippedNotes,
			"note": "已关联当前任务；根域名由子域名副作用自动补建",
		})
	})
}

// addCompanyScope writes to company_scope table and triggers asset attribution.
func (t *ToolSet) addCompanyScope() actool.CoreTool {
	return writeTool(
		"add_company_scope",
		"把域名/IP/CIDR/ICP备案/企业关键词加入某公司的【资产范围】——域名、网络和ICP会自动认领命中的资产，关键词只提供给Agent作为范围提示。\n"+
			"公司名唯一：company 不存在则新建，已存在则复用(只把范围并进去)。\n"+
			"scope 一行一条，系统自动识别：根域名 / URL / 单个 IP / CIDR 网段 / ICP备案 / 企业关键词。\n"+
			"务必给 reason 说明归属依据(whois/证书/ASN 等)。\n"+
			"护栏：拒绝裸 TLD 与过宽网段(IPv4前缀需为/16-/32、IPv6前缀需为/32-/128)，非法行会被跳过并在 errors 返回。",
		obj(map[string]any{
			"company": str("公司名(不存在则新建、存在则复用；名称唯一)"),
			"scope":   str("资产范围，一行一条：域名 / URL / IP / CIDR / ICP备案 / 企业关键词"),
			"reason":  str("归属依据(证据/来源)，务必填写"),
			"logo":    str("公司图标 URL(可选；仅新建公司时生效)"),
		}, "company", "scope"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.cs == nil {
				return actool.Errorf("add_company_scope 未启用: CompanyStore 未初始化"), nil
			}
			var a struct {
				Company string `json:"company"`
				Scope   string `json:"scope"`
				Reason  string `json:"reason"`
				Logo    string `json:"logo"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if strings.TrimSpace(a.Company) == "" {
				return actool.Errorf("company 不能为空"), nil
			}
			companyID, _, err := t.cs.UpsertCompany(a.Company, a.Logo)
			if err != nil {
				return actool.Errorf("创建/获取公司失败: " + err.Error()), nil
			}
			lines := splitLines(a.Scope)
			added, skipped, invalid, errMsgs := t.cs.AddScope(companyID, lines, a.Reason)
			out := map[string]any{
				"company_id": companyID,
				"added":      added,
				"skipped":    skipped,
				"invalid":    invalid,
			}
			if len(errMsgs) > 0 {
				out["errors"] = errMsgs
			}
			return jsonResult(out)
		},
	)
}

// addTaskScope lets the plan agent add test scope to THE CURRENT TASK — the coverage
// denominator and the task's authorization edge. Worker discoveries are auto-scoped
// (precise host) by insertAssets; this tool is for DELIBERATELY WIDENING: pull a whole
// root domain or whole company into scope, or add a specific subdomain / ip.
func (t *ToolSet) addTaskScope() actool.CoreTool {
	return writeTool(
		"add_task_scope",
		"把测试范围加入【本任务】——这是本任务的授权边界，也是资产测试覆盖度的分母。\n"+
			"kind 支持：company(整个公司名下资产) / root_domain(整个根域，含所有子域) / subdomain(单个精确子域) / ip / cidr / icp / keyword。\n"+
			"说明：worker 逐个碰到的主机会被系统【自动】加进范围(精确子域)；本工具用于【主动扩大】——把整个根域/整个公司纳入，或补充指定某子域/IP。\n"+
			"value：company 传公司名或 id(公司须已存在)；root_domain/subdomain 传域名；ip/cidr 传 IP 或网段；icp/keyword 传备案号或企业关键词。\n"+
			"务必给 reason 说明依据(可审计)。多条用 entries 数组。",
		obj(map[string]any{
			"entries": map[string]any{"type": "array", "description": "批量：[{kind, value}]。kind∈company/root_domain/subdomain/ip/cidr/icp/keyword。", "items": map[string]any{"type": "object"}},
			"kind":    str("[单条] company / root_domain / subdomain / ip / cidr / icp / keyword"),
			"value":   str("[单条] 公司名或id / 域名 / IP / CIDR / ICP / 关键词"),
			"reason":  str("加入依据(用于审计)，务必填写"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("add_task_scope 未启用: AssetStore 未初始化"), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf("add_task_scope 需要任务上下文(当前无 task)"), nil
			}
			type scopeEntry struct {
				Kind  string `json:"kind"`
				Value string `json:"value"`
			}
			var a struct {
				Entries    []scopeEntry `json:"entries"`
				scopeEntry              // 单条模式
				Reason     string       `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			items := a.Entries
			if len(items) == 0 {
				items = []scopeEntry{a.scopeEntry}
			}
			var added []map[string]any
			errs := map[string]string{}
			for i, e := range items {
				ts, err := t.as.AddAgentScope(t.taskID, strings.TrimSpace(e.Kind), e.Value, a.Reason, "agent")
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				added = append(added, map[string]any{"kind": ts.Kind, "domain": ts.Domain, "net": ts.Net, "value": ts.Value, "company_id": ts.CompanyID})
			}
			out := map[string]any{"added": added}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		},
	)
}

// listUntestedAssets lets the plan agent pull the current + directly inherited
// scope's not-yet-tested assets on demand (filter by type, paginated).
func (t *ToolSet) listUntestedAssets() actool.CoreTool {
	return readTool(
		"list_untested_assets",
		"查询【本任务及直接关联任务】范围内、还没被事实锚点覆盖的资产（关联范围只读，供你自己判断要不要补测，不代替你决策）。\n"+
			"可选按资产类型过滤：root_domain/subdomain/service/app/endpoint/ip。\n"+
			"分页：page 从 1 起、page_size 默认 10。返回 {assets:[{id,type,label}], total, page, page_size}。仅任务上下文可用。",
		obj(map[string]any{
			"type":      str("资产类型过滤（可选）：root_domain/subdomain/service/app/endpoint/ip"),
			"page":      intp("页码，从 1 起（默认 1）"),
			"page_size": intp("每页数量（默认 10）"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("list_untested_assets 未启用: AssetStore 未初始化"), nil
			}
			if t.taskID <= 0 || t.ts == nil {
				return actool.Errorf("list_untested_assets 需要任务上下文"), nil
			}
			var a struct {
				Type     string `json:"type"`
				Page     int    `json:"page"`
				PageSize int    `json:"page_size"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Page <= 0 {
				a.Page = 1
			}
			if a.PageSize <= 0 {
				a.PageSize = 10
			}
			offset := (a.Page - 1) * a.PageSize
			assets, total, err := t.as.ListUntestedAssetsWithSources(t.taskID, strings.TrimSpace(a.Type), a.PageSize, offset)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(map[string]any{
				"assets": assets, "total": total, "page": a.Page, "page_size": a.PageSize,
			})
		},
	)
}

// listAssets lets an agent query the asset table.
func (t *ToolSet) listAssets() actool.CoreTool {
	return readTool(
		"list_assets",
		"查询资产库：DSL 表达式搜索，或按 id/ids 直取；支持分页。只返回【本任务及直接关联任务】测试范围内的资产。\n"+
			"DSL：field=value 模糊(ILIKE) | field==value 精确 | field!=value 排除 | 数字字段支持 > >= < <= | 裸词=全文模糊；AND/OR 组合(AND 优先级高)，可用括号分组。资产类型用独立 type 参数，不写进 DSL。\n"+
			"未传 id/ids 时 dsl 必须非空（不允许无条件全量查询）。\n"+
			"可用字段：domain(根/子/服务域名)、root_domain、ip、url、page_title、icp、service_name、app_name、method(如 GET/POST)、service_type(http|other)、record_type(如 A/CNAME)、technology(数组，=模糊 ==精确)、port/status_code/company_id(整数)。\n"+
			"示例：status_code>=400 AND technology=shiro ；(port==80 OR port==443) AND technology=nginx",
		obj(map[string]any{
			"dsl":    str(`DSL 查询表达式（语法/字段见工具描述）。未传 id/ids 时必须非空。`),
			"type":   str("资产类型过滤：root_domain|ip|subdomain|app|service|endpoint（独立字段，可与 dsl 叠加；单独 type 不足以查询，仍需 dsl）"),
			"id":     intp("直接按单个资产 id 取（可选，与 dsl/type 互斥）"),
			"ids":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "直接按多个资产 id 取（可选，与 dsl/type 互斥）"},
			"limit":  intp("返回上限，默认 10（可选）"),
			"offset": intp("分页偏移，默认 0（可选）"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("list_assets 未启用: AssetStore 未初始化"), nil
			}
			var a struct {
				DSL    string  `json:"dsl"`
				Type   string  `json:"type"`
				ID     int64   `json:"id"`
				IDs    []int64 `json:"ids"`
				Limit  int     `json:"limit"`
				Offset int     `json:"offset"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Limit <= 0 {
				a.Limit = 10
			}

			var assets []*db.Asset
			var err error
			switch {
			case a.ID > 0:
				assets, err = t.as.GetByIDsInScope(t.taskID, []int64{a.ID})
			case len(a.IDs) > 0:
				assets, err = t.as.GetByIDsInScope(t.taskID, a.IDs)
			case a.DSL != "":
				assets, err = t.as.QueryDSLInScope(a.DSL, a.Type, t.taskID, a.Limit, a.Offset)
			default:
				return actool.Errorf("未传 id/ids 时 dsl 不能为空：不允许无条件查询全部资产，请提供查询条件"), nil
			}
			if err != nil {
				return actool.Errorf("DSL 错误: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"count":  len(assets),
				"assets": assets,
			})
		},
	)
}

// listCompanies lets an agent enumerate companies (企业) with their scope + asset count.
func (t *ToolSet) listCompanies() actool.CoreTool {
	return readTool(
		"list_companies",
		"列出资产库中的【企业/公司】及其资产范围(scope)与已归属资产数。用于查看有哪些公司、"+
			"拿到 company_id（insert_assets 关联 app、list_assets 按 company_id 过滤时用）。"+
			"可选 search 按公司名模糊过滤(不区分大小写)，留空返回全部。",
		obj(map[string]any{
			"search": str("按公司名模糊过滤(可选，不区分大小写)；留空返回全部"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if t.cs == nil {
				return actool.Errorf("list_companies 未启用: CompanyStore 未初始化"), nil
			}
			var a struct {
				Search string `json:"search"`
			}
			_ = json.Unmarshal(in, &a)
			cos, err := t.cs.ListCompanies()
			if err != nil {
				return actool.Errorf("查询公司失败: " + err.Error()), nil
			}
			// B-1：只枚举当前任务已授权的企业；无任务身份时 fail-closed 返回空清单，
			// 不让模型枚举全库 company_id 去构造跨企业 scope。
			taskID := t.taskID
			if taskID <= 0 {
				taskID = RunInfoFrom(ctx).TaskID
			}
			allowed := map[int64]bool{}
			if taskID > 0 && t.memoryDB != nil {
				ids, serr := t.memoryDB.TaskCompanyIDs(taskID)
				if serr != nil {
					return actool.Errorf("读取任务企业授权范围失败: " + serr.Error()), nil
				}
				for _, id := range ids {
					allowed[id] = true
				}
			}
			q := strings.ToLower(strings.TrimSpace(a.Search))
			type companyOut struct {
				ID         int64    `json:"id"`
				Name       string   `json:"name"`
				AssetCount int      `json:"asset_count"`
				Scope      []string `json:"scope"`
			}
			out := make([]companyOut, 0, len(cos))
			for _, c := range cos {
				if !allowed[c.ID] {
					continue
				}
				if q != "" && !strings.Contains(strings.ToLower(c.Name), q) {
					continue
				}
				scope := make([]string, 0, len(c.Scope))
				for _, r := range c.Scope {
					scope = append(scope, r.Raw)
				}
				out = append(out, companyOut{ID: c.ID, Name: c.Name, AssetCount: c.AssetCount, Scope: scope})
			}
			return jsonResult(map[string]any{"count": len(out), "companies": out})
		},
	)
}

// splitLines splits a multi-line string into non-empty trimmed lines.
func splitLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// WorkerTools returns the tool set for a work agent.
func (t *ToolSet) WorkerTools() []actool.CoreTool {
	return []actool.CoreTool{
		// list_findings 保留：报漏洞前先查本任务已确认漏洞，避免重复上报同一漏洞。
		t.listFindings(),
		t.findingPreflight(), t.addFinding(), t.recordFact(),
		// asset management (handlers guard nil store internally)。
		// add_company_scope 不给 worker：定义企业资产范围属规划/主控/Auto 的职责，worker 只执行探索。
		// E1-5（方案 v10 §9）：add_task_scope 恢复给 worker——横向扩权的执行端在
		// worker（遇到范围闸才知道要扩什么）；它仍是 Tier3+「大扩权」种类，走
		// ask 人工批准 + 扩张预算上限，不是自由放权。
		t.addTaskScope(), t.insertAssets(), t.listAssets(),
		// E2-5：文件资产导入（xlsx/csv → 真实 host/IP），「文件名≠域名」的正规通路。
		t.importAssetsFromFile(),
		// 跨 work 回看：worker 也可复用其他 work 的观察，避免重复劳动。
		// search_all_worker_traces：不必先知道 intent_id，按关键字全局捞命中步骤；
		// get_worker_trace：锁定某条 work 后列步骤/就地搜/取完整内容。
		t.searchAllWorkerTraces(), t.getWorkerTrace(),
		// node_detail：worker 拿到 intent_id/节点 id 后可查该节点完整详情（配合上面的回看）。
		t.nodeDetail(),
		// 进度回执：对话会被压缩 ⇒ 进度只活在对话里就会被压缩抹掉（模型会重做已完成的
		// 步骤，外部看起来像任务卡住）。回执落库，不随上下文消失。
		t.recordProgress(), t.listProgressReceipts(),
		// 记忆层（方案 B）：追加一条 / 导出索引。
		t.rememberTool(), t.recallMemoryTool(),
		// message_group（设计 §1 Tier 2 ④）：向本任务绑定的任务大厅群信箱投递消息
		// （进展汇报/请求决策，可定向）。Tier2 结构化写；出口过消毒链；准入在存储层。
		t.messageGroupTool(),
		// G-09 情境瘦身：全量态势不再随启动消息整包下发 ⇒ graph_overview 进 worker
		// 工具面（按需拉取，拉取记 meter）；http_probe 批量存活检测（50/批，逐项
		// 隔离，出网走任务范围三段判据）。
		t.graphOverview(), t.httpProbeTool(),
		// 以下工具仍【不给】worker，只留给 planner/main（读上下文、跨 work 复盘是规划职责，
		// worker 只做单条意图的执行与写回）：list_facts / list_companies / list_worker_traces。
	}
}

// MainAgentTools returns the human-interface tool set.
func (t *ToolSet) MainAgentTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.graphOverview(), t.listFindings(), t.listFacts(), t.nodeDetail(), t.reviewFactTool(),
		t.expandDigest(), // cold-digest §6.1
		t.getWorkerOutput(), t.getWorkerTrace(), t.searchAllWorkerTraces(), t.addHint(), t.addIntent(),
		// steer_work：人可对某条正在运行的意图(work)实时注入纠偏指令（不打断、不丢进展）。
		t.steerWorkTool(),
		// set_goals：人可在运行时给本任务补一个新的最终目标（规划者据此重判是否达成）。
		t.setGoals(),
		// set_constraints：人可在运行时给本任务补/改操作约束（allow/deny），约束 planner/worker 的探索边界。
		t.setConstraints(),
		// asset management (handlers guard nil store internally)
		t.insertAssets(), t.addCompanyScope(), t.listAssets(),
		t.findingPreflight(), t.addFinding(), t.recordFact(),
		t.addTaskScope(),
		// list_untested_assets：按需查本任务范围内未测资产(类型+分页)，自行决定补测。
		t.listUntestedAssets(),
		// 进度回执 + 记忆层：主控侧同样需要「记住做到哪了」与「读回记忆索引」。
		t.recordProgress(), t.listProgressReceipts(),
		t.rememberTool(), t.recallMemoryTool(),
		// 复核：给一条 finding 下验证裁决（裁决本身由确定性层做，见 validate_finding 的说明）。
		t.validateFindingTool(),
	}
}

// AllDomainTools returns the union of all domain tools across all agent types,
// deduped by name (mainagent order wins). Used by the server to build a registry
// for injecting domain tools into agents (Auto, custom) that don't own a per-task
// ToolSet. The caller provides real stores; tools are callable at taskID=0 scope.
//
// 它还包含【不属于任何执行 agent 基础工具集】的顾问型工具（当前只有对抗复核队列
// 这两个）：redteam 是 chat 型 agent（role=assistant），它没有自己的 ToolSet，
// 工具全靠 tools 表的绑定 + 本注册表注入 —— 不在这里就够不着。
func (t *ToolSet) AllDomainTools() []actool.CoreTool {
	seen := map[string]bool{}
	var out []actool.CoreTool
	all := append(append(t.MainAgentTools(), t.PlannerTools()...), t.WorkerTools()...)
	all = append(all, t.listAdversarialReviewPending(), t.submitAdversarialReviewResult())
	for _, tool := range all {
		if !seen[tool.Name()] {
			seen[tool.Name()] = true
			out = append(out, tool)
		}
	}
	return out
}
