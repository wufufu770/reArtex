package server

// 小程序渗透的 REST 通道（0.12.0 施工 §四-B8 的数据面）：
//   - token 池 CRUD（前端 token 池抽屉；agent 侧走 mp_token_* 工具）——
//     清单面返回标签+指纹，POST 落库即加密，明文【不】经 REST 往返（前端只存/删/列）；
//   - 解包产物浏览：列 artifacts/miniprogram/ 下的 appid 目录与其内产物清单
//     （工作目录纪律 0.11.6：产物在 data_dir 固化路径下，工作空间页可见）。
//
// 全部挂 requireAuth（bizRoutes 同层）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
)

// mpTokensHandler 处理 GET/POST /api/miniprogram/tokens。
func (s *Server) mpTokensHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		taskID, _ := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64)
		if taskID <= 0 {
			writeErr(w, 400, "task_id 为必填")
			return
		}
		tokens, err := pg.ListMiniprogramTokens(taskID, r.URL.Query().Get("app_id"))
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"tokens": tokens})
	case http.MethodPost:
		var req struct {
			TaskID int64  `json:"task_id"`
			AppID  string `json:"app_id"`
			Label  string `json:"label"`
			Value  string `json:"value"`
			Scope  string `json:"scope"`
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, 400, "请求体非法")
			return
		}
		// 凭据强制加密模式（0.14.6 E2）：开启后未配置主密钥时拒绝明文凭据写入。
		if requireMasterKeyBlocked(s) {
			writeErr(w, 409, "已开启凭据强制加密模式（require_master_key）：未配置主密钥（ARTEX_MASTER_KEY_FILE），请先配置主密钥再保存 token")
			return
		}
		fp, encrypted, err := pg.UpsertMiniprogramToken(req.TaskID, req.AppID, req.Label, req.Value, req.Scope)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		// 审计链：保存动作与指纹（凭据值不进审计载荷）。
		auditBody, _ := json.Marshal(map[string]any{"task_id": req.TaskID, "app_id": req.AppID,
			"label": req.Label, "fingerprint": fp, "via": "rest"})
		if _, err := pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "operator",
			ToolName: "mp",
			Action:   "mp-token-save",
			Reason:   fmt.Sprintf("task=%d app=%s label=%s", req.TaskID, req.AppID, req.Label),
			Payload:  auditBody,
			Source:   "miniprogram",
		}); err != nil {
			log.Printf("[mp] token 保存审计链写入失败（忽略）: %v", err)
		}
		// 0.13.2：如实告知加密状态——未配置主密钥时凭据明文落 token_plain
		// （token_plain/token_cipher 双列口径的过渡列），操作者必须看得见。
		writeJSON(w, 200, map[string]any{"ok": true, "fingerprint": fp, "encrypted": encrypted})
	default:
		writeErr(w, 405, "method 不支持")
	}
}

// mpTokenDeleteHandler 处理 DELETE /api/miniprogram/tokens/{id}。
func (s *Server) mpTokenDeleteHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "id 非法")
		return
	}
	// 跨任务凭据破坏面收口：删除必须声明所属任务并按 (id, task_id) 条件删除。
	taskID, terr := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("task_id")), 10, 64)
	if terr != nil || taskID <= 0 {
		writeErr(w, 400, "删除 token 必须提供正整数 task_id（任务归属校验）")
		return
	}
	if err := pg.DeleteMiniprogramToken(id, taskID); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// mpArtifactsPathCheck 逐段 Lstat 校验 data_dir/artifacts/miniprogram 的路径边界。
// 返回 missing=true 仅当所有已存在父段均在工作目录内、首个缺失段尚未创建（合法空态）；
// 任一父段是越界/悬空符号链接、非目录或 I/O 故障都返回明确错误（500），
// 不因叶目录缺失而把越界伪装成空列表（C-P2-10）。
func (s *Server) mpArtifactsPathCheck() (bool, error) {
	base := filepath.Clean(s.m.dir)
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return false, fmt.Errorf("工作目录不可用: %w", err)
	}
	cur := base
	for _, seg := range strings.Split(filepath.ToSlash(mpArtifactRootRel), "/") {
		if seg == "" {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			return false, fmt.Errorf("校验 %s 失败: %w", seg, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return false, fmt.Errorf("符号链接 %s 目标不可用或越界: %w", cur, err)
			}
			if realCur != realBase && !strings.HasPrefix(realCur, realBase+string(os.PathSeparator)) {
				return false, fmt.Errorf("符号链接越界: %s -> %s", cur, realCur)
			}
			cur = realCur // 后续段在真实目标下继续校验
		} else if !fi.IsDir() {
			return false, fmt.Errorf("路径不是目录: %s", cur)
		}
	}
	return false, nil
}

// mpArtifactsHandler 处理 GET /api/miniprogram/artifacts：列解包产物目录
// （data_dir/artifacts/miniprogram/<appid>/），每目录给产物文件名清单。
func (s *Server) mpArtifactsHandler(w http.ResponseWriter, r *http.Request) {
	missing, err := s.mpArtifactsPathCheck()
	if err != nil {
		writeErr(w, 500, "产物目录校验失败: "+err.Error())
		return
	}
	if missing {
		writeJSON(w, 200, map[string]any{"apps": []any{}})
		return
	}
	base, ok := s.wsResolve(mpArtifactRootRel)
	if !ok {
		writeErr(w, 500, "产物目录校验失败：符号链接越界或工作目录不可用")
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		// 仅目录不存在算未配置空态；EACCES/EIO/ENOTDIR 等须如实暴露。
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, 200, map[string]any{"apps": []any{}})
			return
		}
		writeErr(w, 500, "读取产物目录失败: "+err.Error())
		return
	}
	type appArtifacts struct {
		AppID string   `json:"app_id"`
		Files []string `json:"files"`
	}
	out := []appArtifacts{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		app := appArtifacts{AppID: e.Name(), Files: []string{}}
		files, err := os.ReadDir(filepath.Join(base, e.Name()))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				writeErr(w, 500, "读取产物子目录失败: "+err.Error())
				return
			}
			continue
		}
		for _, f := range files {
			app.Files = append(app.Files, f.Name())
		}
		sort.Strings(app.Files)
		out = append(out, app)
	}
	writeJSON(w, 200, map[string]any{"apps": out})
}

// requireMasterKeyBlocked 报告「凭据强制加密模式」是否阻断明文凭据写入：
// settings 键 require_master_key=true 且主密钥未配置时为真（0.14.6 E2）。
// C18-P2-3（P1-4）：GetSetting 读失败=未知，按 fail-closed 返回 true 并明确日志，
// 复用 4 个写入口（REST token / REST llm_profiles / mp_token_save 工具 / legacy setLLM）。
func requireMasterKeyBlocked(s *Server) bool {
	v, _, err := s.m.pg.GetSetting("require_master_key")
	if err != nil {
		log.Printf("[mp] 读取 require_master_key 设置失败，按未知/强制加密开启处理（阻断明文凭据写入）: %v", err)
		return true
	}
	if v != "true" {
		return false
	}
	key, err := config.MasterKey()
	return err != nil || len(key) == 0
}

// mpEncryptionHandler 处理 GET /api/miniprogram/encryption：主密钥配置状态。
// 0.13.2 加密告知面——未配置主密钥时 token 池明文落库（过渡列），前端据此在
// 小程序页与系统设置页挂持久告警。0.14.6 起回传 require_master_key 开关值。
// 读设置失败返回 500（未知），绝不伪装成「未开启」。
func (s *Server) mpEncryptionHandler(w http.ResponseWriter, r *http.Request) {
	configured := false
	if key, err := config.MasterKey(); err == nil && len(key) > 0 {
		configured = true
	}
	v, _, err := s.m.pg.GetSetting("require_master_key")
	if err != nil {
		log.Printf("[mp] 读取 require_master_key 设置失败，加密状态按未知处理: %v", err)
		writeErr(w, 500, "读取凭据强制加密设置失败（状态未知，按拒绝明文写入处理）: "+err.Error())
		return
	}
	enforced := v == "true"
	writeJSON(w, 200, map[string]any{"master_key_configured": configured, "require_master_key": enforced})
}

// mpRoutes 注册小程序渗透的路由（在 requireAuth 之内）。
func (s *Server) mpRoutes(mux *http.ServeMux) {
	// 运行时反代目标从 settings 加载（部署配置；agent 不可改，仅操作者经 REST）。
	if raw, ok, _ := s.m.pg.GetSetting("miniprogram_runtime_url"); ok && strings.TrimSpace(raw) != "" {
		if err := mpRuntimeSetURL(raw); err != nil {
			log.Printf("[mp] 运行时地址配置非法（忽略）: %v", err)
		}
	}
	mux.HandleFunc("GET /api/miniprogram/tokens", s.mpTokensHandler)
	mux.HandleFunc("POST /api/miniprogram/tokens", s.mpTokensHandler)
	mux.HandleFunc("DELETE /api/miniprogram/tokens/{id}", s.mpTokenDeleteHandler)
	mux.HandleFunc("GET /api/miniprogram/artifacts", s.mpArtifactsHandler)
	mux.HandleFunc("GET /api/miniprogram/encryption", s.mpEncryptionHandler)
	mux.HandleFunc("GET /api/tasks/{id}/host-targets", s.taskHostTargetsGetHandler)
	mux.HandleFunc("PUT /api/tasks/{id}/host-targets", s.taskHostTargetsHandler)
	mux.HandleFunc("GET /api/miniprogram/runtime", s.mpRuntimeGetHandler)
	mux.HandleFunc("PUT /api/miniprogram/runtime", s.mpRuntimeSetHandler)
	// K-11（0.15.237）：wxapkg 解包 + 八类静态审计（边界与审计口径见
	// miniprogram_audit_api.go 头注释）。
	mux.HandleFunc("POST /api/miniprogram/unpack", s.mpUnpackHandler)
	mux.HandleFunc("POST /api/miniprogram/audit", s.mpAuditHandler)
	mux.HandleFunc("GET /api/miniprogram/audits", s.mpAuditsHandler)
}

// mpRuntimeGetHandler 处理 GET /api/miniprogram/runtime：当前运行时地址（空=未配置）。
func (s *Server) mpRuntimeGetHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"url": mpRuntimeGetURL()})
}

// mpRuntimeSetHandler 处理 PUT /api/miniprogram/runtime：设置运行时地址
// （http/https；单固定目标——SSRF 面关闭：agent 不可改，路径转发 host 恒等配置值）。
func (s *Server) mpRuntimeSetHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "请求体非法")
		return
	}
	// C-P2-10：先校验、再落库、最后切内存反代目标——写失败时内存与 GET 回显
	// 保持旧值，不出现「500 但目标已切新值」的分裂。
	clean := strings.TrimSpace(req.URL)
	if err := mpRuntimeValidateURL(clean); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	prev, _, _ := s.m.pg.GetSetting("miniprogram_runtime_url")
	if err := s.m.pg.SetSetting("miniprogram_runtime_url", clean); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := mpRuntimeSetURL(clean); err != nil {
		// 理论上已被上方校验拦下；万一失败则回滚 settings，保持持久化与内存一致。
		_ = s.m.pg.SetSetting("miniprogram_runtime_url", prev)
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "url": clean})
}

// taskHostTargetsHandler 处理 PUT /api/tasks/{id}/host-targets：任务级宿主授权
// 集合（桌面控制闸门第五分支的判定依据，D9）。空数组=关闭授权。动作写审计链。
// taskHostTargetsGetHandler GET /api/tasks/{id}/host-targets —— 回显宿主授权集合
// （HOST-TARGETS-GET-1：此前只注册 PUT，业务图页签每次加载都 405 并被前端吞成空）。
func (s *Server) taskHostTargetsGetHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "task id 非法")
		return
	}
	targets, found, err := pg.TaskHostTargets(taskID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "任务不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"targets": targets})
}

func (s *Server) taskHostTargetsHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "task id 非法")
		return
	}
	// 0.13.2：任务必须存在——此前对不存在任务也 200 并写审计链，审计里留孤儿
	// 事件（全量审查 P3 实测坐实）。
	var exists int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&exists); err != nil || exists == 0 {
		writeErr(w, 404, "任务不存在")
		return
	}
	var req struct {
		Targets []string `json:"targets"`
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "请求体非法")
		return
	}
	if err := pg.SetTaskHostTargets(taskID, req.Targets); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 审计链：授权边界变更必须可回放（与 biz 差异裁决同规格）。
	auditBody, _ := json.Marshal(map[string]any{"task_id": taskID, "targets": req.Targets})
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "desktop",
		Action:   "host-targets-set",
		Reason:   fmt.Sprintf("task=%d targets=%v", taskID, req.Targets),
		Payload:  auditBody,
		Source:   "desktop-host-auth",
	}); err != nil {
		log.Printf("[desktop] 授权清单审计链写入失败（忽略）: %v", err)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "targets": req.Targets})
}

// mpArtifactRootRel 是小程序产物的固定相对目录（工作目录纪律：data_dir 固化，
// 产物落 artifacts/miniprogram/<appid>/，工作空间页与 agent 工具都可读）。
const mpArtifactRootRel = "artifacts/miniprogram"

// ensureMpgArtifactsDir 启动期确保产物根目录存在（WORKDIR.md 的子目录约定）。
func (s *Server) ensureMpArtifactsDir() {
	base, ok := s.wsResolve(mpArtifactRootRel)
	if !ok {
		return
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		log.Printf("[mp] 产物目录创建失败（忽略）: %v", err)
	}
}
