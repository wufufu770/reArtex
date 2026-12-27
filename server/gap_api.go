package server

// 覆盖缺口 REST（0.14.3 批次二 F4）：
//
//	GET  /api/tasks/{id}/gaps[&state=]        缺口清单
//	POST /api/tasks/{id}/gaps/{gid}/close     人工闭合（理由必填，写审计链）
//
// 计算面在调度器重扫轮（ComputeCoverageGaps，60s 水位），REST 只读账 + 人工闭合。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"github.com/Autumn-27/artex/db"
)

func (s *Server) registerGapRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tasks/{id}/gaps", s.gapList)
	mux.HandleFunc("POST /api/tasks/{id}/gaps/{gid}/close", s.gapClose)
}

// errSourceUnavailable 是 P2-10/P2-11 统一对外文案：底层 DB/文件系统错误只记
// 服务端日志，绝不回显表名、SQL 或路径给客户端。
const errSourceUnavailable = "数据源暂不可用"

// writeSourceErr 把底层错误记录在服务端日志，并向客户端返回固定 500 文案。
func writeSourceErr(w http.ResponseWriter, tag string, err error) {
	log.Printf("[%s] 底层数据源错误（不回显客户端）: %v", tag, err)
	writeErr(w, 500, errSourceUnavailable)
}

func (s *Server) gapList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "task id 非法")
		return
	}
	gaps, err := pg.ListCoverageGaps(taskID, r.URL.Query().Get("state"), 0)
	if err != nil {
		writeSourceErr(w, "gap", err)
		return
	}
	writeJSON(w, 200, map[string]any{"gaps": gaps, "total": len(gaps)})
}

func (s *Server) gapClose(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	// 路径 {id} 是请求的归属任务：缺口必须属于它，不能只凭 gid 跨任务闭合。
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "task id 非法")
		return
	}
	gid, err := strconv.ParseInt(r.PathValue("gid"), 10, 64)
	if err != nil || gid <= 0 {
		writeErr(w, 400, "gid 非法")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if req.Reason == "" {
		writeErr(w, 400, "闭合理由必填（写审计链）")
		return
	}
	if err := pg.EnsureGapSchema(); err != nil {
		writeSourceErr(w, "gap", err)
		return
	}
	var ownerTaskID int64
	if err := pg.QueryRowContext(r.Context(), `SELECT task_id FROM coverage_gaps WHERE id=$1`, gid).Scan(&ownerTaskID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, fmt.Sprintf("缺口 #%d 不存在", gid))
			return
		}
		writeSourceErr(w, "gap", err)
		return
	}
	if ownerTaskID != taskID {
		writeErr(w, 403, fmt.Sprintf("缺口 #%d 不属于任务 %d", gid, taskID))
		return
	}
	// 条件 UPDATE 把归属判据与状态机收尾并成一条原子语句，杜绝读后改 TOCTOU。
	res, err := pg.ExecContext(r.Context(), `UPDATE coverage_gaps SET state='closed', updated_at=now()
		WHERE id=$1 AND task_id=$2 AND state IN ('open','targeted')`, gid, taskID)
	if err != nil {
		writeSourceErr(w, "gap", err)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		writeSourceErr(w, "gap", err)
		return
	}
	if n == 0 {
		writeErr(w, 400, fmt.Sprintf("缺口 #%d 不存在或已闭合", gid))
		return
	}
	b, _ := json.Marshal(map[string]any{"gap_id": gid, "reason": req.Reason})
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "gap",
		Action:   "gap-close",
		Reason:   "gap=" + strconv.FormatInt(gid, 10) + " 人工闭合",
		Payload:  b,
		Source:   "coverage-gap",
	}); err != nil {
		log.Printf("[gap] 审计链写入失败（忽略）: %v", err)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
