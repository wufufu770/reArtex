// K-11（0.15.237）小程序静态审计 HTTP 面：解包、审计、历史。
//
// 边界（硬性，任务卡口径）：
//   - 解包纯本地文件操作（miniprogram 包），产物进 artifacts/miniprogram/<appid>/
//     （沿用 0.12.0 产物目录约定），防炸弹上限在解包层（中途超限清理，不部分产出）。
//   - 审计八类检查全静态（agent.MiniappAudit）：不发包、不连网；OSV 是唯一
//     出网步（复用 B-08 的 OSVClient 同一出口纪律，显式 osv=true 才走，出网
//     审批依赖 A-01）——OSV 失败写进结果 osv_error 字段如实透出，不静默跳过、
//     不谎报「无漏洞」（卡面验收③）。
//   - 密钥类发现只落指纹+位置（A-13 口径），本面不回显任何密钥明文。
package server

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/miniprogram"
)

// mpUnpackHandler POST /api/miniprogram/unpack?app_id=<id>——原始 wxapkg 字节
// 入体（Content-Type 不限），解包进产物目录并返回文件清单。防炸弹上限由
// miniprogram 包硬编码闸（输入 256MB/文件数 2 万/总量 512MB）。
// mpTmpPathHook 仅供回归测试捕获上传临时目录/文件路径与权限。
var mpTmpPathHook func(dir, path string)

func (s *Server) mpUnpackHandler(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("app_id"))
	if appID == "" || len(appID) > 128 || strings.ContainsAny(appID, "/\\..") {
		writeErr(w, 400, "app_id 缺失或非法（不可含路径分隔符/..）")
		return
	}
	base, ok := s.wsResolve(mpArtifactRootRel)
	if !ok {
		writeErr(w, 503, "产物目录不可用")
		return
	}
	// P2-13：wxapkg 不再落全局 /tmp——写到平台数据目录下的私有 0700 临时目录，
	// 单次请求独享，失败/返回即整目录清理（miniprogram.UnpackInto 校验扩展名/魔数/上限）。
	if strings.TrimSpace(s.dataDir) == "" {
		writeErr(w, 503, "平台数据目录不可用")
		return
	}
	tmpRoot := filepath.Join(s.dataDir, ".mp-upload-tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		writeErr(w, 503, "临时目录创建失败")
		return
	}
	if err := os.Chmod(tmpRoot, 0o700); err != nil {
		writeErr(w, 503, "临时目录权限收紧失败")
		return
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, "upload-*")
	if err != nil {
		writeErr(w, 503, "临时目录创建失败")
		return
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		writeErr(w, 503, "临时目录权限收紧失败")
		return
	}
	defer func() {
		if err := os.RemoveAll(tmpDir); err != nil {
			log.Printf("[miniprogram-audit] 临时目录清理失败 %s: %v", tmpDir, err)
		}
	}()
	tmp, err := os.OpenFile(filepath.Join(tmpDir, "payload.wxapkg"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|openNoFollow, 0o600)
	if err != nil {
		writeErr(w, 503, "临时文件创建失败")
		return
	}
	tmpPath := tmp.Name()
	if mpTmpPathHook != nil {
		mpTmpPathHook(tmpDir, tmpPath)
	}
	// 上限 = 解包层 MaxInputBytes；写超即断（防上传面炸弹）。
	if _, err := io.Copy(tmp, io.LimitReader(r.Body, miniprogram.MaxInputBytes+1)); err != nil {
		tmp.Close()
		writeErr(w, 400, "wxapkg 读取失败: "+err.Error())
		return
	}
	tmp.Close()
	if st, err := os.Stat(tmpPath); err != nil || st.Size() > miniprogram.MaxInputBytes {
		writeErr(w, 400, "wxapkg 超过输入上限（256MB）")
		return
	}
	outDir, err := miniprogram.UnpackInto(base, tmpPath, appID)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	files, err := listUnpacked(outDir)
	if err != nil {
		writeErr(w, 503, "产物清单读取失败")
		return
	}
	writeJSON(w, 200, map[string]any{"app_id": appID, "out_dir": filepath.Base(outDir), "files": files})
}

// mpAuditHandler POST /api/miniprogram/audit {app_id, osv}——对已解包产物做
// 八类静态审计；osv=true 时走唯一出网步（失败如实记 osv_error）；结果落
// miniprogram_audits 并返回。
func (s *Server) mpAuditHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		AppID string `json:"app_id"`
		OSV   bool   `json:"osv"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	req.AppID = strings.TrimSpace(req.AppID)
	if req.AppID == "" || len(req.AppID) > 128 || strings.ContainsAny(req.AppID, "/\\..") {
		writeErr(w, 400, "app_id 缺失或非法")
		return
	}
	base, ok := s.wsResolve(mpArtifactRootRel)
	if !ok {
		writeErr(w, 503, "产物目录不可用")
		return
	}
	dir := filepath.Join(base, req.AppID)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		writeErr(w, 404, "该 appid 无解包产物（先解包再审计）")
		return
	}
	res, err := agent.MiniappAudit(req.AppID, dir)
	if err != nil {
		writeErr(w, 503, "审计失败: "+err.Error())
		return
	}
	if req.OSV {
		// 唯一出网步：失败写 osv_error（明确报错，不静默、不谎报无漏洞）。
		// mpOSVNew 是测试注入面（测试用它指到不可达端点验证失败路径），
		// 生产恒为缺省 OSVClient（B-08 同款缺省）。
		refs, vulns, osvErr := agent.MiniappOSVStep(r.Context(), dir, mpOSVNew())
		res.OSVRefs = refs
		if osvErr != nil {
			res.OSVError = osvErr.Error()
			res.OSVVulns = nil // 失败就是失败——不回半截结果冒充判定
		} else {
			res.OSVVulns = vulns
		}
	}
	raw, err := json.Marshal(res)
	if err != nil {
		writeErr(w, 503, "结果序列化失败")
		return
	}
	id, err := pg.SaveMiniprogramAudit(req.AppID, raw)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "result": res})
}

// mpAuditsHandler GET /api/miniprogram/audits?app_id=<id>——审计历史（新→旧）。
func (s *Server) mpAuditsHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	appID := strings.TrimSpace(r.URL.Query().Get("app_id"))
	if appID == "" {
		writeErr(w, 400, "app_id 缺失")
		return
	}
	audits, err := pg.ListMiniprogramAudits(appID, 20)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if audits == nil {
		audits = []*db.MiniprogramAudit{}
	}
	writeJSON(w, 200, map[string]any{"audits": audits})
}

// listUnpacked 列产物相对路径（只读清单面）。
func listUnpacked(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, e := filepath.Rel(dir, path)
		if e == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// mpOSVNew 产出 OSV 客户端（生产缺省；测试经 mpOSVNewOverride 注入）。
var mpOSVNew = func() *agent.OSVClient { return &agent.OSVClient{} }
