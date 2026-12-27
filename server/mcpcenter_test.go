package server

// K-03（0.15.229）MCP 与插件中心路由的测试：加载门（停用/空入口/外链一律不放行）
// + 中心聚合读面形状 + 真实路由表 wire 契约 + 卡面验收 1 端到端（真 stdio 子进程）。
// 插件名/服务器名带唯一后缀并在结束时清行——同库残留纪律。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// mcpCenterDo 向中心路由发一个请求，回状态码与解码后的 JSON 体。
func mcpCenterDo(t *testing.T, s *Server, method, path string, body string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	s.mcpCenterRoutes(mux)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	decoded := map[string]any{}
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("响应不是 JSON: %v — %s", err, w.Body.String())
		}
	}
	return w.Code, decoded
}

// savePluginForTest 以唯一名注册一个插件并在结束时清行。
func savePluginForTest(t *testing.T, s *Server, name, entry string, enabled bool) int64 {
	t.Helper()
	code, resp := mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
		`{"name":"`+name+`","version":"0.1.0","frontend_entry":"`+entry+`","enabled":`+boolJSON(enabled)+`}`)
	if code != http.StatusOK {
		t.Fatalf("插件保存失败: %d %v", code, resp)
	}
	idF, ok := resp["id"].(float64)
	if !ok || idF <= 0 {
		t.Fatalf("保存应回正 id: %v", resp)
	}
	return int64(idF)
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestMCPPluginFrontendGate(t *testing.T) {
	s, pg := taskHallTestServer(t)
	name := "t-gate-" + t.Name()
	t.Cleanup(func() { cleanupMCPPluginByName(t, pg, name) })

	// 停用插件：加载门不放行（403，不回入口）。
	pid := savePluginForTest(t, s, name, "/plugins/hello/index.html", false)
	code, resp := mcpCenterDo(t, s, "GET", "/api/mcp/plugins/"+itoaForTest(pid)+"/frontend", "")
	if code != http.StatusForbidden {
		t.Fatalf("停用插件应 403: %d %v", code, resp)
	}
	if _, has := resp["entry"]; has {
		t.Fatalf("403 响应不应带 entry: %v", resp)
	}

	// 启用 + 合法同源入口：放行并回入口。
	if _, err := pg.SaveMCPPlugin(&db.MCPPlugin{Name: name, Version: "0.1.0", FrontendEntry: "/plugins/hello/index.html", Enabled: true}); err != nil {
		t.Fatalf("启用更新: %v", err)
	}
	code, resp = mcpCenterDo(t, s, "GET", "/api/mcp/plugins/"+itoaForTest(pid)+"/frontend", "")
	if code != http.StatusOK {
		t.Fatalf("启用插件应放行: %d %v", code, resp)
	}
	if resp["entry"] != "/plugins/hello/index.html" {
		t.Fatalf("应回站内入口: %v", resp)
	}

	// 启用但入口为空（纯后端插件无前端）：加载门不放行。
	emptyName := name + "-noentry"
	t.Cleanup(func() { cleanupMCPPluginByName(t, pg, emptyName) })
	eid := savePluginForTest(t, s, emptyName, "", true)
	code, _ = mcpCenterDo(t, s, "GET", "/api/mcp/plugins/"+itoaForTest(eid)+"/frontend", "")
	if code != http.StatusForbidden {
		t.Fatalf("空入口应 403: %d", code)
	}

	// 不存在的插件：404（不是 403——「无此行」与「明确拒绝」分开）。
	code, _ = mcpCenterDo(t, s, "GET", "/api/mcp/plugins/99999999/frontend", "")
	if code != http.StatusNotFound {
		t.Fatalf("不存在插件应 404: %d", code)
	}

	// 保存面硬校验（服务端兜底，卡面验收锚点）：外链与穿越在 POST 即被拒。
	for _, bad := range []string{"https://evil.example/x", "../../etc/passwd", "//evil.example/x"} {
		code, _ = mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
			`{"name":"`+name+`-bad","frontend_entry":"`+bad+`","enabled":true}`)
		if code == http.StatusOK {
			t.Fatalf("非法入口应被拒绝: %s", bad)
		}
	}
	cleanupMCPPluginByName(t, pg, name+"-bad")
}

func TestMCPCenterAggregated(t *testing.T) {
	s, pg := taskHallTestServer(t)
	name := "t-center-" + t.Name()
	t.Cleanup(func() { cleanupMCPPluginByName(t, pg, name) })
	savePluginForTest(t, s, name, "/plugins/hello/index.html", true)

	code, resp := mcpCenterDo(t, s, "GET", "/api/mcp/center", "")
	if code != http.StatusOK {
		t.Fatalf("中心聚合应 200: %d %v", code, resp)
	}
	servers, ok := resp["servers"].([]any)
	if !ok {
		t.Fatalf("servers 应为数组: %T %v", resp["servers"], resp)
	}
	if len(servers) == 0 {
		t.Fatal("聚合面应至少有一台 MCP 服务器（内置）")
	}
	first, ok := servers[0].(map[string]any)
	if !ok {
		t.Fatalf("servers 行应为对象: %T", servers[0])
	}
	if _, has := first["tool_count"]; !has {
		t.Fatalf("聚合行应带 tool_count: %v", first)
	}
	if _, has := first["transport"]; !has {
		t.Fatalf("聚合行应带 transport: %v", first)
	}
	plugins, ok := resp["plugins"].([]any)
	if !ok {
		t.Fatalf("plugins 应为数组: %T", resp["plugins"])
	}
	found := false
	for _, p := range plugins {
		if pm, ok := p.(map[string]any); ok && pm["name"] == name {
			found = true
		}
	}
	if !found {
		t.Fatalf("刚注册的插件应出现在聚合面: %v", plugins)
	}

	// 服务器列表别名（卡面路由）：同一 ListMCP 语义面。
	code, resp = mcpCenterDo(t, s, "GET", "/api/mcp/servers", "")
	if code != http.StatusOK {
		t.Fatalf("服务器别名应 200: %d %v", code, resp)
	}
	if _, ok := resp["servers"].([]any); !ok {
		t.Fatalf("别名应回 servers 数组: %v", resp)
	}

	// 手动发现别名：不存在与坏 id 的分支（真发现/缓存路径由既有 MCP 测试覆盖，
	// 这里只验路由语义——404 与 400 分得开）。
	code, _ = mcpCenterDo(t, s, "POST", "/api/mcp/servers/99999999/discover", "")
	if code != http.StatusNotFound {
		t.Fatalf("不存在服务器发现应 404: %d", code)
	}
	code, _ = mcpCenterDo(t, s, "POST", "/api/mcp/servers/abc/discover", "")
	if code != http.StatusBadRequest {
		t.Fatalf("坏 id 应 400: %d", code)
	}
}

func cleanupMCPPluginByName(t *testing.T, pg *db.DB, name string) {
	t.Helper()
	plugins, err := pg.ListMCPPlugins()
	if err != nil {
		return
	}
	for _, p := range plugins {
		if p.Name == name {
			_ = pg.DeleteMCPPlugin(p.ID)
		}
	}
}

func itoaForTest(id int64) string {
	return strconv.FormatInt(id, 10)
}

// mcpRealDo 经真实路由表（s.Handler()，含 requireAuth 链）发一个请求。
func mcpRealDo(h http.Handler, tok, method, path, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// wire 结构逐字段镜像 web/src/app/(main)/mcp/page.tsx 的 TS 类型——改其一必须
// 改其二（db.MCPTool 的标签是 name 不是 tool_name，这类错位只能在线上形状上抓到）。
type mcpWireCenter struct {
	Servers []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		Transport string `json:"transport"`
		Enabled   bool   `json:"enabled"`
		ToolCount *int   `json:"tool_count"`
	} `json:"servers"`
	Plugins []struct {
		ID            int64  `json:"id"`
		Name          string `json:"name"`
		Version       string `json:"version"`
		ServerID      int64  `json:"server_id"`
		FrontendEntry string `json:"frontend_entry"`
		Enabled       bool   `json:"enabled"`
	} `json:"plugins"`
}

type mcpWireTools struct {
	Tools []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"tools"`
}

// TestMCPCenterRealRoutes 走真实路由表，补独立 mux 的路由测试覆盖不到的三件事：
//
//  1. 全量注册不冲突——ServeMux 的模式冲突在 Handler() 里 panic，独立 mux 永远
//     碰不到（center/servers/plugins 三个字面量段紧挨着既有的 /api/mcp/{id}）；
//  2. 中心读面与加载门都在 requireAuth 内：无 token 是 401 而不是 404；
//  3. 线上 JSON 形状逐字段对齐前端页面的 TS 类型（wire contract）。
func TestMCPCenterRealRoutes(t *testing.T) {
	s, pg := taskHallTestServer(t)
	h := s.Handler() // 冲突即 panic → 用例失败
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("签 token: %v", err)
	}

	// ② 鉴权面：无 token 一律 401（404 才说明路由没进 requireAuth）。
	for _, p := range []string{"/api/mcp/center", "/api/mcp/servers", "/api/mcp/plugins", "/api/mcp/plugins/1/frontend"} {
		if rec := mcpRealDo(h, "", http.MethodGet, p, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("无 token 访问 %s 应 401: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	if rec := mcpRealDo(h, "", http.MethodPost, "/api/mcp/plugins", `{"name":"x"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 保存插件应 401: %d", rec.Code)
	}

	name := "t-real-" + t.Name()
	t.Cleanup(func() { cleanupMCPPluginByName(t, pg, name) })
	if _, err := pg.SaveMCPPlugin(&db.MCPPlugin{Name: name, Version: "0.3.0", FrontendEntry: "/plugins/hello/index.html", Enabled: true}); err != nil {
		t.Fatalf("造插件行: %v", err)
	}

	// 造一条缓存工具：验证 /api/mcp/{id}/tools 的线上字段名（name/description）。
	servers, err := pg.ListMCP()
	if err != nil || len(servers) == 0 {
		t.Fatalf("需要至少一台 MCP 服务器做夹具: %v %d", err, len(servers))
	}
	sid := servers[0].ID
	toolName := "t_k03_" + strings.ReplaceAll(t.Name(), "/", "_")
	if _, err := pg.Exec(`INSERT INTO mcp_tools_cache(server_id, tool_name, description) VALUES ($1,$2,$3) ON CONFLICT (server_id, tool_name) DO UPDATE SET description=EXCLUDED.description`,
		sid, toolName, "k03 wire fixture"); err != nil {
		t.Fatalf("造缓存工具: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM mcp_tools_cache WHERE server_id=$1 AND tool_name=$2`, sid, toolName)
	})

	// ③ 中心聚合面：wire 形状对齐页面类型。
	rec := mcpRealDo(h, tok, http.MethodGet, "/api/mcp/center", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("center 应 200: %d %s", rec.Code, rec.Body.String())
	}
	var center mcpWireCenter
	if err := json.Unmarshal(rec.Body.Bytes(), &center); err != nil {
		t.Fatalf("center 解析: %v — %s", err, rec.Body.String())
	}
	var sawServer, sawPlugin bool
	for _, srv := range center.Servers {
		if srv.ID != sid {
			continue
		}
		sawServer = true
		if srv.Name == "" || srv.Transport == "" || srv.ToolCount == nil || *srv.ToolCount < 1 {
			t.Fatalf("server 行 wire 不符（name/transport/tool_count）: %+v", srv)
		}
	}
	for _, p := range center.Plugins {
		if p.Name != name {
			continue
		}
		sawPlugin = true
		if p.ID <= 0 || p.Version != "0.3.0" || p.ServerID != 0 || p.FrontendEntry != "/plugins/hello/index.html" || !p.Enabled {
			t.Fatalf("plugin 行 wire 不符: %+v", p)
		}
		// 加载门经真实路由表：启用+合法入口 → 回入口。
		fr := mcpRealDo(h, tok, http.MethodGet, "/api/mcp/plugins/"+strconv.FormatInt(p.ID, 10)+"/frontend", "")
		if fr.Code != http.StatusOK {
			t.Fatalf("frontend 加载门应 200: %d %s", fr.Code, fr.Body.String())
		}
		var out struct {
			Entry string `json:"entry"`
		}
		if err := json.Unmarshal(fr.Body.Bytes(), &out); err != nil || out.Entry != "/plugins/hello/index.html" {
			t.Fatalf("frontend 应回入口: %v %+v — %s", err, out, fr.Body.String())
		}
	}
	if !sawServer || !sawPlugin {
		t.Fatalf("聚合面应同时含夹具服务器与插件: server=%v plugin=%v — servers=%d plugins=%d",
			sawServer, sawPlugin, len(center.Servers), len(center.Plugins))
	}

	// /api/mcp/{id}/tools：页面按 name 取值（不是 tool_name）。
	tr := mcpRealDo(h, tok, http.MethodGet, "/api/mcp/"+strconv.FormatInt(sid, 10)+"/tools", "")
	if tr.Code != http.StatusOK {
		t.Fatalf("tools 应 200: %d %s", tr.Code, tr.Body.String())
	}
	var wt mcpWireTools
	if err := json.Unmarshal(tr.Body.Bytes(), &wt); err != nil {
		t.Fatalf("tools 解析: %v — %s", err, tr.Body.String())
	}
	found := false
	for _, tl := range wt.Tools {
		if tl.Name == toolName {
			found = true
			if tl.Description != "k03 wire fixture" {
				t.Fatalf("工具描述 wire 不符: %+v", tl)
			}
		}
	}
	if !found {
		t.Fatalf("tools 列表应含夹具工具 %s: %+v", toolName, wt.Tools)
	}
}

// ── 卡面验收 1 端到端：真 stdio 子进程 ──────────────────────────────────────
//
// 白名单只放行真实二进制绝对路径（解释器/包执行器一律被拒），所以假服务只能是
// 编译产物——这里用本测试二进制自己的子进程：mcp_servers.env 带上 fakeMCPEnv，
// 子进程的 TestMain 在派生测试库之前截住并转入 fakeMCPServeStdio。

// fakeMCPEnv 是「本进程转作假 MCP 服务」的开关（经 mcp_servers.env 传给子进程）。
const fakeMCPEnv = "ARTEX_TEST_FAKE_MCP"

// fakeMCPToolName 是假服务对外列出的唯一工具名。
const fakeMCPToolName = "k03_echo"

// fakeMCPServeStdio 是最小 MCP stdio 服务端：按行 JSON-RPC 2.0，只答 initialize /
// tools/list / tools/call。通知（无 id）不回包；stdin 关闭即退出（退出码 0）。
func fakeMCPServeStdio() int {
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	type rpcReq struct {
		ID     *int   `json:"id"`
		Method string `json:"method"`
	}
	for {
		var r rpcReq
		if err := dec.Decode(&r); err != nil {
			return 0 // EOF：客户端收工
		}
		if r.ID == nil {
			continue
		}
		var result any
		switch r.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "k03-fake-mcp", "version": "0.0.1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{
				"name": fakeMCPToolName, "description": "K-03 端到端夹具工具",
				"inputSchema": map[string]any{"type": "object"},
			}}}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "pong"}},
				"isError": false,
			}
		default:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *r.ID,
				"error": map[string]any{"code": -32601, "message": "method not found: " + r.Method}})
			continue
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *r.ID, "result": result}); err != nil {
			return 1
		}
	}
}

// mcpBuildAssembly 走真实全量装配路径（buildAgentAssembly：连接该 agent 可见的
// MCP + tools/list）。返回的 release 必须调用——它收掉装配建立的连接（子进程）。
func mcpBuildAssembly(t *testing.T, pg *db.DB, agentKey string) (*agentAssembly, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	build, err := buildAgentAssembly(pg, t.TempDir(), agentKey, ctx)
	if err != nil {
		t.Fatalf("装配 %s: %v", agentKey, err)
	}
	asm, ok := build.Value.(*agentAssembly)
	if !ok {
		for _, c := range build.Closers {
			_ = c.Close()
		}
		t.Fatalf("装配产物类型不符: %T", build.Value)
	}
	release := func() {
		for _, c := range build.Closers {
			_ = c.Close()
		}
	}
	return asm, release
}

// mcpCenterRow 取中心读面里某台服务器的行（经真实路由表）。
func mcpCenterRow(t *testing.T, h http.Handler, tok string, id int64) (enabled bool, toolCount int, env string) {
	t.Helper()
	rec := mcpRealDo(h, tok, http.MethodGet, "/api/mcp/center", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("center 应 200: %d %s", rec.Code, rec.Body.String())
	}
	var raw struct {
		Servers []struct {
			ID        int64           `json:"id"`
			Enabled   bool            `json:"enabled"`
			ToolCount *int            `json:"tool_count"`
			Env       json.RawMessage `json:"env"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("center 解析: %v — %s", err, rec.Body.String())
	}
	for _, s := range raw.Servers {
		if s.ID != id {
			continue
		}
		if s.ToolCount == nil {
			t.Fatalf("server 行缺 tool_count: %+v", s)
		}
		return s.Enabled, *s.ToolCount, string(s.Env)
	}
	t.Fatalf("中心读面里找不到服务器 %d", id)
	return false, 0, ""
}

// mcpCountAudit 数审计链里的记录（payload 子串过滤可选）。
func mcpCountAudit(t *testing.T, pg *db.DB, toolName, action, payloadContains string) int {
	t.Helper()
	var n int
	q := `SELECT count(*) FROM audit_events WHERE tool_name=$1 AND action=$2`
	args := []any{toolName, action}
	if payloadContains != "" {
		q += ` AND payload LIKE '%' || $3 || '%'`
		args = append(args, payloadContains)
	}
	if err := pg.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("审计查询: %v", err)
	}
	return n
}

// mcpWaitPending 等到某工具的 pending 审批行出现，回它的 id。
func mcpWaitPending(t *testing.T, pg *db.DB, toolName string) int64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var id int64
		err := pg.QueryRow(`SELECT id FROM intercept_pending WHERE tool_name=$1 AND status='pending' ORDER BY id DESC LIMIT 1`, toolName).Scan(&id)
		if err == nil && id > 0 {
			return id
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("5s 内没等到 %s 的 pending 审批行", toolName)
	return 0
}

// TestMCPStdioRegisterDiscoverDisable 是卡面验收 1 的端到端：注册 stdio MCP →
// 中心「发现」→ 工具列表出现在中心读面 → agent 装配面出现该工具、权限恒 Ask、
// 调用经真实 stdio 打到服务、审批判定进审计链 → 停用 → 工具从 agent 装配面消失。
//
// 证据口径如实标注：「调用一次工具在审计链里有记录」的后半是**组件级串联**
// （真实 interceptor.HandleAsk + 真实装配出的 CoreTool.Call），不是引擎整跑。
func TestMCPStdioRegisterDiscoverDisable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 下 stdio 子进程降权到 agent 身份，读不到 go 构建缓存里的测试二进制")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(self)
	if err != nil {
		t.Fatal(err)
	}

	s, pg := taskHallTestServer(t)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("签 token: %v", err)
	}

	name := "k03_stdio_" + rngSuffix()
	full := "mcp__" + name + "__" + fakeMCPToolName
	row := func(id int64, enabled bool) string {
		return fmt.Sprintf(`{"id":%d,"name":%q,"transport":"stdio","command":%q,"args":["-test.run=^$"],"env":{%q:"1"},"enabled":%t}`,
			id, name, real, fakeMCPEnv, enabled)
	}

	// 专属 agent：装配只看得到本用例的服务器——不碰共享库里其他服务器，也不把
	// 它们的连接失败打进进程内冷却。
	agentKey := "k03_asm_" + rngSuffix()
	a, err := pg.CreateAgent(agentKey, "K-03 装配夹具", "")
	if err != nil {
		t.Fatalf("建夹具 agent: %v", err)
	}
	askCtx, cancelAsk := context.WithCancel(context.Background())
	var serverID int64
	t.Cleanup(func() {
		cancelAsk()
		if serverID > 0 {
			_ = pg.DeleteMCP(serverID) // 级联：工具缓存 + 可见性行
		}
		_, _ = pg.Exec(`DELETE FROM intercept_pending WHERE tool_name=$1`, full)
		_ = pg.DeleteAgent(agentKey)
		mcpFailUntil.Delete(name)
		agent.InvalidateAssembly()
	})

	// ① 注册（既有 POST /api/mcp：白名单校验 + 真实路径落库 + 首次添加自动发现）。
	rec := mcpRealDo(h, tok, http.MethodPost, "/api/mcp", row(0, true))
	if rec.Code != http.StatusOK {
		t.Fatalf("注册 stdio MCP: %d %s", rec.Code, rec.Body.String())
	}
	var saved struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || saved.ID <= 0 {
		t.Fatalf("注册应回 id: %v %s", err, rec.Body.String())
	}
	serverID = saved.ID

	// ② 中心「发现」（卡面路由别名 → 与 pgRefreshMCP 同一发现/缓存路径）。
	rec = mcpRealDo(h, tok, http.MethodPost, fmt.Sprintf("/api/mcp/servers/%d/discover", serverID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("中心发现: %d %s", rec.Code, rec.Body.String())
	}
	var disc mcpWireTools
	// 缓存的是全限定名 mcp__<server>__<tool>（discoverAndCacheMCP 存包装后
	// CoreTool 的 Name()——agent 工具目录里的同一个名字）。
	if err := json.Unmarshal(rec.Body.Bytes(), &disc); err != nil || len(disc.Tools) != 1 || disc.Tools[0].Name != full {
		t.Fatalf("发现应回 1 个工具 %s: %v %+v", full, err, disc)
	}

	// ③ 工具列表出现在中心读面（tool_count + 工具清单）；新读面不回显 env。
	enabled, toolCount, env := mcpCenterRow(t, h, tok, serverID)
	if !enabled || toolCount != 1 {
		t.Fatalf("中心读面应显示启用 + 1 个工具: enabled=%v tool_count=%d", enabled, toolCount)
	}
	if strings.Contains(env, fakeMCPEnv) || env == "" {
		t.Fatalf("中心读面不应回显 env（凭据面）: %s", env)
	}
	rec = mcpRealDo(h, tok, http.MethodGet, fmt.Sprintf("/api/mcp/%d/tools", serverID), "")
	var wt mcpWireTools
	if err := json.Unmarshal(rec.Body.Bytes(), &wt); err != nil || len(wt.Tools) != 1 || wt.Tools[0].Name != full {
		t.Fatalf("工具清单应含 %s: %v %+v — %d", full, err, wt, rec.Code)
	}
	// 发现动作落审计链（operator 配置面）。
	if n := mcpCountAudit(t, pg, "mcp-center", "mcp_discovered", name); n < 1 {
		t.Fatalf("中心发现应落审计链: %d", n)
	}

	// ④ agent 装配面：对该 agent 可见 → 真实 stdio 连接 + tools/list → 工具进装配。
	if err := pg.ToggleVisibility(a.ID, "mcp", serverID, true); err != nil {
		t.Fatalf("设可见性: %v", err)
	}
	func() {
		asm, release := mcpBuildAssembly(t, pg, agentKey)
		defer release()
		var tl actool.CoreTool
		for _, c := range asm.mcpTools {
			if c.Name() == full {
				tl = c
			}
		}
		if tl == nil {
			t.Fatalf("启用时 agent 工具列表应含 %s: %v", full, asm.allNames)
		}
		// 权限恒 Ask：「所有 MCP 工具调用仍走现有安全管道」——没有静默放行的旁路。
		if d := tl.CheckPermissions(askCtx, json.RawMessage(`{}`), permission.Context{}); d.Behavior != permission.Ask {
			t.Fatalf("MCP 工具权限应为 Ask: %+v", d)
		}
		// 调用经真实 stdio 打到服务（tools/call）。
		res, err := tl.Call(askCtx, json.RawMessage(`{}`), nil)
		if err != nil || res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "pong") {
			t.Fatalf("工具调用应回 pong: err=%v res=%+v", err, res)
		}
		// 审批判定进审计链：HandleAsk 落 pending 行 + 「ask」事件；放行后返回 true。
		decided := make(chan bool, 1)
		go func() {
			decided <- s.m.interceptor.HandleAsk(askCtx, 0, intercept.Decision{Action: "ask", Message: "call MCP tool " + full + "?"},
				full, json.RawMessage(`{}`))
		}()
		pendingID := mcpWaitPending(t, pg, full)
		if err := s.m.interceptor.Decide(pendingID, true); err != nil {
			t.Fatalf("审批放行: %v", err)
		}
		select {
		case allowed := <-decided:
			if !allowed {
				t.Fatal("审批放行后 HandleAsk 应回 true")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("HandleAsk 在放行后应返回")
		}
		if n := mcpCountAudit(t, pg, full, "ask", ""); n < 1 {
			t.Fatalf("工具调用一次后审计链应有 ask 记录: %d", n)
		}
	}()

	// ⑤ 停用（既有保存面）→ 装配缓存翻代 → 工具从 agent 工具列表消失。
	rec = mcpRealDo(h, tok, http.MethodPost, "/api/mcp", row(serverID, false))
	if rec.Code != http.StatusOK {
		t.Fatalf("停用: %d %s", rec.Code, rec.Body.String())
	}
	asm, release := mcpBuildAssembly(t, pg, agentKey)
	names := append([]string(nil), asm.allNames...)
	release()
	for _, n := range names {
		if n == full {
			t.Fatalf("停用后 agent 工具列表不应再含 %s: %v", full, names)
		}
	}
	if enabled, _, _ = mcpCenterRow(t, h, tok, serverID); enabled {
		t.Fatal("中心读面应同步显示停用")
	}
}

// F2A-3：手动发现失败时 env_file 路径与完整 URL（?key=）不得进日志/502 响应。
func TestMCPCenterDiscoverErrorRedactsCredentials(t *testing.T) {
	s, pg := taskHallTestServer(t)

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	secretPath := "/var/lib/artex/secrets/mcp_cred_TOKENSECRET123.env"
	secretKey := "KEYSECRETPARAM987"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"upstream down"}`))
	}))
	defer upstream.Close()

	cases := []struct {
		name    string
		envFile string
		url     string
	}{
		{"env_file", secretPath, upstream.URL + "/mcp"},
		{"url_key", "", upstream.URL + "/mcp?key=" + secretKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "f2a_disc_" + rngSuffix()
			var id int64
			if err := pg.QueryRow(`INSERT INTO mcp_servers(name, transport, url, env_file, enabled)
				VALUES ($1, 'http', $2, $3, true) RETURNING id`, name, tc.url, tc.envFile).Scan(&id); err != nil {
				t.Fatalf("造 MCP 行: %v", err)
			}
			t.Cleanup(func() { _ = pg.DeleteMCP(id) })

			logBuf.Reset()
			code, resp := mcpCenterDo(t, s, "POST", "/api/mcp/servers/"+itoaForTest(id)+"/discover", "")
			if code != http.StatusBadGateway {
				t.Fatalf("发现失败应 502: %d %v", code, resp)
			}
			body := fmt.Sprint(resp)
			logs := logBuf.String()
			for _, secret := range []string{secretPath, "mcp_cred_TOKENSECRET123", secretKey, "?key="} {
				if strings.Contains(body, secret) {
					t.Fatalf("502 响应回显凭据 %q: %s", secret, body)
				}
				if strings.Contains(logs, secret) {
					t.Fatalf("日志回显凭据 %q: %s", secret, logs)
				}
			}
			if !strings.Contains(body, "工具发现失败") {
				t.Fatalf("应保留发现失败语义: %v", resp)
			}
		})
	}
}

// F2A-7：缺省 enabled 的更新必须单条 SQL 原子保持现态，消除「读后写」TOCTOU
// （并发显式禁用不得被一次缺省更新静默重新启用）。
func TestMCPPluginSaveOmittedEnabledAtomic(t *testing.T) {
	s, pg := taskHallTestServer(t)
	name := "f2a_plugin_" + rngSuffix()
	t.Cleanup(func() { cleanupMCPPluginByName(t, pg, name) })

	// 新建缺省 enabled=true。
	code, resp := mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
		`{"name":"`+name+`","version":"0.1.0","frontend_entry":"/plugins/hello/index.html"}`)
	if code != http.StatusOK {
		t.Fatalf("新建缺省应 200: %d %v", code, resp)
	}
	id := int64(resp["id"].(float64))
	enabled, err := pg.MCPPluginEnabled(id)
	if err != nil || !enabled {
		t.Fatalf("新建缺省应启用: enabled=%v err=%v", enabled, err)
	}

	// 显式禁用 → 缺省更新必须保持 disabled。
	code, resp = mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
		`{"name":"`+name+`","version":"0.1.1","frontend_entry":"/plugins/hello/index.html","enabled":false}`)
	if code != http.StatusOK {
		t.Fatalf("显式禁用应 200: %d %v", code, resp)
	}
	code, resp = mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
		`{"name":"`+name+`","version":"0.1.2","frontend_entry":"/plugins/hello/index.html"}`)
	if code != http.StatusOK {
		t.Fatalf("缺省更新应 200: %d %v", code, resp)
	}
	if enabled, err := pg.MCPPluginEnabled(id); err != nil || enabled {
		t.Fatalf("缺省更新不得重新启用已禁用插件: enabled=%v err=%v", enabled, err)
	}

	// 并发 TOCTOU 压测：缺省更新流与一次显式禁用交错，最终必须保持禁用。
	code, _ = mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
		`{"name":"`+name+`","version":"0.2.0","frontend_entry":"/plugins/hello/index.html","enabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("重新启用应 200: %d", code)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(2 * time.Millisecond)
		code, resp := mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
			`{"name":"`+name+`","version":"0.3.0","frontend_entry":"/plugins/hello/index.html","enabled":false}`)
		if code != http.StatusOK {
			t.Errorf("并发显式禁用应 200: %d %v", code, resp)
		}
	}()
	for i := 0; i < 40; i++ {
		code, resp := mcpCenterDo(t, s, "POST", "/api/mcp/plugins",
			`{"name":"`+name+`","version":"0.3.1","frontend_entry":"/plugins/hello/index.html"}`)
		if code != http.StatusOK {
			t.Fatalf("并发缺省更新应 200: %d %v", code, resp)
		}
	}
	wg.Wait()
	if enabled, err := pg.MCPPluginEnabled(id); err != nil || enabled {
		t.Fatalf("并发显式禁用后不得被缺省更新静默重新启用: enabled=%v err=%v", enabled, err)
	}
}
