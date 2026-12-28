package server

// 升级提议 REST 面（0.15.44 #12）：GET 列表（?status=pending）+ POST 裁决。
//
// 裁决语义（SoD：人工批准才建任务）：
//   - approve → 先原子 CAS 抢占 pending → 用提议 payload 确定性重放 spawnTaskCore
//     （与 spawn_task 工具同一套校验/建任务/绑会话/launch）→ 落 task_id、
//     响应 converted；
//   - reject → 状态 rejected。CAS：pending 才可裁决，重复裁决不二写。
//
// 抢占失败直接 409，不产生任何副作用；副作用（快照/建任务/落 task_id）失败
// 做补偿：清理已建任务并把提议退回 pending，错误明确返回——人工可修正参数
// 后由 LLM 重新提议或直接手建任务。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
)

// registerTaskEscalationRoutes 注册升级提议面（0.15.44）。
func (s *Server) registerTaskEscalationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/task-escalations", s.taskEscalationsList)
	mux.HandleFunc("POST /api/task-escalations/{id}/decide", s.taskEscalationDecide)
}

// taskEscalationsList GET /api/task-escalations?status=pending
func (s *Server) taskEscalationsList(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 500, "存储未就绪")
		return
	}
	items, err := s.m.pg.ListTaskEscalationProposals(r.URL.Query().Get("status"), 100)
	if err != nil {
		writeSourceErr(w, "escalation", err)
		return
	}
	writeJSON(w, 200, map[string]any{"proposals": items, "count": len(items)})
}

// taskEscalationDecide POST /api/task-escalations/{id}/decide
// body {"action":"approve"|"reject"}
func (s *Server) taskEscalationDecide(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 500, "存储未就绪")
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad id")
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (req.Action != "approve" && req.Action != "reject") {
		writeErr(w, 400, "action 必填（approve|reject）")
		return
	}
	p, err := s.m.pg.GetTaskEscalationProposal(id)
	if err != nil {
		writeSourceErr(w, "escalation", err)
		return
	}
	if p == nil {
		writeErr(w, 404, "提议不存在")
		return
	}
	if p.Status != "pending" {
		writeErr(w, 409, "提议已裁决（"+p.Status+"），不重复裁决")
		return
	}

	switch req.Action {
	case "reject":
		changed, err := s.m.pg.DecideTaskEscalationProposal(id, "rejected", "")
		if err != nil {
			writeSourceErr(w, "escalation", err)
			return
		}
		if !changed {
			writeErr(w, 409, "提议已被并发裁决")
			return
		}
		s.govRecord(p.TaskRef, "task_escalation_decide", "人工驳回升级提议 #"+strconv.FormatInt(id, 10))
		writeJSON(w, 200, map[string]any{"ok": true, "status": "rejected"})
	case "approve":
		var a spawnArgs
		if len(p.Payload) > 0 {
			if jerr := json.Unmarshal(p.Payload, &a); jerr != nil {
				log.Printf("[escalation] 提议 #%d 参数损坏: %v", id, jerr)
				writeErr(w, 500, "提议参数损坏")
				return
			}
		}
		if a.Description == "" {
			a.Description = p.Title
		}
		if a.Goal == "" {
			a.Goal = p.Goal
		}
		// B-1 / P1-14：人工批准是确定性 operator 路径，允许唯一企业快照确认；
		// 但 company_ids 仍不从提议载荷解码（模型不可指定企业范围），来源任务
		// 只取服务端固化在 payload 的 scope_source_task_ids 与提议挂靠任务。
		a.OperatorConfirm = true
		if len(p.Payload) > 0 {
			var scopePayload struct {
				ScopeSourceTaskIDs []int64 `json:"scope_source_task_ids"`
			}
			if jerr := json.Unmarshal(p.Payload, &scopePayload); jerr == nil {
				for _, sid := range scopePayload.ScopeSourceTaskIDs {
					if sid > 0 {
						a.SourceTaskIDs = append(a.SourceTaskIDs, strconv.FormatInt(sid, 10))
					}
				}
			}
		}
		if refID, rerr := strconv.ParseInt(strings.TrimSpace(p.TaskRef), 10, 64); rerr == nil && refID > 0 {
			a.SourceTaskIDs = append(a.SourceTaskIDs, strconv.FormatInt(refID, 10))
		}
		// P1-2：先原子 CAS 抢占审批权，再执行快照与 spawnTaskCore 副作用。
		// schema_selfloop.sql 的 status CHECK 仅允许
		// pending|approved|rejected|converted（无 converting 态），因此以
		// 「approved + task_id IS NULL」作为在途认领态；复用
		// DecideTaskEscalationProposal 的 UPDATE ... WHERE id=$1 AND status='pending'
		// 作为唯一抢占点：抢占失败直接 409，不拍快照、不建任务。
		claimed, err := s.m.pg.DecideTaskEscalationProposal(id, "approved", "")
		if err != nil {
			writeSourceErr(w, "escalation", err)
			return
		}
		if !claimed {
			writeErr(w, 409, "提议已被并发裁决")
			return
		}
		// decided_at 由上面的 CAS 原子写入，即本次认领时刻（P2-12 孤儿宽限窗口基准）。
		// 补偿：清理（若已建）任务并把认领态退回 pending，保留人工重审能力。
		revert := func(createdTaskID string) error {
			var errs []error
			if createdTaskID != "" {
				s.cancelTaskChat(createdTaskID, agent.AbortTaskDeleted)
				if _, derr := s.m.DeleteTask(createdTaskID, DeleteTaskOptions{}); derr != nil {
					errs = append(errs, fmt.Errorf("清理已建任务 %s 失败: %w", createdTaskID, derr))
				}
				if s.engine != nil {
					s.engine.StopTask(createdTaskID)
				}
			}
			if _, rerr := s.m.pg.Exec(`
UPDATE task_escalation_proposals
   SET status='pending', decided_at=NULL, task_id=NULL
 WHERE id=$1 AND status='approved' AND task_id IS NULL`, id); rerr != nil {
				errs = append(errs, fmt.Errorf("回退提议 #%d 至 pending 失败: %w", id, rerr))
			}
			return errors.Join(errs...)
		}

		// H-12（0.15.209）：交接前强制 pre_promote 快照——「无快照不交接」
		//（压缩与交接是不可逆操作，必须先有回退点）。存失败补偿回 pending，
		// 人工看到原因后可再批/驳回；p.SessionID=0 表示无来源会话，放行。
		if err := s.savePrePromoteSnapshot(p.SessionID); err != nil {
			if compErr := revert(""); compErr != nil {
				log.Printf("[escalation] 提议 #%d 快照失败 err=%v 补偿异常: %v", id, err, compErr)
				writeErr(w, 500, "交接前快照失败且补偿未完成（提议状态需人工核对，任务未建立）")
				return
			}
			log.Printf("[escalation] 提议 #%d 交接前快照失败（已退回待审）: %v", id, err)
			writeErr(w, 400, "交接前快照失败（提议保持待审）")
			return
		}
		t, err := s.spawnTaskCore(r.Context(), a)
		if err != nil {
			// 建任务失败 → 补偿回 pending（人工看到原因后可再批/驳回）。
			if compErr := revert(""); compErr != nil {
				log.Printf("[escalation] 提议 #%d 建任务失败 err=%v 补偿异常: %v", id, err, compErr)
				writeErr(w, 500, "批准执行失败且补偿未完成（提议状态需人工核对）")
				return
			}
			log.Printf("[escalation] 提议 #%d 建任务失败（已退回待审）: %v", id, err)
			writeErr(w, 400, "批准执行失败（提议保持待审）")
			return
		}
		// 副作用完成：只把 task_id 落回本次认领行（不再做状态 CAS）。
		tag, err := s.m.pg.Exec(`
UPDATE task_escalation_proposals
   SET task_id=$2
 WHERE id=$1 AND status='approved' AND task_id IS NULL`, id, t.ID)
		if err != nil {
			if compErr := revert(t.ID); compErr != nil {
				log.Printf("[escalation] 提议 #%d 任务 %s 落 task_id 失败 err=%v 补偿异常: %v", id, t.ID, err, compErr)
			} else {
				log.Printf("[escalation] 提议 #%d 任务 %s 落 task_id 失败（已清理并退回待审）: %v", id, t.ID, err)
			}
			writeErr(w, 500, "批准已建任务但落库失败，已尝试清理任务并退回待审")
			return
		}
		n, nerr := tag.RowsAffected()
		if nerr != nil || n == 0 {
			if compErr := revert(t.ID); compErr != nil {
				log.Printf("[escalation] 提议 #%d 任务 %s 落 task_id 影响行数异常 nerr=%v 补偿异常: %v", id, t.ID, nerr, compErr)
			}
			writeErr(w, 500, "批准已建任务但认领行已变化，已尝试清理任务并退回待审")
			return
		}
		s.govRecord(p.TaskRef, "task_escalation_decide",
			"人工批准升级提议 #"+strconv.FormatInt(id, 10)+" → 任务 "+t.ID)
		writeJSON(w, 200, map[string]any{"ok": true, "status": "converted", "task_id": t.ID})
	}
}
