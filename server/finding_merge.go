// finding 人工合并的 HTTP 入口（E-04，0.15.174）。
//
// 0.15.35 的裁决「自动标记，不自动合并」在这里获得执行面：POST merge 是操作者
// 显式行使人权（db 层全守卫+审计，本层只做参数/存在性预检与错误码映射）；
// GET merge 视图与 GET dedup-candidates 是人工的两只眼睛——看一条记录的合并
// 账本、看待裁决的候选组。没有自动合并端点，以后也不该有。
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
)

// mergeFinding 是 POST /api/exploration/findings/{id}/merge：把 child_id 并入
// 路径上的父 finding。严重度冲突时 db 层拒绝（ErrDedupSeverityConflict），前端
// 确认同根因后带 override_severity_conflict=true 重试——override 记进审计。
func (s *Server) mergeFinding(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	parentID := int64(atoiDefault(r.PathValue("id"), 0))
	if parentID <= 0 {
		writeErr(w, 400, "bad finding id")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req struct {
		ChildID                   int64 `json:"child_id"`
		OverrideSeverityConflict  bool  `json:"override_severity_conflict"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, 400, "bad json: "+err.Error())
		}
		return
	}
	if req.ChildID <= 0 {
		writeErr(w, 400, "child_id is required")
		return
	}
	// 存在性预检给干净的 404（db 层守卫再兜一道：键不一致/状态不对在事务里拒绝）。
	parent, err := pg.GetFinding(parentID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if parent == nil {
		writeErr(w, 404, "finding not found")
		return
	}
	child, err := pg.GetFinding(req.ChildID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if child == nil {
		writeErr(w, 404, "child finding not found")
		return
	}
	// endpoint 从各自证据抽取（db 层不依赖 evidence 包）；找不到就是空——不硬造出处。
	locations, mergeCount, err := pg.MergeFindingIntoParent(r.Context(), req.ChildID, parentID,
		"operator", evidence.FirstEvidenceURL(child.Evidence), evidence.FirstEvidenceURL(parent.Evidence),
		req.OverrideSeverityConflict)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrDedupSeverityConflict):
			writeErr(w, 409, err.Error())
		case errors.Is(err, db.ErrDedupSelfMerge),
			errors.Is(err, db.ErrDedupAlreadyMerged),
			errors.Is(err, db.ErrDedupParentIsChild),
			errors.Is(err, db.ErrDedupKeyMismatch),
			errors.Is(err, db.ErrDedupEmptyKey):
			writeErr(w, 409, err.Error())
		default:
			writeErr(w, 500, err.Error())
		}
		return
	}
	writeJSON(w, 200, map[string]any{
		"finding_id":       parentID,
		"merge_count":      mergeCount,
		"affected_locations": locations,
	})
}

// findingDedupCandidates 是 GET /api/exploration/findings/dedup-candidates：
// 待人工裁决的同根因组清单（severity_conflict/cross_task 标志给裁决提示）。
func (s *Server) findingDedupCandidates(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	taskID := int64(atoiDefault(q.Get("task_id"), 0))
	limit := findingPaginationParam(q.Get("limit"), 100, 100)
	groups, err := pg.ListDedupCandidates(r.Context(), taskID, limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if groups == nil {
		groups = []db.DedupCandidateGroup{}
	}
	writeJSON(w, 200, map[string]any{"groups": groups})
}

// getFindingMerge 是 GET /api/exploration/findings/{id}/merge：一条 finding 的
// 合并视图（父：子清单+账本；子：is_duplicate+父指针）。
func (s *Server) getFindingMerge(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id := int64(atoiDefault(r.PathValue("id"), 0))
	if id <= 0 {
		writeErr(w, 400, "bad finding id")
		return
	}
	view, err := pg.GetFindingMergeView(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "finding not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, view)
}
