package server

// 文件资产导入的 server API（方案 v10 §9 E2-5）——与 worker 工具
// import_assets_from_file 共用 agent.ParseTabularHosts 解析器。

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
		log.Printf("[assets] 文件导入请求体解析失败: %v", err)
		writeErr(w, 400, "请求格式错误")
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
		log.Printf("[assets] 工作目录不可用 root=%s: %v", root, err)
		writeSourceErr(w, "assets", err)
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
			log.Printf("[assets] 导入路径 Lstat 失败 path=%s: %v", cur, err)
			writeErr(w, 400, "文件不存在")
			return
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				log.Printf("[assets] 符号链接目标不可用 path=%s: %v", cur, err)
				writeErr(w, 400, "符号链接目标不可用")
				return
			}
			if realCur != realRoot && !strings.HasPrefix(realCur, realRoot+string(filepath.Separator)) {
				log.Printf("[assets] 符号链接越界 path=%s -> %s", cur, realCur)
				writeErr(w, 400, "符号链接越界")
				return
			}
			cur = realCur // 后续段在真实目标下继续校验
		}
	}
	// 真实路径二次现形并复核仍在工作区内，消除逐段校验与解析之间的软链替换窗口。
	realCur, err := filepath.EvalSymlinks(cur)
	if err != nil {
		log.Printf("[assets] 文件路径不可用 path=%s: %v", cur, err)
		writeErr(w, 400, "文件路径不可用")
		return
	}
	if realCur != realRoot && !strings.HasPrefix(realCur, realRoot+string(filepath.Separator)) {
		log.Printf("[assets] 文件路径越界 path=%s -> %s", cur, realCur)
		writeErr(w, 400, "文件路径越界")
		return
	}
	cur = realCur
	// O_NOFOLLOW 打开并在 fd 上 Stat 普通文件（10MB 上限与解析器一致），
	// 再经 /proc/self/fd 复核内核解析的真实路径仍落在 realRoot 内。
	f, err := openReportControlledFile(cur, 10<<20)
	if err != nil {
		log.Printf("[assets] 文件不可读或不是普通文件 path=%s: %v", cur, err)
		writeErr(w, 400, "文件不可读或不是普通文件")
		return
	}
	defer f.Close()
	if runtime.GOOS == "linux" {
		fdReal, ferr := filepath.EvalSymlinks("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
		if ferr != nil {
			log.Printf("[assets] 文件路径校验失败 path=%s: %v", cur, ferr)
			writeErr(w, 400, "文件路径校验失败")
			return
		}
		if fdReal != realRoot && !strings.HasPrefix(fdReal, realRoot+string(filepath.Separator)) {
			log.Printf("[assets] 文件路径越界 fd=%s root=%s", fdReal, realRoot)
			writeErr(w, 400, "文件路径越界")
			return
		}
	}
	// 解析阶段不再按路径重开文件：只把受控 fd 读出的字节复制进私有临时文件
	//（保留扩展名供 CSV/XLSX 判定），彻底消除校验与打开之间的 TOCTOU 换链。
	const assetImportMaxBytes = 10 << 20
	tmp, err := os.CreateTemp("", "artex-asset-*"+strings.ToLower(filepath.Ext(cur)))
	if err != nil {
		log.Printf("[assets] 临时文件创建失败: %v", err)
		writeSourceErr(w, "assets", err)
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	n, err := io.Copy(tmp, io.LimitReader(f, assetImportMaxBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		log.Printf("[assets] 文件读取失败 path=%s: %v", cur, err)
		writeErr(w, 400, "文件读取失败")
		return
	}
	if n > assetImportMaxBytes {
		writeErr(w, 400, "文件超过 10MB 上限")
		return
	}
	hits, err := agent.ParseTabularHosts(tmpName)
	if err != nil {
		log.Printf("[assets] 文件解析失败 path=%s: %v", cur, err)
		writeErr(w, 400, "解析失败")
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
			log.Printf("[assets] 资产写入失败 task_id=%d host=%s: %v", taskID, h.Host, err)
			if len(notes) < 5 {
				notes = append(notes, h.Host+": 资产写入失败")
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
		// 可观测字段保留，但值固定；明细已在上面的服务端日志中留痕。
		resp["audit_error"] = "审计链写入失败"
	}
	writeJSON(w, 200, resp)
}
