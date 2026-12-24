package server

// 意图冲突 REST（0.14.1 批次二 E 的后端半边）：
//
//	GET  /api/intents/conflicts?task_id=N[&state=]   冲突清单（含裁决/理由/reopen 数）
//	POST /api/intents/conflicts/{id}/reopen          重开（人工覆盖或新事实；写审计链）
//
// 全部挂 requireAuth（bizRoutes 同层）。前端冲突块在 0.14.2 接入。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
)

func (s *Server) registerIntentConflictRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/intents/conflicts", s.intentConflictList)
	mux.HandleFunc("POST /api/intents/conflicts/{id}/reopen", s.intentConflictReopen)
}

func (s *Server) intentConflictList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID, _ := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64)
	if taskID <= 0 {
		writeErr(w, 400, "task_id 为必填")
		return
	}
	var eid int64
	if err := pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, taskID).Scan(&eid); err != nil || eid <= 0 {
		writeErr(w, 404, "任务不存在")
		return
	}
	conflicts, err := pg.ListConflictsByExploration(eid, r.URL.Query().Get("state"), 200)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"conflicts": conflicts, "total": len(conflicts)})
}

func (s *Server) intentConflictReopen(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "id 非法")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if req.Reason == "" {
		writeErr(w, 400, "重开理由必填（写审计链）")
		return
	}
	if err := pg.ReopenConflict(id); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// CONFLICT-REOPEN-ERR-1：重开后的压制意图释放失败必须 500 带落点，
	// 不能返回无保留 ok:true 让前端谎报「被压制的意图已恢复待命」。
	var aNode, bNode int64
	releaseErr := pg.QueryRow(`SELECT a_node_id, b_node_id FROM intent_conflicts WHERE id=$1`, id).Scan(&aNode, &bNode)
	if releaseErr == nil {
		if e := pg.ReleaseIntentForArbitration(aNode); e != nil {
			releaseErr = fmt.Errorf("释放 A 侧意图 %d 失败: %w", aNode, e)
		}
	}
	if releaseErr == nil {
		if e := pg.ReleaseIntentForArbitration(bNode); e != nil {
			releaseErr = fmt.Errorf("释放 B 侧意图 %d 失败: %w", bNode, e)
		}
	}
	s.appendArbitrationAudit("intent-arbitration", "conflict-reopen",
		"conflict="+strconv.FormatInt(id, 10)+" 人工重开",
		map[string]any{"conflict_id": id, "reason": req.Reason, "resolved_by": "host"})
	if releaseErr != nil {
		writeErr(w, 500, "冲突已重开但压制意图释放失败（前端不得报恢复待命）: "+releaseErr.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
