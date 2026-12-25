package server

// 报告模板 API（0.15.182 F-07；RC-2 增命名预设元数据）—— Markdown 模板的增删改查。
// 模板是全局件（不分任务）；report_gen 的 template_id 消费面见 report_gen.go。
// 可空元数据优先级「模板 > 单例设置」：模板未填的列回退 report_settings 单例，
// 旧模板 body 渲染不回归。

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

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
	if companyName != nil && utf8.RuneCountInString(strings.TrimSpace(*companyName)) > reportCompanyNameMaxRunes {
		return fmt.Errorf("company_name 不得超过 %d 字符", reportCompanyNameMaxRunes)
	}
	if companyNameEN != nil && utf8.RuneCountInString(strings.TrimSpace(*companyNameEN)) > reportCompanyNameMaxRunes {
		return fmt.Errorf("company_name_en 不得超过 %d 字符", reportCompanyNameMaxRunes)
	}
	if personnelJSON != nil && !validPersonnelJSON(*personnelJSON) {
		return errors.New("personnel_json 必须是合法 JSON 数组（≤64KB）")
	}
	if cvssVersion != nil && !validCVSSVersion(*cvssVersion) {
		return errors.New("cvss_version 仅支持 2.0 / 3.0 / 3.1 / 4.0")
	}
	// 校验原值属于白名单枚举，不能经 normalizeReportLocale 静默归一成 zh-CN；
	// 空串表示显式清空模板覆盖（回退单例设置）。
	if locale != nil {
		switch strings.TrimSpace(*locale) {
		case "", "zh-CN", "zh-TW", "en-US":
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
	Overwrite     bool    `json:"overwrite"` // 仅在显式为 true 时允许同名 POST 覆盖
	CompanyName   *string `json:"company_name"`
	CompanyNameEN *string `json:"company_name_en"`
	LogoPath      *string `json:"logo_path"`
	PersonnelJSON *string `json:"personnel_json"`
	CVSSVersion   *string `json:"cvss_version"`
	Locale        *string `json:"locale"`
}

// reportTemplatesCreate POST /api/report-templates —— 新建；同名默认返回 409
// （避免静默抹掉已有正文与 RC-2 元数据），提示改用 PUT 更新，或显式传
// overwrite=true 才执行覆盖（此时同步重置全部元数据，避免旧值残留）。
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
	name := strings.TrimSpace(req.Name)
	body := strings.TrimSpace(req.Body)
	if name == "" {
		writeErr(w, 400, "模板名不能为空")
		return
	}
	if body == "" {
		writeErr(w, 400, "模板正文不能为空")
		return
	}
	if err := pg.EnsureReportTemplatesSchema(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	meta := reportTemplateMetaArgs(req.CompanyName, req.CompanyNameEN, req.LogoPath, req.PersonnelJSON, req.CVSSVersion, req.Locale, true)
	query := `INSERT INTO report_templates
(name, description, body, created_by, company_name, company_name_en, logo_path, personnel_json, cvss_version, locale)
VALUES ($1, $2, $3, 'operator', $4, $5, $6, $7, $8, $9)
ON CONFLICT (name) DO NOTHING RETURNING id`
	if req.Overwrite {
		// 显式覆盖：一条 UPSERT 同时重置正文与全部 RC-2 元数据（缺席 ⇒ NULL），
		// 杜绝「旧模板元数据残留、回退单例不可达」。
		query = `INSERT INTO report_templates
(name, description, body, created_by, company_name, company_name_en, logo_path, personnel_json, cvss_version, locale)
VALUES ($1, $2, $3, 'operator', $4, $5, $6, $7, $8, $9)
ON CONFLICT (name) DO UPDATE SET
description = EXCLUDED.description, body = EXCLUDED.body, updated_at = now(),
company_name = EXCLUDED.company_name, company_name_en = EXCLUDED.company_name_en,
logo_path = EXCLUDED.logo_path, personnel_json = EXCLUDED.personnel_json,
cvss_version = EXCLUDED.cvss_version, locale = EXCLUDED.locale
RETURNING id`
	}
	var id int64
	err := pg.QueryRow(query, name, req.Description, body, meta[0], meta[1], meta[2], meta[3], meta[4], meta[5]).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 409, "同名模板已存在：请改用 PUT /api/report-templates/{id} 更新，或显式传 overwrite=true 覆盖")
		return
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

// reportTemplateMetaSetSQL 生成 6 个可空预设列的 CASE WHEN 赋值子句：
// NULL = 不改（PUT）；空串 = 显式清空为 NULL（回退单例设置）；其余 = 写入新值。
// 这样 COALESCE 无法区分的「缺席」与「显式清空」在 SQL 层彻底分开。
func reportTemplateMetaSetSQL(startParam int) string {
	cols := []string{"company_name", "company_name_en", "logo_path", "personnel_json", "cvss_version", "locale"}
	parts := make([]string, 0, len(cols))
	for i, col := range cols {
		p := startParam + i
		parts = append(parts, fmt.Sprintf("%s = CASE WHEN $%d::text IS NULL THEN %s WHEN $%d = '' THEN NULL ELSE $%d END",
			col, p, col, p, p))
	}
	return strings.Join(parts, ",\n")
}

// reportTemplateMetaArgs 归一化 RC-2 元数据为 SQL 参数：
//   - PUT：nil ⇒ SQL NULL（CASE 视为「不改」）；显式空串 ⇒ SQL ”（CASE 清空为 NULL）；
//   - POST（postMode）：nil / 空串一律 ⇒ SQL NULL（同名覆盖重置元数据、新模板回退单例）。
func reportTemplateMetaArgs(companyName, companyNameEN, logoPath, personnelJSON, cvssVersion, locale *string, postMode bool) [6]any {
	arg := func(v *string, norm func(string) string) any {
		if v == nil {
			return nil
		}
		s := strings.TrimSpace(*v)
		if s == "" {
			if postMode {
				return nil
			}
			return ""
		}
		if norm != nil {
			s = norm(s)
		}
		return s
	}
	return [6]any{
		arg(companyName, nil), arg(companyNameEN, nil), arg(logoPath, nil),
		arg(personnelJSON, nil), arg(cvssVersion, nil), arg(locale, normalizeReportLocale),
	}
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
	if err := pg.EnsureReportTemplatesSchema(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	var name *string
	if req.Name != nil {
		v := strings.TrimSpace(*req.Name)
		if v == "" {
			writeErr(w, 400, "模板名不能为空")
			return
		}
		name = &v
	}
	if req.Body != nil && strings.TrimSpace(*req.Body) == "" {
		writeErr(w, 400, "模板正文不能为空")
		return
	}
	// 单条 UPDATE 合并基础列与 RC-2 元数据：非事务两步 UPDATE 的 lost update /
	// 半更新窗口消失；最终 RowsAffected=0 即 404。
	meta := reportTemplateMetaArgs(req.CompanyName, req.CompanyNameEN, req.LogoPath, req.PersonnelJSON, req.CVSSVersion, req.Locale, false)
	tag, err := pg.Exec(`UPDATE report_templates SET
name = CASE WHEN $2::text IS NULL THEN name ELSE $2 END,
description = CASE WHEN $3::text IS NULL THEN description ELSE $3 END,
body = CASE WHEN $4::text IS NULL THEN body ELSE $4 END,
`+reportTemplateMetaSetSQL(5)+`,
updated_at = now()
WHERE id=$1`, id, name, req.Description, req.Body, meta[0], meta[1], meta[2], meta[3], meta[4], meta[5])
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	n, err := tag.RowsAffected()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if n == 0 {
		writeErr(w, 404, "模板不存在")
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
