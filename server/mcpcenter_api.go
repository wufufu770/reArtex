package server

// K-03（0.15.229）MCP 与插件中心 HTTP 面。
//
// 服务器 CRUD/工具清单/刷新（发现）的语义面已存在（/api/mcp 五条，server_mgmt.go
// ——现状核对结论：中心化管理的服务器半边是补路由别名不是重写）；本文件的真实
// 增量是【插件半边】：插件注册表 CRUD + 插件前端加载门 + 中心聚合读面。
//
// 纪律（卡面口径）：
//   - 插件前端只允许本站同源相对路径（db.ValidatePluginFrontendEntry 在 Save 前
//     硬校验），/frontend 端点只在插件启用时回入口——iframe 加载门前置校验
//     「启用状态 + operator 权限」（operator 权限由 requireAuth 覆盖，所有路由
//     都在它之内）；
//   - MCP 工具调用的审计/SoD 沿用现有管道（工具调用面不经本文件——发现与
//     调用分离，调用仍走 enforceToolPolicy→guardPanic→SoD executor），本文件
//     只落 operator 配置面的审计（插件增改删/手动发现）；
//   - stdio 命令白名单继续在连接期把关（mcpdiscover.go validateStdioCommand，
//     本层不重复）；插件行不带命令与凭据。

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// mcpCenterRoutes 注册 /api/mcp/center/*、/api/mcp/servers*（别名）与插件路由。
func (s *Server) mcpCenterRoutes(mux *http.ServeMux) {
	// 中心聚合读面（服务器+工具数+插件数一次拿齐）。
	mux.HandleFunc("GET /api/mcp/center", s.mcpCenterHandler)
	// 卡面路由别名（语义复用既有处理器——服务器半边不重写）。
	mux.HandleFunc("GET /api/mcp/servers", s.mcpServersCenterHandler)
	mux.HandleFunc("POST /api/mcp/servers/{id}/discover", s.mcpDiscoverCenterHandler)
	// 插件半边（真增量）。
	mux.HandleFunc("GET /api/mcp/plugins", s.mcpPluginsHandler)
	mux.HandleFunc("POST /api/mcp/plugins", s.mcpPluginSaveHandler)
	mux.HandleFunc("DELETE /api/mcp/plugins/{id}", s.mcpPluginDeleteHandler)
	mux.HandleFunc("GET /api/mcp/plugins/{id}/frontend", s.mcpPluginFrontendHandler)
}

// mcpCenterHandler 处理 GET /api/mcp/center：服务器列表（传输/启用/缓存工具数）
// + 插件列表——中心页一次取齐。
func (s *Server) mcpCenterHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	servers, err := pg.ListMCP()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	counts, err := pg.MCPToolCounts()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	type centerServer struct {
		db.MCPServer
		ToolCount int `json:"tool_count"`
	}
	rows := []centerServer{}
	for _, m := range servers {
		rows = append(rows, centerServer{MCPServer: mcpPublicRow(m), ToolCount: counts[m.ID]})
	}
	plugins, err := pg.ListMCPPlugins()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": rows, "plugins": plugins})
}

// mcpServersCenterHandler 处理 GET /api/mcp/servers（卡面别名 → ListMCP）。
func (s *Server) mcpServersCenterHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	servers, err := pg.ListMCP()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	pub := make([]db.MCPServer, 0, len(servers))
	for _, m := range servers {
		pub = append(pub, mcpPublicRow(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": pub})
}

// mcpRedactCenterURL 返回可安全落日志/回给前端的 URL 形态：剥掉 userinfo 与 query
// （常含 Basic 口令、api_key/token）以及 fragment，仅保留 scheme/host/path 供排障。
// 名字刻意与 server/external_channels.go 的 redactExternalURL 区分：后者连 path
// 一并砍掉，中心页需要保留 path 供排障，两者不可互相覆盖。
func mcpRedactCenterURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return "(URL 解析失败，已省略)"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// mcpPublicRow 是中心读面回给前端的行：**不回显 env、URL 凭据与 env_file 路径**。
// mcp_servers.env 存的是明文 JSON（BASE 既有行为，常放 API token——与卡面「环境
// 变量不得含凭据明文」的纪律相悖，已登记为遗留）；url 可能内嵌 user:pass@ 或
// ?token= 查询凭据；env_file 是凭据文件路径。中心页均用不到，统一脱敏后再广播。
// 需要编辑 env 的编辑面仍是既有 GET/POST /api/mcp（本函数不动它）。
func mcpPublicRow(m *db.MCPServer) db.MCPServer {
	row := *m
	row.Env = json.RawMessage(`{}`)
	row.URL = mcpRedactCenterURL(m.URL)
	row.EnvFile = ""
	return row
}

// mcpDiscoverCenterHandler 处理 POST /api/mcp/servers/{id}/discover（卡面别名
// → 与 pgRefreshMCP 同一发现/缓存路径；带审计留痕）。
func (s *Server) mcpDiscoverCenterHandler(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	all, err := pg.ListMCP()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	var target *db.MCPServer
	for _, m := range all {
		if m.ID == id {
			target = m
			break
		}
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, "MCP 不存在")
		return
	}
	// 与 pgRefreshMCP 同语义：手动发现 = 用户明确要求再试 ⇒ 先清该 server 的
	// 连接失败冷却，否则发现成功后 agent 装配仍会把它跳过到冷却窗自然到期。
	mcpFailUntil.Delete(target.Name)
	if err := s.discoverAndCacheMCP(r.Context(), target); err != nil {
		log.Printf("[mcp-center] 工具发现失败（%s）: %v", redactExternalURL(target.URL), err)
		writeErr(w, http.StatusBadGateway, "工具发现失败："+llmRedact(err.Error(), ""))
		return
	}
	tools, _ := pg.MCPToolsDetailed(id)
	s.auditMCP("mcp_discovered", map[string]any{"server": target.Name, "tools": len(tools)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": tools})
}

// mcpPluginsHandler 处理 GET /api/mcp/plugins。
func (s *Server) mcpPluginsHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	plugins, err := pg.ListMCPPlugins()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": plugins})
}

// mcpPluginSaveHandler 处理 POST /api/mcp/plugins（name 相同即更新；入口路径
// 硬校验在 db 层 SaveMCPPlugin——http(s)://、//、.. 一律拒绝）。
func (s *Server) mcpPluginSaveHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var body struct {
		Name          string `json:"name"`
		Version       string `json:"version"`
		ServerID      int64  `json:"server_id"`
		FrontendEntry string `json:"frontend_entry"`
		Enabled       *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "name 必填")
		return
	}
	// 仅显式提供 enabled 才变更启用态；缺省更新已有插件时保持原值（新建默认 true），
	// 否则更新一个已禁用插件会被静默重新启用。读失败按 fail-closed 拒绝，不回落 true。
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	} else {
		all, err := pg.ListMCPPlugins()
		if err != nil {
			log.Printf("[mcp-center] 后端读操作失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
			return
		}
		for _, p := range all {
			if p.Name == name {
				enabled = p.Enabled
				break
			}
		}
	}
	id, err := pg.SaveMCPPlugin(&db.MCPPlugin{
		Name: name, Version: strings.TrimSpace(body.Version),
		ServerID: body.ServerID, FrontendEntry: strings.TrimSpace(body.FrontendEntry), Enabled: enabled,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	agent.InvalidateAssembly()
	s.auditMCP("mcp_plugin_saved", map[string]any{"id": id, "name": body.Name, "entry": body.FrontendEntry, "enabled": enabled})
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// mcpPluginDeleteHandler 处理 DELETE /api/mcp/plugins/{id}。
func (s *Server) mcpPluginDeleteHandler(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if err := pg.DeleteMCPPlugin(id); err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	s.auditMCP("mcp_plugin_deleted", map[string]any{"id": id})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// mcpPluginFrontendHandler 处理 GET /api/mcp/plugins/{id}/frontend——插件前端
// 加载门：启用 + operator 权限（requireAuth）+ 入口同源相对（存的行已经过
// Save 硬校验，此处双保险再验一次才回入口）。停用/校验失败一律不回入口。
func (s *Server) mcpPluginFrontendHandler(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	enabled, err := pg.MCPPluginEnabled(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "插件不存在")
		return
	}
	plugins, err := pg.ListMCPPlugins()
	if err != nil {
		log.Printf("[mcp-center] 后端读操作失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "服务暂时不可用")
		return
	}
	var entry string
	for _, p := range plugins {
		if p.ID == id {
			entry = p.FrontendEntry
			break
		}
	}
	if !enabled {
		writeErr(w, http.StatusForbidden, "插件已停用——前端入口不放行")
		return
	}
	if verr := db.ValidatePluginFrontendEntry(entry); verr != nil || !sameOriginPluginEntry(entry) {
		writeErr(w, http.StatusForbidden, "插件前端入口不可用（空或非站内相对路径）")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entry": entry})
}

// sameOriginPluginEntry 是 /frontend 加载门的独立复核（与 db.ValidatePluginFrontendEntry 同规则）：
// 单 / 开头的站内相对路径、拒控制字符与穿越，并用 net/url.Parse 确认无 scheme/host。
func sameOriginPluginEntry(entry string) bool {
	e := strings.TrimSpace(entry)
	if e == "" || strings.HasPrefix(e, "//") || strings.Contains(e, "..") ||
		strings.Contains(e, "\\") || strings.ContainsAny(e, " \t") {
		return false
	}
	for _, r := range e {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if !strings.HasPrefix(e, "/") {
		return false
	}
	u, err := url.Parse(e)
	return err == nil && u.Scheme == "" && u.Host == "" && u.Opaque == "" && u.User == nil
}

// auditMCP 落中心配置面的审计链（手动发现/插件增改删）。
func (s *Server) auditMCP(action string, payload map[string]any) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "operator", ToolName: "mcp-center", Action: action,
		Reason: "MCP 与插件中心（operator 配置面）", Source: "mcp-center",
		Payload: mustJSONValue(payload),
	}); err != nil {
		log.Printf("[mcp-center] 审计落链失败 action=%s: %v", action, err)
	}
}
