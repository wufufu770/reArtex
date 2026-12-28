package server

// K-01（0.15.227）Nuclei POC 库 HTTP 面与 agent 只读工具。
//
// 纪律（卡面口径）：
//   - 检索只读、不走审批（GET 全部纯读）；模板执行类调用必须挂 Tier 2/3 审批
//     ——本卡不新增执行工具（现有渗透工具面已覆盖执行路径），nuclei_lookup /
//     nuclei_search 是纯只读引用工具，进 Tier1ReadOnlyTools（安全只读自动通过）；
//   - 订阅源管理是 operator 配置面：写操作落审计链；
//   - 模板正文只给摘要（nucleiTemplateBodyExcerpt），完整正文在仓库文件里。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// nucleiRoutes 注册 /api/nuclei/*（requireAuth 之内）。
func (s *Server) nucleiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/nuclei/templates", s.nucleiSearchHandler)
	mux.HandleFunc("GET /api/nuclei/templates/{id}", s.nucleiGetHandler)
	mux.HandleFunc("GET /api/nuclei/subscriptions", s.nucleiListSourcesHandler)
	mux.HandleFunc("POST /api/nuclei/subscriptions", s.nucleiSaveSourceHandler)
	mux.HandleFunc("PATCH /api/nuclei/subscriptions/{id}", s.nucleiPatchSourceHandler)
	mux.HandleFunc("DELETE /api/nuclei/subscriptions/{id}", s.nucleiDeleteSourceHandler)
	mux.HandleFunc("POST /api/nuclei/subscriptions/{id}/sync", s.nucleiSyncHandler)
	mux.HandleFunc("GET /api/nuclei/sync-runs", s.nucleiRunsHandler)
}

// nucleiRepoRoot 解析某订阅源的模板仓库根目录（本地源=URL 本身；git 源=dataDir
// 下的克隆目录）。
func (s *Server) nucleiRepoRoot(sub *db.NucleiSubscription) string {
	if sub == nil {
		return ""
	}
	if isLocal, err := validateNucleiSourceURL(sub.URL); err == nil && isLocal {
		return sub.URL
	}
	if s.dataDir == "" {
		return ""
	}
	return filepath.Join(s.dataDir, "nuclei", sanitizeNucleiSourceName(sub.Name))
}

// nucleiSearchHandler 处理 GET /api/nuclei/templates?q=&severity=&tag=&cve=&limit=。
func (s *Server) nucleiSearchHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	templates, err := pg.SearchNucleiTemplates(
		r.URL.Query().Get("q"), r.URL.Query().Get("severity"),
		r.URL.Query().Get("tag"), r.URL.Query().Get("cve"), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// NUCLEI-TOTAL-ERR-1：总数读失败不得返回 200 total:0（前端会渲染「共 0 条」并锁死分页）。
	// P1-10：total 必须与本次 q/severity/tag/cve 过滤条件一致。
	total, err := pg.CountNucleiTemplatesByFilter(
		r.URL.Query().Get("q"), r.URL.Query().Get("severity"),
		r.URL.Query().Get("tag"), r.URL.Query().Get("cve"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "统计模板总数失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": templates, "total": total})
}

// nucleiGetHandler 处理 GET /api/nuclei/templates/{id}：元数据 + 正文摘要。
func (s *Server) nucleiGetHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	tplID := r.PathValue("id")
	if strings.TrimSpace(tplID) == "" {
		writeErr(w, http.StatusBadRequest, "invalid template id")
		return
	}
	// P1-10：主键精确查询，不经过 limit=50 的检索清单再线性扫描。
	found, err := pg.GetNucleiTemplateByID(tplID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if found == nil {
		writeErr(w, http.StatusNotFound, "template not found")
		return
	}
	out := map[string]any{"template": found, "body": ""}
	if found.SourceID > 0 {
		if sub, serr := pg.GetNucleiSubscription(found.SourceID); serr == nil && sub != nil {
			if root := s.nucleiRepoRoot(sub); root != "" {
				body, berr := pg.GetNucleiTemplateBody(root, found.Path, nucleiTemplateBodyExcerpt)
				if berr == nil {
					out["body"] = body
				} else if !errors.Is(berr, os.ErrNotExist) {
					log.Printf("[nuclei] 模板 %s 正文读取失败: %v", tplID, berr)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// nucleiListSourcesHandler 处理 GET /api/nuclei/subscriptions（带每源模板数与最近 run）。
func (s *Server) nucleiListSourcesHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	subs, err := pg.ListNucleiSubscriptions()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type sourceRow struct {
		db.NucleiSubscription
		// URL 显式遮蔽嵌入式同名字段：历史订阅可能存着带 userinfo/query 的
		// 明文 URL，列表面统一只回传 scheme://host/…（S3-24B 发现 3）。
		URL       string            `json:"url"`
		Templates int64             `json:"templates"`
		LastRun   *db.NucleiSyncRun `json:"last_run,omitempty"`
	}
	rows := []sourceRow{}
	for _, sub := range subs {
		row := sourceRow{NucleiSubscription: sub, URL: redactExternalURL(sub.URL)}
		n, err := pg.CountNucleiTemplates(sub.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "统计订阅模板数失败: "+err.Error())
			return
		}
		row.Templates = n
		if runs, rerr := pg.ListNucleiSyncRuns(sub.ID, 1); rerr == nil && len(runs) > 0 {
			// 历史 run.error 可能含明文凭据 URL，读面统一脱敏（DB 历史行不动）。
			last := runs[0]
			last.Error = redactExternalURLsInText(last.Error)
			row.LastRun = &last
		}
		rows = append(rows, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": rows})
}

// nucleiSaveSourceHandler 处理 POST /api/nuclei/subscriptions（name 相同即更新）。
func (s *Server) nucleiSaveSourceHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var body struct {
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		URL      string `json:"url"`
		Schedule string `json:"schedule"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.URL) == "" {
		writeErr(w, http.StatusBadRequest, "name 与 url 必填")
		return
	}
	if !db.ValidNucleiKind(body.Kind) {
		writeErr(w, http.StatusBadRequest, "kind 只允许 official|custom")
		return
	}
	if _, verr := validateNucleiSourceURL(body.URL); verr != nil {
		writeErr(w, http.StatusBadRequest, verr.Error())
		return
	}
	schedule := strings.TrimSpace(body.Schedule)
	if schedule != "" && len(strings.Fields(schedule)) != 5 {
		writeErr(w, http.StatusBadRequest, "schedule 必须是 5 字段 cron 表达式（分 时 日 月 周），空 = 仅手动")
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	id, err := pg.SaveNucleiSubscription(&db.NucleiSubscription{
		Name: strings.TrimSpace(body.Name), Kind: body.Kind,
		URL: strings.TrimSpace(body.URL), Schedule: schedule, Enabled: enabled,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditNuclei("nuclei_subscription_saved", map[string]any{"id": id, "name": body.Name, "kind": body.Kind, "url": redactExternalURL(body.URL), "schedule": schedule, "enabled": enabled})
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// nucleiPatchSourceHandler 处理 PATCH /api/nuclei/subscriptions/{id}（启停/改 cron）。
func (s *Server) nucleiPatchSourceHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	sub, err := pg.GetNucleiSubscription(id)
	if err != nil || sub == nil {
		writeErr(w, http.StatusNotFound, "subscription not found")
		return
	}
	var body struct {
		Enabled  *bool  `json:"enabled"`
		Schedule string `json:"schedule"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if body.Schedule != "" && len(strings.Fields(body.Schedule)) != 5 {
		writeErr(w, http.StatusBadRequest, "schedule 必须是 5 字段 cron 表达式")
		return
	}
	if body.Enabled != nil {
		sub.Enabled = *body.Enabled
	}
	if body.Schedule != "" {
		sub.Schedule = strings.TrimSpace(body.Schedule)
	}
	// 保存前复核已存 URL：历史脏订阅（含 userinfo/query/fragment）不得借
	// PATCH 启停/cron 继续存活或回写，与 POST 同口径 fail-closed 400。
	if _, verr := validateNucleiSourceURL(sub.URL); verr != nil {
		writeErr(w, http.StatusBadRequest, verr.Error())
		return
	}
	if _, err := pg.SaveNucleiSubscription(sub); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditNuclei("nuclei_subscription_updated", map[string]any{"id": id, "enabled": sub.Enabled, "schedule": sub.Schedule})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// nucleiDeleteSourceHandler 处理 DELETE /api/nuclei/subscriptions/{id}。
func (s *Server) nucleiDeleteSourceHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := pg.DeleteNucleiSubscription(id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditNuclei("nuclei_subscription_deleted", map[string]any{"id": id})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// nucleiSyncHandler 处理 POST /api/nuclei/subscriptions/{id}/sync（手动触发，
// 内联跑完返回——同步三步制的语义就是「完成时有 run 记录」）。
func (s *Server) nucleiSyncHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	sub, err := pg.GetNucleiSubscription(id)
	if err != nil || sub == nil {
		writeErr(w, http.StatusNotFound, "subscription not found")
		return
	}
	if err := SyncNucleiSource(r.Context(), pg, s.dataDir, sub); err != nil {
		writeErr(w, http.StatusBadGateway, "同步失败: "+err.Error())
		return
	}
	runs, _ := pg.ListNucleiSyncRuns(id, 1)
	if len(runs) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": runs[0]})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// nucleiRunsHandler 处理 GET /api/nuclei/sync-runs?source_id=。
func (s *Server) nucleiRunsHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	sourceID, _ := strconv.ParseInt(r.URL.Query().Get("source_id"), 10, 64)
	runs, err := pg.ListNucleiSyncRuns(sourceID, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 与订阅列表 last_run.error 同口径：只脱敏读面响应，不改写历史 run。
	for i := range runs {
		runs[i].Error = redactExternalURLsInText(runs[i].Error)
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// auditNuclei 落 nuclei 配置面的审计链（订阅源增改删/手动同步）。
func (s *Server) auditNuclei(action string, payload map[string]any) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	// 纵深：任何经本面落链的 URL 只保留 scheme://host/…。
	if raw, ok := payload["url"].(string); ok {
		payload["url"] = redactExternalURL(raw)
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "operator", ToolName: "nuclei", Action: action,
		Reason: "Nuclei 订阅源管理（operator 配置面）", Source: "nuclei",
		Payload: mustJSONValue(payload),
	}); err != nil {
		log.Printf("[nuclei] 审计落链失败 action=%s: %v", action, err)
	}
}

// ── agent 只读工具（nuclei_search / nuclei_lookup）───────────────────────────

// nucleiTools 返回 Nuclei 只读引用工具（进 hostTools 装配面，tools 表按绑定过滤，
// 默认绑 pentest/worker/auto/mainagent）。两个工具都只读检索，不执行模板——
// 执行类调用走现有渗透工具面与审批分层，绝不新开无审批执行路径（卡面口径）。
func (s *Server) nucleiTools() []actool.CoreTool {
	return []actool.CoreTool{
		s.toolNucleiSearch(),
		s.toolNucleiLookup(),
	}
}

// seedNucleiTools 把工具播种进 tools 表并写默认绑定（bizTools 同款：首插生效，
// DO NOTHING 保留用户编辑）。
func (s *Server) seedNucleiTools() {
	bindings, _ := json.Marshal([]string{"pentest", "worker", "auto", "mainagent"})
	for _, t := range s.nucleiTools() {
		schema, _ := json.Marshal(t.InputSchema())
		_ = s.m.PG().SeedTool(t.Name(), t.Description(), schema, bindings)
	}
}

func (s *Server) toolNucleiSearch() actool.CoreTool {
	return roTool("nuclei_search", "按关键词/严重度/标签/CVE 检索内置 Nuclei POC 模板库（只读引用；执行模板仍走现有渗透工具与审批）。返回模板 id/名称/严重度/标签/CVE 列表。",
		objSchema(map[string]any{
			"q":        strParam("关键词（模板 id 或名称，全文检索）"),
			"severity": strParam("严重度过滤：info|low|medium|high|critical"),
			"tag":      strParam("标签过滤（精确匹配单个标签）"),
			"cve":      strParam("CVE 编号前缀（如 CVE-2024）"),
			"limit":    map[string]any{"type": "integer", "description": "返回条数上限（默认 20，最大 50）"},
		}, "q", "severity", "tag", "cve"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Q        string `json:"q"`
				Severity string `json:"severity"`
				Tag      string `json:"tag"`
				CVE      string `json:"cve"`
				Limit    int    `json:"limit"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if a.Q == "" && a.Severity == "" && a.Tag == "" && a.CVE == "" {
				return actool.Errorf("至少给一个检索条件（q/severity/tag/cve）"), nil
			}
			limit := a.Limit
			if limit <= 0 {
				limit = 20
			}
			templates, err := s.m.PG().SearchNucleiTemplates(a.Q, a.Severity, a.Tag, a.CVE, limit)
			if err != nil {
				return actool.Errorf("模板检索失败: " + err.Error()), nil
			}
			if len(templates) == 0 {
				return actool.Text("没有命中的模板——换个关键词或去掉过滤条件。"), nil
			}
			lines := make([]string, 0, len(templates))
			for _, t := range templates {
				cves := ""
				if len(t.CVEIDs) > 0 {
					cves = " [" + strings.Join(t.CVEIDs, ",") + "]"
				}
				lines = append(lines, fmt.Sprintf("- %s（%s）%s tags=%s", t.ID, t.Severity, cves, strings.Join(t.Tags, ",")))
			}
			return actool.Text(fmt.Sprintf("命中 %d 条模板：\n%s", len(templates), strings.Join(lines, "\n"))), nil
		})
}

func (s *Server) toolNucleiLookup() actool.CoreTool {
	return roTool("nuclei_lookup", "按模板 id 取 Nuclei POC 模板的元数据与正文摘要（只读引用；模板正文不可改写，执行模板走现有渗透工具与审批）。",
		objSchema(map[string]any{
			"id": strParam("模板 id（nuclei_search 返回的 id，如 http/cves/2024/CVE-2024-xxxx）"),
		}, "id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if strings.TrimSpace(a.ID) == "" {
				return actool.Errorf("id 必填"), nil
			}
			pg := s.m.PG()
			// P1-10：主键精确查询，不经过 limit=50 的检索清单再线性扫描。
			found, err := pg.GetNucleiTemplateByID(a.ID)
			if err != nil {
				return actool.Errorf("模板读取失败: " + err.Error()), nil
			}
			if found == nil {
				return actool.Errorf("模板不存在: " + a.ID), nil
			}
			out := fmt.Sprintf("模板 %s\n严重度: %s\n标签: %s\nCVE: %s",
				found.ID, found.Severity, strings.Join(found.Tags, ","), strings.Join(found.CVEIDs, ","))
			if found.Name != "" {
				out = "名称: " + found.Name + "\n" + out
			}
			if found.SourceID > 0 {
				if sub, serr := pg.GetNucleiSubscription(found.SourceID); serr == nil && sub != nil {
					if root := s.nucleiRepoRoot(sub); root != "" {
						if body, berr := pg.GetNucleiTemplateBody(root, found.Path, nucleiTemplateBodyExcerpt); berr == nil {
							out += "\n\n正文摘要（前 " + strconv.Itoa(nucleiTemplateBodyExcerpt) + " 字符，完整正文在仓库内 " + found.Path + "，只读）：\n" + body
						}
					}
				}
			}
			return actool.Text(out), nil
		})
}
