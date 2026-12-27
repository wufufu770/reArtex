package server

// 文件资产导入的 server API（方案 v10 §9 E2-5）——与 worker 工具
// import_assets_from_file 共用 agent.ParseTabularHosts 解析器。

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// assetImportFile POST /api/assets/import-file {task_id, path}
// path 必须落在平台工作区内（uploads/ 上传件）；解析出的每条过 db 层域名校验。
func (s *Server) assetImportFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TaskID string `json:"task_id"`
		Path   string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	taskID, err := strconv.ParseInt(strings.TrimSpace(req.TaskID), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "task_id 必须是正整数")
		return
	}
	clean := filepath.Clean(strings.TrimSpace(req.Path))
	root := filepath.Clean(s.m.dir)
	if !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		writeErr(w, 400, "path 必须在工作区内")
		return
	}
	// 逐段 Lstat/EvalSymlinks 现形并拒越界（C-P2-9，口径同 mpArtifactsPathCheck）：
	// 仅 Clean + os.Stat 会跟随软链，工作区内指向工作区外的符号链接可越界读文件。
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		writeErr(w, 500, "工作目录不可用: "+err.Error())
		return
	}
	cur := root
	for _, seg := range strings.Split(filepath.ToSlash(strings.TrimPrefix(clean, root+string(filepath.Separator))), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			writeErr(w, 400, "文件不存在: "+err.Error())
			return
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				writeErr(w, 400, "符号链接目标不可用: "+err.Error())
				return
			}
			if realCur != realRoot && !strings.HasPrefix(realCur, realRoot+string(filepath.Separator)) {
				writeErr(w, 400, "符号链接越界: "+cur+" -> "+realCur)
				return
			}
			cur = realCur // 后续段在真实目标下继续校验
		}
	}
	fi, err := os.Stat(cur)
	if err != nil {
		writeErr(w, 400, "文件不存在: "+err.Error())
		return
	}
	if !fi.Mode().IsRegular() {
		writeErr(w, 400, "path 必须是普通文件")
		return
	}
	hits, err := agent.ParseTabularHosts(clean)
	if err != nil {
		writeErr(w, 400, "解析失败: "+err.Error())
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	as := pg.Assets()
	if as == nil {
		writeErr(w, 500, "资产存储不可用")
		return
	}
	imported, skipped := 0, 0
	notes := []string{}
	for _, h := range hits {
		var err error
		if h.Kind == "ip" {
			_, err = as.UpsertIP(db.UpsertIPReq{IP: h.Host, TaskID: taskID})
		} else {
			_, err = as.UpsertSubdomain(db.UpsertSubdomainReq{Domain: h.Host, TaskID: taskID})
		}
		if err != nil {
			skipped++
			if len(notes) < 5 {
				notes = append(notes, h.Host+": "+err.Error())
			}
			continue
		}
		imported++
	}
	_, auditErr := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "operator", ToolName: "assets", Action: "asset.import_file",
		Reason:  fmt.Sprintf("文件导入资产 %d 条（跳过 %d）", imported, skipped),
		Payload: mustJSONValue(map[string]any{"task_id": taskID, "path": clean, "imported": imported, "skipped": skipped}),
	})
	if auditErr != nil {
		// 导入本身已完成，不回卷 HTTP 结果；但审计链缺条目必须显式日志 + 响应可见。
		log.Printf("[assets] 文件导入审计写入失败 task_id=%d path=%s: %v", taskID, clean, auditErr)
	}
	resp := map[string]any{"ok": true, "imported": imported, "skipped": skipped, "notes": notes}
	if auditErr != nil {
		resp["audit_error"] = auditErr.Error()
	}
	writeJSON(w, 200, resp)
}
