package server

// 报告模板 API（0.15.182 F-07；RC-2 增命名预设元数据）—— Markdown 模板的增删改查。
// 模板是全局件（不分任务）；report_gen 的 template_id 消费面见 report_gen.go。
// 可空元数据优先级「模板 > 单例设置」：模板未填的列回退 report_settings 单例，
// 旧模板 body 渲染不回归。

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/Autumn-27/artex/db"
)

func (s *Server) registerReportTemplateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/report-templates", s.reportTemplatesList)
	mux.HandleFunc("POST /api/report-templates", s.reportTemplatesCreate)
	mux.HandleFunc("PUT /api/report-templates/{id}", s.reportTemplatesUpdate)
	mux.HandleFunc("DELETE /api/report-templates/{id}", s.reportTemplatesDelete)
}

const reportTemplateMetaCols = `id, name, COALESCE(description,''), body, created_by, created_at, updated_at,
company_name, company_name_en, logo_path, personnel_json, cvss_version, locale`

// reportTemplateFull 是 db.ReportTemplate + RC-2 可空预设元数据。
type reportTemplateFull struct {
	db.ReportTemplate
	CompanyName   *string `json:"company_name"`
	CompanyNameEN *string `json:"company_name_en"`
	LogoPath      *string `json:"logo_path"`
	PersonnelJSON *string `json:"personnel_json"`
	CVSSVersion   *string `json:"cvss_version"`
	Locale        *string `json:"locale"`
}

func scanReportTemplateFull(sc interface{ Scan(...any) error }) (*reportTemplateFull, error) {
	var t reportTemplateFull
	err := sc.Scan(&t.ID, &t.Name, &t.Description, &t.Body, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt,
		&t.CompanyName, &t.CompanyNameEN, &t.LogoPath, &t.PersonnelJSON, &t.CVSSVersion, &t.Locale)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

func getReportTemplateFull(pg *db.DB, id int64) (*reportTemplateFull, error) {
	if err := pg.EnsureReportTemplatesSchema(); err != nil {
		return nil, err
	}
	return scanReportTemplateFull(pg.QueryRow(`SELECT `+reportTemplateMetaCols+` FROM report_templates WHERE id=$1`, id))
}

func validateTemplateMeta(s *Server, companyName, companyNameEN, logoPath, personnelJSON, cvssVersion, locale *string) error {
	if personnelJSON != nil && !validPersonnelJSON(*personnelJSON) {
		return errors.New("personnel_json 必须是合法 JSON 数组（≤64KB）")
	}
	if cvssVersion != nil && !validCVSSVersion(*cvssVersion) {
		return errors.New("cvss_version 仅支持 2.0 / 3.0 / 3.1 / 4.0")
	}
	if locale != nil && strings.TrimSpace(*locale) != "" {
		switch normalizeReportLocale(*locale) {
		case "zh-CN", "zh-TW", "en-US":
		default:
			return errors.New("locale 仅支持 zh-CN / zh-TW / en-US")
		}
	}
	if logoPath != nil && strings.TrimSpace(*logoPath) != "" {
		if _, _, ok := s.resolveReportControlledPath(*logoPath, reportLogoDirRel); !ok {
			return errors.New("logo_path 必须是受控的 report-settings/logo/ 相对路径")
		}
	}
	return nil
}

// reportTemplatesList GET /api/report-templates —— 全量列表（模板量小不分页）。
func (s *Server) reportTemplatesList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if err := pg.EnsureReportTemplatesSchema(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	rows, err := pg.Query(`SELECT ` + reportTemplateMetaCols + ` FROM report_templates ORDER BY name`)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	items := []reportTemplateFull{}
	for rows.Next() {
		t, err := scanReportTemplateFull(rows)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		items = append(items, *t)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"templates": items, "count": len(items)})
}

type reportTemplateReq struct {
	Name          string  `json:"name"`
	Description   string  `json:"description"`
	Body          string  `json:"body"`
	CompanyName   *string `json:"company_name"`
	CompanyNameEN *string `json:"company_name_en"`
	LogoPath      *string `json:"logo_path"`
	PersonnelJSON *string `json:"personnel_json"`
	CVSSVersion   *string `json:"cvss_version"`
	Locale        *string `json:"locale"`
}

// reportTemplatesCreate POST /api/report-templates —— 新建（同名覆盖更新，
// UNIQUE(name) ON CONFLICT 语义：模板名是操作者的引用键）。
func (s *Server) reportTemplatesCreate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req reportTemplateReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateTemplateMeta(s, req.CompanyName, req.CompanyNameEN, req.LogoPath, req.PersonnelJSON, req.CVSSVersion, req.Locale); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	id, err := pg.CreateReportTemplate(req.Name, req.Description, req.Body, "operator")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if _, err := updateReportTemplateMeta(pg, id, req.CompanyName, req.CompanyNameEN, req.LogoPath, req.PersonnelJSON, req.CVSSVersion, req.Locale); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

// updateReportTemplateMeta 写 RC-2 可空预设列（NULL = 回退单例设置）。
func updateReportTemplateMeta(pg *db.DB, id int64, companyName, companyNameEN, logoPath, personnelJSON, cvssVersion, locale *string) (bool, error) {
	if companyName == nil && companyNameEN == nil && logoPath == nil && personnelJSON == nil && cvssVersion == nil && locale == nil {
		return true, nil
	}
	loc := (*string)(nil)
	if locale != nil {
		v := normalizeReportLocale(*locale)
		loc = &v
	}
	tag, err := pg.Exec(`UPDATE report_templates SET
company_name = COALESCE($2, company_name),
company_name_en = COALESCE($3, company_name_en),
logo_path = COALESCE($4, logo_path),
personnel_json = COALESCE($5, personnel_json),
cvss_version = COALESCE($6, cvss_version),
locale = COALESCE($7, locale),
updated_at = now()
WHERE id=$1`, id, nilIfEmpty(companyName), nilIfEmpty(companyNameEN), nilIfEmpty(logoPath), nilIfEmpty(personnelJSON), nilIfEmpty(cvssVersion), loc)
	if err != nil {
		return false, err
	}
	n, _ := tag.RowsAffected()
	return n > 0, nil
}

func nilIfEmpty(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	v := strings.TrimSpace(*s)
	return &v
}

// reportTemplatesUpdate PUT /api/report-templates/{id} —— 改（可空 = 不改）。
func (s *Server) reportTemplatesUpdate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	var req struct {
		Name          *string `json:"name"`
		Description   *string `json:"description"`
		Body          *string `json:"body"`
		CompanyName   *string `json:"company_name"`
		CompanyNameEN *string `json:"company_name_en"`
		LogoPath      *string `json:"logo_path"`
		PersonnelJSON *string `json:"personnel_json"`
		CVSSVersion   *string `json:"cvss_version"`
		Locale        *string `json:"locale"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateTemplateMeta(s, req.CompanyName, req.CompanyNameEN, req.LogoPath, req.PersonnelJSON, req.CVSSVersion, req.Locale); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 先确认存在：可能只改元数据，pg.UpdateReportTemplate 会因基础列全空而返回 false。
	if err := pg.EnsureReportTemplatesSchema(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	var exists int
	if err := pg.QueryRow(`SELECT 1 FROM report_templates WHERE id=$1`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "模板不存在")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	if req.Name != nil || req.Description != nil || req.Body != nil {
		if _, err := pg.UpdateReportTemplate(id, req.Name, req.Description, req.Body); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	if _, err := updateReportTemplateMeta(pg, id, req.CompanyName, req.CompanyNameEN, req.LogoPath, req.PersonnelJSON, req.CVSSVersion, req.Locale); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// reportTemplatesDelete DELETE /api/report-templates/{id}。
func (s *Server) reportTemplatesDelete(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	deleted, err := pg.DeleteReportTemplate(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !deleted {
		writeErr(w, 404, "模板不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
