package server

// K-02（0.15.228）测绘源 HTTP 面与 agent 只读查询工具。
//
// 纪律（卡面口径）：
//   - 验证门即挂载门：s.reconTools() 在装配期读 ListUsableReconSources()
//     （enabled+verified+有凭据），未可用源不产生工具定义——agent 工具目录里
//     看不到它；verify/凭据/启停任一状态迁移都 agent.InvalidateAssembly()
//     （挂载门即时生效）；工具运行期再查一次可用名单（fail-closed 双闸）；
//   - 凭据回显一律掩码（has_credential 布尔）；凭据写操作落审计链，
//     payload 只含源名不含凭据值；
//   - 查询结果消毒后入库（recon_intel.go ingestReconHits）。

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// reconVerifyFailureReason 是验证失败落库/入审计链的固定脱敏原因：底层
// DB/传输错误原文（可能含表名、SQL、端点 URL 或凭据路径）只经 writeSourceErr
// 记服务端日志，绝不原样写给客户端、verify_error 或审计链。
const reconVerifyFailureReason = "凭据或数据源不可用"

// reconRoutes 注册 /api/recon/*（requireAuth 之内）。
func (s *Server) reconRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/recon/sources", s.reconListHandler)
	mux.HandleFunc("POST /api/recon/sources/{name}/credential", s.reconCredentialHandler)
	mux.HandleFunc("POST /api/recon/sources/{name}/verify", s.reconVerifyHandler)
	mux.HandleFunc("PATCH /api/recon/sources/{name}", s.reconToggleHandler)
}

func (s *Server) auditRecon(action string, payload map[string]any) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "operator", ToolName: "recon", Action: action,
		Reason: "测绘源管理（operator 配置面）", Source: "recon",
		Payload: mustJSONValue(payload),
	}); err != nil {
		log.Printf("[recon] 审计落链失败 action=%s: %v", action, err)
	}
}

// reconListHandler 处理 GET /api/recon/sources（凭据回显掩码）。
func (s *Server) reconListHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	sources, err := pg.ListReconSources()
	if err != nil {
		writeSourceErr(w, "recon", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources})
}

// reconCredentialHandler 处理 POST /api/recon/sources/{name}/credential。
// 凭据变更即清验证态（SaveReconSourceCredential 内置）——必须重新验证才挂载。
func (s *Server) reconCredentialHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	name := r.PathValue("name")
	if !db.ValidReconSourceName(name) {
		writeErr(w, http.StatusBadRequest, "未知测绘源: "+name)
		return
	}
	var body struct {
		Credential string `json:"credential"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(body.Credential) == "" {
		writeErr(w, http.StatusBadRequest, "credential 必填")
		return
	}
	if err := pg.SaveReconSourceCredential(name, body.Credential); err != nil {
		writeSourceErr(w, "recon", err)
		return
	}
	// 审计只记源名与动作，凭据值绝不入链。
	s.auditRecon("recon_credential_saved", map[string]any{"source": name})
	agent.InvalidateAssembly() // 验证态被清 → 挂载门即时收回
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": "凭据已保存，验证态已清——重新验证通过后工具才挂载"})
}

// reconVerifyHandler 处理 POST /api/recon/sources/{name}/verify（operator 动作，
// 出网走受控出口；成功置 verified_at，失败记 verify_error 并收回挂载）。
func (s *Server) reconVerifyHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	name := r.PathValue("name")
	if !db.ValidReconSourceName(name) {
		writeErr(w, http.StatusBadRequest, "未知测绘源: "+name)
		return
	}
	client, err := s.buildReconClient(name, "", "")
	if err != nil {
		if merr := pg.MarkReconSourceVerified(name, reconVerifyFailureReason); merr != nil {
			log.Printf("[recon] 验证失败态落库失败 source=%s: %v", name, merr)
		}
		s.auditRecon("recon_verify_failed", map[string]any{"source": name, "error": reconVerifyFailureReason})
		agent.InvalidateAssembly()
		log.Printf("[recon] 验证客户端构建失败 source=%s: %v", name, err)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": reconVerifyFailureReason})
		return
	}
	if verr := client.Verify(r.Context()); verr != nil {
		if merr := pg.MarkReconSourceVerified(name, reconVerifyFailureReason); merr != nil {
			log.Printf("[recon] 验证失败态落库失败 source=%s: %v", name, merr)
		}
		s.auditRecon("recon_verify_failed", map[string]any{"source": name, "error": reconVerifyFailureReason})
		agent.InvalidateAssembly()
		log.Printf("[recon] 验证失败 source=%s: %v", name, verr)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": reconVerifyFailureReason})
		return
	}
	if err := pg.MarkReconSourceVerified(name, ""); err != nil {
		writeSourceErr(w, "recon", err)
		return
	}
	s.seedReconTools()         // 首次验证成功即播种工具行（首插默认绑定）
	agent.InvalidateAssembly() // 挂载门即时放行
	s.auditRecon("recon_verify_ok", map[string]any{"source": name})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// reconToggleHandler 处理 PATCH /api/recon/sources/{name}（enabled 启停）。
func (s *Server) reconToggleHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	name := r.PathValue("name")
	if !db.ValidReconSourceName(name) {
		writeErr(w, http.StatusBadRequest, "未知测绘源: "+name)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, "enabled 必填（布尔）")
		return
	}
	if err := pg.SetReconSourceEnabled(name, *body.Enabled); err != nil {
		writeSourceErr(w, "recon", err)
		return
	}
	s.auditRecon("recon_source_toggled", map[string]any{"source": name, "enabled": *body.Enabled})
	agent.InvalidateAssembly()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ── agent 只读查询工具（挂载门=验证门）───────────────────────────────────────

// reconToolNames 四工具名（挂载门与种子都以可用源名单为准，名字固定映射）。
var reconToolNames = map[string]string{
	"fofa": "fofa_search", "quake": "quake_search",
	"hunter": "hunter_search", "tavily": "tavily_search",
}

// reconTools 装配期挂载门：只为「可用源」（enabled+verified+有凭据）产生工具
// 定义——未验证的源在 agent 工具目录里不可见（卡面验收）。
func (s *Server) reconTools() []actool.CoreTool {
	if s.m == nil || s.m.pg == nil {
		return nil
	}
	usable, err := s.m.pg.ListUsableReconSources()
	if err != nil {
		log.Printf("[recon] 可用源读取失败（按无可用处理）: %v", err)
		return nil
	}
	tools := []actool.CoreTool{}
	for _, name := range usable {
		t := s.reconToolFor(name)
		if t != nil {
			tools = append(tools, t)
		}
	}
	return tools
}

// reconToolFor 构造单源查询工具（只读：查询+消毒+入库，不执行任何探测动作）。
func (s *Server) reconToolFor(source string) actool.CoreTool {
	name, ok := reconToolNames[source]
	if !ok {
		return nil
	}
	desc := map[string]string{
		"fofa":   "按 FOFA 语法检索测绘平台资产（如 domain=\"example.com\"），命中结果消毒后自动入库到资产库（子域名/IP/HTTP 服务）。只读查询工具，不发起对目标的探测。",
		"quake":  "按 Quake 语法检索测绘平台资产（如 domain:\"example.com\"），命中结果消毒后自动入库到资产库。只读查询工具，不发起对目标的探测。",
		"hunter": "按奇安信 Hunter 语法检索测绘平台资产（如 domain.suffix=\"example.com\"），命中结果消毒后自动入库到资产库。只读查询工具，消耗平台查询配额。",
		"tavily": "按自然语言检索公开情报（Tavily 搜索），命中 URL 作为 HTTP 服务资产消毒后入库。只读查询工具，不发起对目标的探测。",
	}[source]
	return roTool(name, desc,
		objSchema(map[string]any{
			"query":     strParam("查询语句（平台语法；tavily 为自然语言）"),
			"page_size": map[string]any{"type": "integer", "description": "返回条数上限（默认 20，最大 100）"},
		}, "query"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			// 运行期双闸：装配后验证态可能被清（改凭据/停用）——再次核对可用名单。
			usable, uerr := s.m.PG().ListUsableReconSources()
			if uerr != nil {
				log.Printf("[recon] 工具 %s 可用源读取失败（不回显 agent）: %v", source, uerr)
				return actool.Errorf(reconVerifyFailureReason), nil
			}
			ok := false
			for _, u := range usable {
				if u == source {
					ok = true
					break
				}
			}
			if !ok {
				return actool.Errorf("测绘源 " + source + " 当前不可用（未配置/未验证/已停用）——请在测绘源管理页完成配置与验证"), nil
			}
			var a struct {
				Query    string `json:"query"`
				PageSize int    `json:"page_size"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			a.Query = strings.TrimSpace(a.Query)
			if a.Query == "" {
				return actool.Errorf("query 必填"), nil
			}
			size := a.PageSize
			if size <= 0 {
				size = 20
			}
			if size > 100 {
				size = 100 // 参数白名单：页大小上限（卡面口径）
			}
			client, cerr := s.buildReconClient(source, "", "")
			if cerr != nil {
				log.Printf("[recon] 工具 %s 客户端构造失败（不回显 agent）: %v", source, cerr)
				return actool.Errorf(reconVerifyFailureReason), nil
			}
			hits, serr := client.Search(ctx, a.Query, size)
			if serr != nil {
				// 受控出口失败（代理挂/超时/平台错）fail-closed，绝不回退直连，
				// 也绝不伪装成「没有结果」；底层错误只记服务端日志，工具面只回固定文案，
				// 避免表名/SQLSTATE/密钥路径随 tool_result 进入 LLM 转录。
				log.Printf("[recon] 工具 %s 查询失败（不回显 agent）: %v", source, serr)
				return actool.Errorf(reconVerifyFailureReason), nil
			}
			if len(hits) == 0 {
				return actool.Text("没有命中的资产——换个查询语句。"), nil
			}
			upserted, dropped, ierr := s.ingestReconHits(source, hits)
			if ierr != nil {
				log.Printf("[recon] 工具 %s 入库失败（不回显 agent）: %v", source, ierr)
				return actool.Errorf(reconVerifyFailureReason), nil
			}
			msg := strconv.Itoa(len(hits)) + " 条命中，已消毒入库 " + strconv.Itoa(upserted) + " 条。"
			if dropped > 0 {
				msg = strconv.Itoa(len(hits)) + " 条命中，已消毒入库 " + strconv.Itoa(upserted) +
					" 条（" + strconv.Itoa(dropped) + " 条被消毒层丢弃）。"
			}
			return actool.Text(msg), nil
		})
}

// seedReconTools 为可用源播种工具行（首插生效，默认绑 pentest/worker/auto/mainagent；
// DO NOTHING 保留操作者对绑定的编辑）。只播种可用源——未验证源不在工具目录里。
func (s *Server) seedReconTools() {
	if s.m == nil || s.m.pg == nil {
		return
	}
	usable, err := s.m.pg.ListUsableReconSources()
	if err != nil {
		return
	}
	usableSet := map[string]bool{}
	for _, u := range usable {
		usableSet[u] = true
	}
	tools := map[string]func() actool.CoreTool{
		"fofa_search":   func() actool.CoreTool { return s.reconToolFor("fofa") },
		"quake_search":  func() actool.CoreTool { return s.reconToolFor("quake") },
		"hunter_search": func() actool.CoreTool { return s.reconToolFor("hunter") },
		"tavily_search": func() actool.CoreTool { return s.reconToolFor("tavily") },
	}
	bindings, _ := json.Marshal([]string{"pentest", "worker", "auto", "mainagent"})
	for source, toolKey := range reconToolNames {
		if !usableSet[source] {
			continue
		}
		t := tools[toolKey]()
		if t == nil {
			continue
		}
		schema, _ := json.Marshal(t.InputSchema())
		_ = s.m.PG().SeedTool(toolKey, t.Description(), schema, bindings)
	}
}
