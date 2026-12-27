package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ---------- 报告中心（/system/reports）----------
//
// 报告的【最终正文】存库（db/reports.go）；工作空间里的原始文件仍归工作空间管，
// 导入时拷贝正文进来，两边从此独立。下载从库里出（Content-Disposition 附件），
// 与工作空间的下载体验一致。

// reportsList GET /api/reports —— 列表（元信息；?tag= 按标签过滤 0.15.43 #8；
// F-07 增 ?q= 标题/正文模糊检索、?date_from=/date_to=（YYYY-MM-DD，含当天）、
// ?archived=1 归档视图——默认只列未归档）。
func (s *Server) reportsList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	opts := db.ListReportsOpts{
		Tag:      q.Get("tag"),
		Q:        q.Get("q"),
		Archived: q.Get("archived") == "1" || q.Get("archived") == "true",
	}
	if v := q.Get("date_from"); v != "" {
		d, err := time.Parse("2006-01-02", v)
		if err != nil {
			writeErr(w, 400, "date_from 需要 YYYY-MM-DD")
			return
		}
		opts.DateFrom = d
	}
	if v := q.Get("date_to"); v != "" {
		d, err := time.Parse("2006-01-02", v)
		if err != nil {
			writeErr(w, 400, "date_to 需要 YYYY-MM-DD")
			return
		}
		opts.DateTo = d.AddDate(0, 0, 1) // 含当天
	}
	items, err := pg.ListReportsFiltered(200, opts)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	// 按本次返回行的 ID 批量取产物元数据，与过滤集严格一致（不再取全表最新 200 行）。
	metas, err := loadReportArtifactMetas(pg, ids)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := make([]reportMetaRow, 0, len(items))
	for _, it := range items {
		row := reportMetaRow{ReportMeta: it, Format: "md", Locale: "zh-CN"}
		if m, ok := metas[it.ID]; ok {
			row.Format, row.Locale, row.ArtifactSize, row.ArtifactSHA256 = m.Format, m.Locale, m.ArtifactSize, m.ArtifactSHA256
		}
		out = append(out, row)
	}
	writeJSON(w, 200, map[string]any{"reports": out, "count": len(out)})
}

// reportsGet GET /api/reports/{id} —— 整篇（编辑器）。
func (s *Server) reportsGet(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	rp, err := pg.GetReport(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rp == nil {
		writeErr(w, 404, "报告不存在")
		return
	}
	meta, err := loadReportArtifactMeta(pg, id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, reportFullRow{Report: rp, Format: meta.Format, Locale: meta.Locale,
		ArtifactSize: meta.ArtifactSize, ArtifactSHA256: meta.ArtifactSHA256})
}

type reportsCreateReq struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	TaskID  *int64 `json:"task_id"`
	Tags    string `json:"tags"` // 0.15.43 #8：逗号分隔标签（自由标签；系统标签由生成端打）
}

// reportsCreate POST /api/reports —— 新建（content 空 = 标题占位正文）。
func (s *Server) reportsCreate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req reportsCreateReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	id, err := pg.CreateReport(req.Title, req.Content, "operator", req.TaskID, "", req.Tags)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

type reportsUpdateReq struct {
	Title   *string `json:"title"`
	Content *string `json:"content"`
	Tags    *string `json:"tags"` // 0.15.43 #8：nil=不改；系统标签 forward-only 由 db 层强制保留
}

// normalizeReportUpdateTags 与 db.normalizeReportTags 同口径（折叠空白+去重），
// 并保留系统标签 forward-only（见 db/reports.go UpdateReport）。
func normalizeReportUpdateTags(tags, oldTags string) string {
	parts := strings.Split(tags, ",")
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	merged := strings.Join(out, ",")
	if strings.Contains(","+oldTags+",", ","+db.ReportSystemTag+",") &&
		!strings.Contains(","+merged+",", ","+db.ReportSystemTag+",") {
		merged = merged + "," + db.ReportSystemTag
	}
	return merged
}

// reportsUpdate PUT /api/reports/{id} —— 保存编辑（实时编辑的落库点）。
func (s *Server) reportsUpdate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	var req reportsUpdateReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 与 db.UpdateReport 同口径先校验，避免摘除旧产物后才因非法标题失败。
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeErr(w, 400, "报告标题不能为空")
			return
		}
		req.Title = &title
	}
	// 低优先｜同报告下次编辑入口顺带回收过期的旧产物隔离副本（>24h），
	// 避免此前「留待下次清理」却无 GC 导致无限累积；清理失败仅记日志。
	s.sweepReportEditQuarantines(id, "")
	tx, err := pg.BeginTx(r.Context(), nil)
	if err != nil {
		writeErr(w, 500, "开启报告更新事务失败: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck
	var oldArtifact, oldTags string
	if err := tx.QueryRow(`SELECT COALESCE(artifact_path,''), COALESCE(tags,'') FROM reports WHERE id=$1 FOR UPDATE`, id).
		Scan(&oldArtifact, &oldTags); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "报告不存在")
			return
		}
		writeErr(w, 500, "读取报告失败: "+err.Error())
		return
	}
	// 产物可能来自生成时的 docx/md 旧版本；编辑正文后必须令旧产物失效，
	// 否则下载仍读旧 artifact_path 且 SHA 校验通过，用户编辑凭空丢失。
	// 两步编辑原子化：先用同目录 rename 摘除旧产物（可回滚），再在同一事务
	// 更新正文与产物元数据；任一步失败都还原旧产物并返回明确错误，不留孤儿路径。
	var abs, quarantine string
	if req.Content != nil && oldArtifact != "" {
		if a, _, ok := s.resolveReportControlledPath(oldArtifact, reportArtifactDirRel); ok {
			abs = a
			quarantine = abs + ".report-edit-quarantine-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			if err := os.Rename(abs, quarantine); err != nil {
				if !os.IsNotExist(err) {
					writeErr(w, 500, "摘除旧报告产物失败: "+err.Error())
					return
				}
				abs, quarantine = "", ""
			}
		}
	}
	restore := func() {
		if quarantine == "" {
			return
		}
		if err := os.Rename(quarantine, abs); err != nil {
			log.Printf("[reports] 旧产物回滚失败 id=%d: %v", id, err)
		}
	}
	var title string
	if req.Title != nil {
		title = *req.Title
	}
	var tags *string
	if req.Tags != nil {
		merged := normalizeReportUpdateTags(*req.Tags, oldTags)
		tags = &merged
	}
	invalidate := req.Content != nil
	if _, err := tx.Exec(`
UPDATE reports SET
  title = COALESCE(NULLIF($2,''), title),
  content = COALESCE($3, content),
  tags = COALESCE($4, tags),
  artifact_path  = CASE WHEN $5::bool THEN '' ELSE artifact_path END,
  artifact_size  = CASE WHEN $5::bool THEN 0 ELSE artifact_size END,
  artifact_sha256 = CASE WHEN $5::bool THEN '' ELSE artifact_sha256 END,
  format = CASE WHEN $5::bool THEN 'md' ELSE format END,
  locale = CASE WHEN $5::bool THEN 'zh-CN' ELSE locale END,
  updated_at = now()
WHERE id=$1`, id, title, req.Content, tags, invalidate); err != nil {
		restore()
		writeErr(w, 500, "更新报告失败: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		restore()
		writeErr(w, 500, "提交报告更新失败: "+err.Error())
		return
	}
	if quarantine != "" {
		// C-P2-3：事务已提交、DB 已更新，隔离副本清理失败仅记日志，
		// 不再返回 500 误导调用方重试并造成「已成功却报失败」的不一致；
		// 本次失败残留由 sweepReportEditQuarantines 立即重试，其余留待下次编辑回收。
		s.sweepReportEditQuarantines(id, quarantine)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

const (
	reportEditQuarantineSuffix = ".report-edit-quarantine-"
	reportEditQuarantineTTL    = 24 * time.Hour
)

// sweepReportEditQuarantines 回收旧产物隔离副本，杜绝无限累积：
//   - immediate 非空时先无条件重试删除本次编辑失败残留（原 C-P2-3 语义）；
//   - 随后只扫受控产物目录内、report-<id>- 前缀（与 reportSafeFilename 同前缀）
//     且带 .report-edit-quarantine-<UnixNano> 后缀的常规文件，删除超过 24h 的副本。
//
// 现行产物不带隔离后缀，绝不会被碰到；任何读取/删除错误仅记日志，不影响编辑主流程。
func (s *Server) sweepReportEditQuarantines(id int64, immediate string) {
	if immediate != "" {
		if err := os.Remove(immediate); err != nil && !os.IsNotExist(err) {
			log.Printf("[reports] 旧产物隔离副本清理失败 id=%d（已提交，留待下次清理）: %v", id, err)
		}
	}
	if id <= 0 || s.m == nil {
		return
	}
	dirAbs, _, ok := s.resolveReportControlledPath(reportArtifactDirRel, reportArtifactDirRel)
	if !ok {
		return
	}
	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[reports] 隔离副本目录读取失败 id=%d: %v", id, err)
		}
		return
	}
	prefix := fmt.Sprintf("report-%d-", id)
	cutoff := time.Now().Add(-reportEditQuarantineTTL)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		idx := strings.LastIndex(name, reportEditQuarantineSuffix)
		if idx < 0 {
			continue // 现行产物，不碰
		}
		ns, perr := strconv.ParseInt(name[idx+len(reportEditQuarantineSuffix):], 10, 64)
		if perr != nil {
			continue // 非本机制产生的文件，不碰
		}
		if time.Unix(0, ns).After(cutoff) {
			continue // 未过期
		}
		path := filepath.Join(dirAbs, name)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("[reports] 过期隔离副本清理失败 id=%d name=%s: %v", id, name, err)
		}
	}
}

// reportsDelete DELETE /api/reports/{id}。
func (s *Server) reportsDelete(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	// 先读产物路径（删除后读不到），删行后尽力清理受控文件。
	meta, metaErr := loadReportArtifactMeta(pg, id)
	deleted, err := pg.DeleteReport(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !deleted {
		writeErr(w, 404, "报告不存在")
		return
	}
	if metaErr == nil && meta.ArtifactPath != "" {
		if abs, _, ok := s.resolveReportControlledPath(meta.ArtifactPath, reportArtifactDirRel); ok {
			_ = os.Remove(abs)
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// reportsArchive POST /api/reports/{id}/archive —— 归档（状态变更不删数据）；
// DELETE 同路径 = 还原。归档报告走 ?archived=1 归档视图可查，内容与导出不受影响。
func (s *Server) reportsArchive(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	archived := r.Method != http.MethodDelete
	changed, err := pg.ArchiveReport(id, archived)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !changed {
		writeErr(w, 404, "报告不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "archived": archived})
}

// reportsDownload GET /api/reports/{id}/download —— 附件下载（与工作空间下载同体验）。
func (s *Server) reportsDownload(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	rp, err := pg.GetReport(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rp == nil {
		writeErr(w, 404, "报告不存在")
		return
	}
	meta, err := loadReportArtifactMeta(pg, id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	format := meta.Format
	if format == "" {
		format = "md"
	}
	// 旧行（无 artifact_path）走原 .md 下载路径，逐字节不变。
	if meta.ArtifactPath != "" || format == "docx" {
		if meta.ArtifactPath == "" {
			writeErr(w, 500, "报告产物记录缺失")
			return
		}
		_, real, ok := s.resolveReportControlledPath(meta.ArtifactPath, reportArtifactDirRel)
		if !ok {
			writeErr(w, 403, "报告产物路径被安全策略拒绝")
			return
		}
		wantName, ok := reportSafeFilename(id, format, meta.Locale)
		if !ok || filepath.Base(real) != wantName {
			writeErr(w, 403, "报告产物文件名不在白名单")
			return
		}
		// P2-7：按 meta.ArtifactSize（或 20MiB 硬顶）在 fd 级设上限，
		// 有界读校验体积与 SHA256 后再从头流式输出，绝不把整份产物读进内存。
		const downloadMaxBytes = 20 << 20
		limit := int64(downloadMaxBytes)
		if meta.ArtifactSize > 0 && meta.ArtifactSize < limit {
			limit = meta.ArtifactSize
		}
		f, err := openReportControlledFile(real, limit)
		if err != nil {
			if errors.Is(err, errReportFileTooLarge) {
				writeErr(w, 500, "报告产物超过大小上限")
				return
			}
			writeErr(w, 500, "读取报告产物失败: "+err.Error())
			return
		}
		defer f.Close()
		var verify io.Writer = io.Discard
		var hasher hash.Hash
		if meta.ArtifactSHA256 != "" {
			hasher = sha256.New()
			verify = hasher
		}
		n, err := io.Copy(verify, io.LimitReader(f, limit+1))
		if err != nil {
			writeErr(w, 500, "读取报告产物失败: "+err.Error())
			return
		}
		if n > limit {
			writeErr(w, 500, "报告产物超过大小上限")
			return
		}
		if meta.ArtifactSize > 0 && n != meta.ArtifactSize {
			writeErr(w, 500, "报告产物体积与记录不符")
			return
		}
		if hasher != nil && hex.EncodeToString(hasher.Sum(nil)) != meta.ArtifactSHA256 {
			writeErr(w, 500, "报告产物 SHA-256 校验失败")
			return
		}
		ct, ok := reportMimeByExt(filepath.Ext(wantName))
		if !ok {
			writeErr(w, 500, "报告产物扩展名不在白名单")
			return
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			writeErr(w, 500, "读取报告产物失败: "+err.Error())
			return
		}
		ext := "." + format
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": reportAttachmentName(rp.Title, ext)}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Report-SHA256", meta.ArtifactSHA256)
		_, _ = io.Copy(w, f)
		return
	}
	name := strings.TrimSpace(rp.Title)
	if name == "" {
		name = "report"
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": name + ".md"}))
	_, _ = w.Write([]byte(rp.Content))
}

// reportsDiscover GET /api/reports/discover —— 扫工作空间里像报告的文件
// （*.md / *.txt / *.html；跳过流量/转录/删除暂存与隐藏目录），供「导入」选择。
// 只读扫目录，不改任何文件；条数封顶防大库拖死。
func (s *Server) reportsDiscover(w http.ResponseWriter, r *http.Request) {
	base := filepath.Clean(s.m.dir)
	skip := map[string]bool{"traffic": true, "transcripts": true, ".delete-staging": true, "node_modules": true}
	type cand struct {
		Path  string `json:"path"`
		Name  string `json:"name"`
		Size  int64  `json:"size"`
		IsDir bool   `json:"is_dir"`
	}
	out := make([]cand, 0, 32)
	count := 0
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil || count >= 300 {
			return filepath.SkipAll
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if rel != "." && (skip[name] || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			if rel != "." {
				// 只收 md/html 报告与任务目录结构，列表里也允许选目录快速浏览。
				out = append(out, cand{Path: rel, Name: name, IsDir: true})
			}
			if len(rel) > 0 && strings.Count(rel, string(os.PathSeparator)) >= 4 {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		if ext != ".md" && ext != ".txt" && ext != ".html" {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		count++
		out = append(out, cand{Path: rel, Name: d.Name(), Size: info.Size()})
		return nil
	})
	writeJSON(w, 200, map[string]any{"items": out, "count": len(out)})
}

// reportsImport POST /api/reports/import —— 从工作空间导入一份报告（拷贝正文入库）。
type reportsImportReq struct {
	Path   string `json:"path"`
	TaskID *int64 `json:"task_id"`
}

func (s *Server) reportsImport(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req reportsImportReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolve(req.Path)
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	// RC-2 防线复用：导入路径必须与控制面秘密（.env / jwt.key / secrets / CA 私钥等）
	// 做 realpath + 标记双重校验，避免把工作区秘密导入报告正文并通过下载外泄。
	realWorkspace, err := filepath.EvalSymlinks(s.m.dir)
	if err != nil {
		writeErr(w, 500, "读取工作区失败")
		return
	}
	realAbs, err := filepath.EvalSymlinks(abs)
	if err != nil {
		writeErr(w, 400, "读取失败: "+err.Error())
		return
	}
	if reportPathEscapesControlPlane(realAbs, realWorkspace) {
		writeErr(w, 403, "路径命中控制面秘密策略，禁止导入为报告")
		return
	}
	// 与 reportsDiscover 收录口径一致：.html 按纯文本安全导入（仍过受控 fd 读、
	// 20MB 上限与控制面秘密校验），不解析/执行其中任何标记或脚本。
	ext := strings.ToLower(filepath.Ext(realAbs))
	if ext != ".md" && ext != ".txt" && ext != ".html" && ext != ".docx" {
		writeErr(w, 400, "仅支持导入 md / txt / html / docx 报告")
		return
	}
	// openReportControlledFile：fd 级 O_NOFOLLOW + Stat 常规文件 + 20MB 上限；
	// 不再按词法路径 os.ReadFile，消除 EvalSymlinks 之后的 TOCTOU 换链与无界读。
	const importLimit = 20 << 20
	f, err := openReportControlledFile(realAbs, importLimit)
	if err != nil {
		if errors.Is(err, errReportFileTooLarge) {
			writeErr(w, 400, "文件超过 20MB，报告中心不放这么大的件")
			return
		}
		writeErr(w, 400, "读取失败: "+err.Error())
		return
	}
	defer f.Close()
	// 在已打开的 fd 上再做一次控制面路径校验（Linux 用 /proc/self/fd 取内核
	// 解析的真实路径，防目录级换链绕过）。
	fdReal := realAbs
	if fdPath, ferr := filepath.EvalSymlinks("/proc/self/fd/" + strconv.Itoa(int(f.Fd()))); ferr == nil {
		fdReal = fdPath
	} else if runtime.GOOS == "linux" {
		writeErr(w, 403, "路径命中控制面秘密策略，禁止导入为报告")
		return
	}
	if reportPathEscapesControlPlane(fdReal, realWorkspace) {
		writeErr(w, 403, "路径命中控制面秘密策略，禁止导入为报告")
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, importLimit+1))
	if err != nil {
		writeErr(w, 400, "读取失败: "+err.Error())
		return
	}
	if len(data) > importLimit {
		writeErr(w, 400, "文件超过 20MB，报告中心不放这么大的件")
		return
	}
	title := strings.TrimSuffix(filepath.Base(req.Path), filepath.Ext(req.Path))
	if title == "" {
		title = "未命名报告"
	}
	id, err := pg.CreateReport(title, string(data), "operator", req.TaskID, filepath.ToSlash(req.Path), "")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "title": title})
}

// ── RC-3 产物元数据（格式 / 语言 / 大小 / SHA-256）──────────────────────────

type reportArtifactMeta struct {
	Format         string `json:"format"`
	Locale         string `json:"locale"`
	ArtifactPath   string `json:"-"`
	ArtifactSize   int64  `json:"artifact_size"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

// reportMetaRow / reportFullRow 在既有 db 行上追加 RC-3 字段（不改 db/reports.go）。
type reportMetaRow struct {
	db.ReportMeta
	Format         string `json:"format"`
	Locale         string `json:"locale"`
	ArtifactSize   int64  `json:"artifact_size"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

type reportFullRow struct {
	*db.Report
	Format         string `json:"format"`
	Locale         string `json:"locale"`
	ArtifactSize   int64  `json:"artifact_size"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

func loadReportArtifactMeta(pg *db.DB, id int64) (reportArtifactMeta, error) {
	var m reportArtifactMeta
	err := pg.QueryRow(`SELECT format, locale, artifact_path, artifact_size, artifact_sha256 FROM reports WHERE id=$1`, id).
		Scan(&m.Format, &m.Locale, &m.ArtifactPath, &m.ArtifactSize, &m.ArtifactSHA256)
	return m, err
}

func loadReportArtifactMetas(pg *db.DB, ids []int64) (map[int64]reportArtifactMeta, error) {
	out := make(map[int64]reportArtifactMeta, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := pg.Query(`SELECT id, format, locale, artifact_path, artifact_size, artifact_sha256 FROM reports WHERE id = ANY($1::bigint[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var m reportArtifactMeta
		if err := rows.Scan(&id, &m.Format, &m.Locale, &m.ArtifactPath, &m.ArtifactSize, &m.ArtifactSHA256); err != nil {
			return nil, err
		}
		out[id] = m
	}
	return out, rows.Err()
}
