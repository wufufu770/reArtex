package server

// 报告模板 API（0.15.182 F-07）：Markdown 模板的增删改查。模板是全局件
// （不分任务）；report_gen 的 template_id 消费面见 report_gen.go。

import (
	"net/http"
)

func (s *Server) registerReportTemplateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/report-templates", s.reportTemplatesList)
	mux.HandleFunc("POST /api/report-templates", s.reportTemplatesCreate)
	mux.HandleFunc("PUT /api/report-templates/{id}", s.reportTemplatesUpdate)
	mux.HandleFunc("DELETE /api/report-templates/{id}", s.reportTemplatesDelete)
}

// reportTemplatesList GET /api/report-templates —— 全量列表（模板量小不分页）。
func (s *Server) reportTemplatesList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	items, err := pg.ListReportTemplates()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"templates": items, "count": len(items)})
}

type reportTemplateReq struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Body        string `json:"body"`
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
	id, err := pg.CreateReportTemplate(req.Name, req.Description, req.Body, "operator")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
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
		Name        *string `json:"name"`
		Description *string `json:"description"`
		Body        *string `json:"body"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	changed, err := pg.UpdateReportTemplate(id, req.Name, req.Description, req.Body)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if !changed {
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
