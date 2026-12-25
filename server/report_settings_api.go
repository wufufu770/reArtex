package server

// RC-2：出具方设置（单例）+ Logo 上传/展示/清除。
//
// 安全纪律（强于 AntiFox 参考实现仅 os.path.exists(logo_path) 的弱校验）：
//  1. 用户永远不控制落盘路径——上传文件名先 filepath.Base，再按扩展名白名单生成
//     logo-<内容哈希>.<ext>，只存受控工作区相对路径；
//  2. 读/写/删一律走 s.wsResolve（词法折叠 + EvalSymlinks）+ 受控目录 realpath
//     比对 + O_NOFOLLOW 写盘，拒绝任何符号链接逃逸；
//  3. 拒绝控制面秘密路径（.env / jwt.key / secrets/ / config.json / .ssh 等），
//     包括符号链接指向这些路径的情形；
//  4. 上传仅收 PNG（DOCX 封面只嵌 PNG，杜绝非 PNG 静默不嵌入）+ 8MB 上限 +
//     nosniff 响应头；历史 jpg/jpeg/svg/webp 仍可按 MIME 展示。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderstore"
)

const (
	reportSettingsTable       = "report_settings"
	reportLogoMaxBytes        = 8 << 20
	reportCompanyNameMaxRunes = 256
	reportLogoDirRel          = "report-settings/logo"
	reportArtifactDirRel      = "reports/artifacts"
)

// errReportFileTooLarge 标记受控文件在 openReportControlledFile 的 fd Stat 上超限。
var errReportFileTooLarge = errors.New("受控文件超过大小上限")

var reportLogoMIME = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".svg":  "image/svg+xml",
	".webp": "image/webp",
}

// registerReportSettingsRoutes 由父会话在 server/server.go 路由总表里接线。
func (s *Server) registerReportSettingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/report-settings", s.reportSettingsGet)
	mux.HandleFunc("PUT /api/report-settings", s.reportSettingsPut)
	mux.HandleFunc("GET /api/report-settings/logo", s.reportSettingsLogoShow)
	mux.HandleFunc("POST /api/report-settings/logo", s.reportSettingsLogoUpload)
	mux.HandleFunc("DELETE /api/report-settings/logo", s.reportSettingsLogoClear)
}

// reportSettings 是 report_settings 单例行的对外形态。personnel 为 JSON 数组原文。
type reportSettings struct {
	CompanyName   string          `json:"company_name"`
	CompanyNameEN string          `json:"company_name_en"`
	LogoPath      string          `json:"logo_path"`
	Personnel     json.RawMessage `json:"personnel"`
	CVSSVersion   string          `json:"cvss_version"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// loadReportSettings 读单例行；表缺失时由 EnsureReportSettingsSchema 兜底。
func loadReportSettings(pg *db.DB) (*reportSettings, error) {
	if err := pg.EnsureReportSettingsSchema(); err != nil {
		return nil, err
	}
	rs := &reportSettings{Personnel: json.RawMessage("[]")}
	var personnel string
	err := pg.QueryRow(`SELECT company_name, company_name_en, logo_path, personnel_json, cvss_version, updated_at
FROM report_settings WHERE id=1`).
		Scan(&rs.CompanyName, &rs.CompanyNameEN, &rs.LogoPath, &personnel, &rs.CVSSVersion, &rs.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if personnel = strings.TrimSpace(personnel); personnel == "" {
		personnel = "[]"
	}
	rs.Personnel = json.RawMessage(personnel)
	return rs, nil
}

// validPersonnelJSON 校验人员列表是合法 JSON 数组且体积可控。
func validPersonnelJSON(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 64<<10 {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "[") && json.Valid([]byte(trimmed))
}

func validCVSSVersion(v string) bool {
	switch strings.TrimSpace(v) {
	case "", "2.0", "3.0", "3.1", "4.0":
		return true
	}
	return false
}

// reportSettingsGet GET /api/report-settings —— 单例读取（永不 404：启动期已 INSERT id=1）。
func (s *Server) reportSettingsGet(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	rs, err := loadReportSettings(pg)
	if err != nil {
		writeErr(w, 500, "读取出具方设置失败: "+err.Error())
		return
	}
	writeJSON(w, 200, rs)
}

// reportSettingsPut PUT /api/report-settings —— 更新单例（logo_path 交由上传/清除端点管理）。
func (s *Server) reportSettingsPut(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		CompanyName   *string         `json:"company_name"`
		CompanyNameEN *string         `json:"company_name_en"`
		Personnel     json.RawMessage `json:"personnel"`
		CVSSVersion   *string         `json:"cvss_version"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Personnel != nil && !validPersonnelJSON(string(req.Personnel)) {
		writeErr(w, 400, "personnel 必须是合法 JSON 数组（≤64KB）")
		return
	}
	if req.CVSSVersion != nil && !validCVSSVersion(*req.CVSSVersion) {
		writeErr(w, 400, "cvss_version 仅支持 2.0 / 3.0 / 3.1 / 4.0")
		return
	}
	var companyName, companyNameEN, personnel, cvssVersion *string
	if req.CompanyName != nil {
		v := strings.TrimSpace(*req.CompanyName)
		if utf8.RuneCountInString(v) > reportCompanyNameMaxRunes {
			writeErr(w, 400, fmt.Sprintf("company_name 不得超过 %d 字符", reportCompanyNameMaxRunes))
			return
		}
		companyName = &v
	}
	if req.CompanyNameEN != nil {
		v := strings.TrimSpace(*req.CompanyNameEN)
		if utf8.RuneCountInString(v) > reportCompanyNameMaxRunes {
			writeErr(w, 400, fmt.Sprintf("company_name_en 不得超过 %d 字符", reportCompanyNameMaxRunes))
			return
		}
		companyNameEN = &v
	}
	if req.Personnel != nil {
		p := strings.TrimSpace(string(req.Personnel))
		if p == "" {
			p = "[]"
		}
		personnel = &p
	}
	if req.CVSSVersion != nil {
		v := strings.TrimSpace(*req.CVSSVersion)
		if v == "" {
			v = "3.1"
		}
		cvssVersion = &v
	}
	// 单条 CASE WHEN UPDATE：只写请求显式提供的列，避免「整行读覆盖」的 lost update。
	_, err := pg.Exec(`UPDATE report_settings SET
company_name = CASE WHEN $1::text IS NULL THEN company_name ELSE $1 END,
company_name_en = CASE WHEN $2::text IS NULL THEN company_name_en ELSE $2 END,
personnel_json = CASE WHEN $3::text IS NULL THEN personnel_json ELSE $3 END,
cvss_version = CASE WHEN $4::text IS NULL THEN cvss_version ELSE $4 END,
updated_at = now()
WHERE id=1`, companyName, companyNameEN, personnel, cvssVersion)
	if err != nil {
		writeErr(w, 500, "保存出具方设置失败: "+err.Error())
		return
	}
	cur, err := loadReportSettings(pg)
	if err != nil {
		writeErr(w, 500, "读取出具方设置失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "settings": cur})
}

// openReportControlledFile 以 O_NOFOLLOW 打开已做 realpath 校验的文件，并在 fd 上
// Stat / 读取，消除 EvalSymlinks 与后续 Stat/ReadFile 之间的 TOCTOU 换链窗口。
func openReportControlledFile(real string, maxBytes int64) (*os.File, error) {
	f, err := os.OpenFile(real, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("受控文件不是常规文件")
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		_ = f.Close()
		return nil, errReportFileTooLarge
	}
	return f, nil
}

// ── 受控路径与秘密路径防线（Logo / 报告产物共用）───────────────────────────

// withinDir 判断 p 是否位于 dir 内（含自身）。
func withinDir(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(os.PathSeparator))
}

// reportSecretPathMarkers 是控制面秘密路径特征；命中任一片段一律拒绝。
var reportSecretPathMarkers = []string{
	".env", "jwt.key", "master.key", "key.secret", "pg_dsn", "secrets", ".ssh", "credentials", "config.json",
}

// reportPathEscapesControlPlane 用 realpath 与工作区 secrets 目录双重核对，
// 拒绝任何逃逸或指向控制面秘密文件的路径（包括符号链接链）。
func reportPathEscapesControlPlane(realPath, realWorkspace string) bool {
	if !withinDir(realPath, realWorkspace) {
		return true
	}
	for _, part := range strings.Split(filepath.Clean(realPath), string(os.PathSeparator)) {
		lp := strings.ToLower(part)
		for _, marker := range reportSecretPathMarkers {
			if strings.Contains(lp, marker) {
				return true
			}
		}
	}
	if secReal, err := filepath.EvalSymlinks(filepath.Join(realWorkspace, "secrets")); err == nil {
		if withinDir(realPath, secReal) {
			return true
		}
	}
	return false
}

// resolveReportControlledPath 把相对路径严格约束在 allowedDirRel 下：
// 拒绝绝对路径 / .. / 反斜杠，走 wsResolve 的 EvalSymlinks，再比对 realpath，
// 最后拒绝控制面秘密路径。返回 (abs, real, true)；失败返回 false。
func (s *Server) resolveReportControlledPath(rel, allowedDirRel string) (string, string, bool) {
	rel = strings.TrimSpace(rel)
	if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, `\`) || strings.Contains(rel, "\x00") {
		return "", "", false
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == ".." {
			return "", "", false
		}
	}
	allowedAbs, ok := s.wsResolve(allowedDirRel)
	if !ok {
		return "", "", false
	}
	realAllowed, err := filepath.EvalSymlinks(allowedAbs)
	if err != nil {
		// 受控目录尚未创建（首次 Logo 上传）：回溯到最近存在祖先做同样的
		// realpath + 控制面秘密校验，避免把合法首次上传误判为路径逃逸。
		realAllowed, err = resolveExistingAncestor(allowedAbs)
		if err != nil {
			return "", "", false
		}
	}
	realWorkspace, err := filepath.EvalSymlinks(s.m.dir)
	if err != nil {
		return "", "", false
	}
	if reportPathEscapesControlPlane(realAllowed, realWorkspace) {
		return "", "", false
	}
	abs, ok := s.wsResolve(rel)
	if !ok || !withinDir(abs, allowedAbs) {
		return "", "", false
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// 目标尚不存在（写盘前）：回溯到最近存在祖先并校验其真实路径。
		real, err = resolveExistingAncestor(abs)
		if err != nil {
			return "", "", false
		}
	}
	if !withinDir(real, realAllowed) || reportPathEscapesControlPlane(real, realWorkspace) {
		return "", "", false
	}
	return abs, real, true
}

// reportSettingsLogoUpload POST /api/report-settings/logo —— multipart 字段 file。
func (s *Server) reportSettingsLogoUpload(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, reportLogoMaxBytes+(64<<10))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超过 8MB: "+err.Error())
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, 400, "缺少上传文件（表单字段 file）")
		return
	}
	defer f.Close()
	base := filepath.Base(strings.ReplaceAll(hdr.Filename, `\`, "/"))
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		writeErr(w, 400, "非法文件名")
		return
	}
	ext := strings.ToLower(filepath.Ext(base))
	if ext != ".png" {
		writeErr(w, 400, "仅支持 PNG 格式 Logo：DOCX 封面只嵌入 PNG，非 PNG 不会静默丢失；请转换后重新上传")
		return
	}
	if _, ok := reportLogoMIME[ext]; !ok {
		writeErr(w, 400, "仅支持 PNG 格式 Logo")
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, reportLogoMaxBytes+1))
	if err != nil {
		writeErr(w, 400, "读取上传文件失败: "+err.Error())
		return
	}
	if len(data) == 0 {
		writeErr(w, 400, "上传文件不能为空")
		return
	}
	if len(data) > reportLogoMaxBytes {
		writeErr(w, 400, "Logo 不得超过 8MB")
		return
	}
	sum := sha256.Sum256(data)
	name := "logo-" + hex.EncodeToString(sum[:8]) + ext
	rel := reportLogoDirRel + "/" + name
	abs, _, ok := s.resolveReportControlledPath(rel, reportLogoDirRel)
	if !ok {
		writeErr(w, 400, "Logo 落盘路径被安全策略拒绝")
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		writeErr(w, 500, "建 Logo 目录失败: "+err.Error())
		return
	}
	out, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNoFollow, 0o640)
	if err != nil {
		writeErr(w, 500, "写 Logo 失败: "+err.Error())
		return
	}
	_, werr := out.Write(data)
	cerr := out.Close()
	if werr != nil || cerr != nil {
		writeErr(w, 500, "写 Logo 失败")
		return
	}
	if _, err := pg.Exec(`UPDATE report_settings SET logo_path=$1, updated_at=now() WHERE id=1`, rel); err != nil {
		// 写盘成功而 DB 更新失败：清理孤儿文件（若该内容哈希文件已被当前单例引用则保留）。
		referenced := false
		if cur, rerr := loadReportSettings(pg); rerr == nil && cur.LogoPath == rel {
			referenced = true
		}
		if !referenced {
			if rerr := os.Remove(abs); rerr != nil && !os.IsNotExist(rerr) {
				log.Printf("[report-settings] 清理孤儿 Logo %s 失败: %v", rel, rerr)
			}
		}
		writeErr(w, 500, "保存 Logo 路径失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "logo_path": rel, "url": "/api/report-settings/logo"})
}

// reportSettingsLogoShow GET /api/report-settings/logo —— 展示已上传 Logo。
func (s *Server) reportSettingsLogoShow(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	rs, err := loadReportSettings(pg)
	if err != nil {
		writeErr(w, 500, "读取出具方设置失败: "+err.Error())
		return
	}
	if strings.TrimSpace(rs.LogoPath) == "" {
		writeErr(w, 404, "尚未设置 Logo")
		return
	}
	_, real, ok := s.resolveReportControlledPath(rs.LogoPath, reportLogoDirRel)
	if !ok {
		writeErr(w, 403, "Logo 路径被安全策略拒绝")
		return
	}
	f, err := openReportControlledFile(real, reportLogoMaxBytes)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, errReportFileTooLarge) {
			writeErr(w, 404, "Logo 文件不存在或超限")
			return
		}
		writeErr(w, 500, "读取 Logo 失败: "+err.Error())
		return
	}
	ext := strings.ToLower(filepath.Ext(real))
	ct, ok := reportLogoMIME[ext]
	if !ok {
		_ = f.Close()
		writeErr(w, 403, "Logo 扩展名不在白名单")
		return
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		writeErr(w, 500, "读取 Logo 失败: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if ext == ".svg" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	}
	// 刷新后立即看到新 Logo（旧 60s 缓存会让用户误以为上传/清除未生效）。
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// reportLogoReferencedByTemplate 检查模板是否仍通过 logo_path 共享该 Logo 文件。
// 查询失败一律按「仍被引用」处理（fail-closed：宁可留孤儿文件也不误删共享件）。
func reportLogoReferencedByTemplate(pg *db.DB, rel string) bool {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return false
	}
	if err := pg.EnsureReportTemplatesSchema(); err != nil {
		log.Printf("[report-settings] 检查模板 Logo 引用失败: %v", err)
		return true
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM report_templates WHERE logo_path = $1`, rel).Scan(&n); err != nil {
		log.Printf("[report-settings] 检查模板 Logo 引用失败: %v", err)
		return true
	}
	return n > 0
}

// reportSettingsLogoClear DELETE /api/report-settings/logo —— 清除单例引用；
// 仅当没有模板共享该 Logo 文件时才删物理文件，否则保留共享件。
func (s *Server) reportSettingsLogoClear(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	rs, err := loadReportSettings(pg)
	if err != nil {
		writeErr(w, 500, "读取出具方设置失败: "+err.Error())
		return
	}
	old := strings.TrimSpace(rs.LogoPath)
	shared := reportLogoReferencedByTemplate(pg, old)
	// 条件 UPDATE（CAS）：先复核 logo_path 仍等于旧值，再清除单例引用并按需删文件，
	// 避免并发上传期间误删新 Logo。
	tag, err := pg.Exec(`UPDATE report_settings SET logo_path='', updated_at=now() WHERE id=1 AND logo_path=$1`, old)
	if err != nil {
		writeErr(w, 500, "清除 Logo 失败: "+err.Error())
		return
	}
	n, err := tag.RowsAffected()
	if err != nil {
		writeErr(w, 500, "清除 Logo 失败: "+err.Error())
		return
	}
	if n == 0 {
		writeErr(w, 409, "Logo 已被其他操作变更，请重试")
		return
	}
	fileDeleted := false
	if old != "" && !shared {
		if abs, _, ok := s.resolveReportControlledPath(old, reportLogoDirRel); ok {
			if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
				// 文件删除失败不影响 DB 引用已清除（fail-visible 日志）。
				log.Printf("[report-settings] 清理旧 Logo 失败 %s: %v", old, err)
			} else {
				fileDeleted = true
			}
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "file_deleted": fileDeleted, "shared_with_templates": shared})
}

// reportLogoPNGForDocx 仅当已设 Logo 为受控 PNG 且尺寸可解析时返回 PNG 字节，
// 供 docxBuilder.image 嵌入封面；非法/非 PNG/超限一律返回 false（不炸文档）。
func (s *Server) reportLogoPNGForDocx(rel string) ([]byte, bool) {
	rel = strings.TrimSpace(rel)
	if rel == "" || strings.ToLower(filepath.Ext(rel)) != ".png" {
		return nil, false
	}
	_, real, ok := s.resolveReportControlledPath(rel, reportLogoDirRel)
	if !ok {
		return nil, false
	}
	f, err := openReportControlledFile(real, reportLogoMaxBytes)
	if err != nil {
		return nil, false
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return nil, false
	}
	if _, _, err := renderstore.PNGDimensions(data); err != nil {
		return nil, false
	}
	return data, true
}

// reportMimeByExt 是报告下载扩展名 → MIME 的白名单映射（错误扩展名拒绝）。
func reportMimeByExt(ext string) (string, bool) {
	switch strings.ToLower(ext) {
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8", true
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document", true
	}
	return "", false
}

// reportSafeFilename 按严格白名单构造受控产物文件名（拒绝任何用户路径）。
func reportSafeFilename(id int64, format, locale string) (string, bool) {
	if id <= 0 {
		return "", false
	}
	loc := normalizeReportLocale(locale)
	switch format {
	case "md":
		return fmt.Sprintf("report-%d-md-%s.md", id, loc), true
	case "docx":
		return fmt.Sprintf("report-%d-docx-%s.docx", id, loc), true
	}
	return "", false
}

// normalizeReportLocale 与 report 包三语口径一致（避免循环依赖，仅做归一）。
func normalizeReportLocale(locale string) string {
	switch strings.ToLower(strings.TrimSpace(locale)) {
	case "zh-tw", "zh_tw", "zh-hant", "hant", "tw":
		return "zh-TW"
	case "en", "en-us", "en_us", "en-gb", "english":
		return "en-US"
	default:
		return "zh-CN"
	}
}

// reportAttachmentName 生成 Content-Disposition 的附件文件名（清洗非法字符，
// 只保留安全白名单字符，避免标题里的路径分隔符/控制字符污染下载头）。
func reportAttachmentName(title, ext string) string {
	base := filepath.Base(strings.ReplaceAll(strings.TrimSpace(title), `\`, "/"))
	var sb strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-' || r == '_' || r == '.' || r == ' ' || r > 0x7f:
			sb.WriteRune(r)
		}
	}
	name := strings.TrimSpace(sb.String())
	if name == "" || name == "." || name == ".." {
		name = "report"
	}
	if len(name) > 120 {
		name = strings.TrimRight(name[:120], " .")
	}
	return name + ext
}
