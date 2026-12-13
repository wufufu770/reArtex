package server

// 删除审批的人工通道（任务包 reartex-agent-task-pack-v1 §7.5 / 卡 AUTO-25）。
//
// 三端点全部在 requireAuth 之内注册（server.go 路由块）：
//   - GET  /api/delete-approvals?status=pending  台账读取（默认 pending）；
//   - POST /api/delete-approvals/{id}/approve    人工批准（留痕操作人）；
//   - POST /api/delete-approvals/{id}/deny       人工驳回（理由必填）。
//
// 卡面「仅 human-interactive 人工 JWT 可写；agent/worker/MCP token 一律
// 403」的落法（差异登记）：本服务是单操作者 JWT 面（server/auth.go），全部
// /api/* 都在 requireAuth 后面，agent / worker / MCP token 结构上没有操作者
// JWT（无法签出/未入库），对写接口只能拿到 401/403——按结构等价落实，不新
// 建第二套 caller_kind 体系。
//
// 批准/驳回都落审计链（AppendAuditEvent，链是增值层、审计失败只记日志不回
// 滚业务写，与 bizDiffDecisionHandler 同款纪律）。审批仅对这一条 action
// digest 生效：批准不产生任何 allowlist，执行仍需宿主回放核销一次性凭证。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// deleteApprovalsRoutes 注册删除审批人工通道（在 requireAuth 之内）。
func (s *Server) deleteApprovalsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/delete-approvals", s.deleteApprovalsListHandler)
	mux.HandleFunc("POST /api/delete-approvals/{id}/approve", s.deleteApprovalApproveHandler)
	mux.HandleFunc("POST /api/delete-approvals/{id}/deny", s.deleteApprovalDenyHandler)
}

// deleteApprovalsListHandler 台账读取：?status=pending（默认）|approved|denied|
// expired|consumed|all。
func (s *Server) deleteApprovalsListHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = string(db.DeleteApprovalPending)
	}
	if status == "all" {
		status = ""
	}
	if status != "" && !db.ValidDeleteApprovalStatus(status) {
		writeErr(w, 400, "status 只接受 pending|approved|denied|expired|consumed|all")
		return
	}
	rows, err := pg.ListDeleteApprovals(r.Context(), status)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rows == nil {
		rows = []*db.DeleteApproval{}
	}
	writeJSON(w, 200, map[string]any{"approvals": rows})
}

// deleteApprovalApproveHandler 人工批准一条 pending 审批。
func (s *Server) deleteApprovalApproveHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, 400, "审批 id 缺失")
		return
	}
	if err := pg.ApproveDelete(r.Context(), id, "operator"); err != nil {
		// AUTO-46：过期单批准不成立——原子翻面（幂等）并通知；只有本次翻面
		// 成功才播报，与后台扫描器并发时同一条单只通知一次。
		if errors.Is(err, db.ErrDeleteApprovalExpired) {
			s.expireAndNotifyDeleteApproval(pg, id, "approve")
			writeErr(w, 409, err.Error())
			return
		}
		writeErr(w, deleteApprovalErrStatus(err), err.Error())
		return
	}
	b, _ := json.Marshal(map[string]any{"approval_id": id, "status": "approved"})
	// 审计失败只记日志（链是增值层不回滚业务写）。
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "delete_approval",
		Action:   "delete_approval.approved",
		Payload:  b,
	}); err != nil {
		log.Printf("[delete-approval] 审计写失败（不回滚裁决）: %v", err)
	}
	writeJSON(w, 200, map[string]any{"approval_id": id, "status": "approved"})
}

// deleteApprovalDenyHandler 人工驳回一条 pending 审批（理由必填，留痕纪律）。
func (s *Server) deleteApprovalDenyHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, 400, "审批 id 缺失")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "请求体非法")
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeErr(w, 400, "reason 为必填：驳回必须可追溯")
		return
	}
	if err := pg.DenyDelete(r.Context(), id, "operator", strings.TrimSpace(req.Reason)); err != nil {
		writeErr(w, deleteApprovalErrStatus(err), err.Error())
		return
	}
	b, _ := json.Marshal(map[string]any{"approval_id": id, "status": "denied", "reason": req.Reason})
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "delete_approval",
		Action:   "delete_approval.denied",
		Reason:   req.Reason,
		Payload:  b,
	}); err != nil {
		log.Printf("[delete-approval] 审计写失败（不回滚裁决）: %v", err)
	}
	// AUTO-26（卡面 7.6）：用户拒绝后 agent 收到 DELETE_DENIED——经任务会话镜像
	// 播报（worker 每轮读会话历史即收到），继续其他非删除工作并在报告中标注
	// 删除未执行。best-effort：任务不在册/播报失败只记日志，不影响裁决落账。
	s.notifyDeleteDenied(pg, id, strings.TrimSpace(req.Reason))
	writeJSON(w, 200, map[string]any{"approval_id": id, "status": "denied"})
}

// notifyDeleteDenied 把 DELETE_DENIED 播报到审批所属任务的会话镜像（AUTO-26）。
func (s *Server) notifyDeleteDenied(pg *db.DB, id, reason string) {
	row, err := pg.DeleteApprovalByID(context.Background(), id)
	if err != nil {
		log.Printf("[delete-approval] DELETE_DENIED 通知读审批失败（#%s）: %v", id, err)
		return
	}
	if row == nil {
		return
	}
	t, ok := s.m.Task(strconv.FormatInt(row.TaskID, 10))
	if !ok || t == nil {
		return // 任务不在册（已删除）：会话镜像无从播报，审计链已留痕
	}
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("DELETE_DENIED：删除审批 #%s（%s → %s）被操作者拒绝（理由：%s）。删除未执行；请继续其他非删除工作，并在报告中标注该删除未执行。同一删除如再次申请将重新进入审批（一次一议），请勿盲目重试。", id, row.ToolName, deleteApprovalTargets(row), reason)})
}

// deleteApprovalTargets 是播报里的目标清单（空清单退回工具名）。
func deleteApprovalTargets(row *db.DeleteApproval) string {
	targets := strings.Join(row.TargetRefs, ", ")
	if targets == "" {
		return row.ToolName
	}
	return targets
}

// expireAndNotifyDeleteApproval 原子翻面一条已过期的 pending 审批并通知
// （AUTO-46）。**翻面与通知绑定**：只有「本次调用翻面成功」才播报——后台扫描
// 器与批准路径并发时同一条单只会被一方翻面，通知因此恰好一次；翻面失败只记
// 日志（下一轮扫描会兜住），不 panic、不静默。
func (s *Server) expireAndNotifyDeleteApproval(pg *db.DB, id, trigger string) {
	flipped, err := pg.ExpireDeleteApprovalIfDue(context.Background(), id)
	if err != nil {
		log.Printf("[delete-approval] 过期翻面失败（#%s，%s 触发）: %v", id, trigger, err)
		return
	}
	if !flipped {
		return // 已被扫描器翻面并通知过；本路径不重复播报
	}
	row, err := pg.DeleteApprovalByID(context.Background(), id)
	if err != nil || row == nil {
		log.Printf("[delete-approval] DELETE_EXPIRED 通知读审批失败（#%s）: %v", id, err)
		return
	}
	s.announceDeleteApprovalExpired(pg, row, trigger)
}

// announceDeleteApprovalExpired 对一条**本次翻面成功**的审批落审计链并播报
// （AUTO-46）。扫描器与批准路径共用这一处，两条路径的通知面完全一致。
func (s *Server) announceDeleteApprovalExpired(pg *db.DB, row *db.DeleteApproval, trigger string) {
	// 审计链（增值层，失败只记日志不回滚翻面）。
	b, _ := json.Marshal(map[string]any{"approval_id": row.ID, "status": "expired", "trigger": trigger})
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "system",
		ToolName: "delete_approval",
		Action:   "delete_approval.expired",
		Reason:   "审批已过期（未裁决）",
		Payload:  b,
	}); err != nil {
		log.Printf("[delete-approval] 过期审计写失败（不回滚翻面）: %v", err)
	}
	s.notifyDeleteExpired(row)
}

// notifyDeleteExpired 把 DELETE_EXPIRED 播报到审批所属任务的会话镜像：worker
// 每轮读会话历史即收到（Agent 面），同一活动流也是 UI 的可见面。与 DELETE_DENIED
// **分开**：过期是「无人裁决、自动作废」，不是操作者拒绝——事件类型与措辞都不同，
// agent 据此知道该删除没有被否决、只是需要重新申请。
func (s *Server) notifyDeleteExpired(row *db.DeleteApproval) {
	if s == nil || s.m == nil || row == nil {
		return
	}
	t, ok := s.m.Task(strconv.FormatInt(row.TaskID, 10))
	if !ok || t == nil {
		return // 任务不在册（已删除）：会话镜像无从播报，审计链已留痕
	}
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("DELETE_EXPIRED：删除审批 #%s（%s → %s）已过期作废（无人裁决，不是被拒绝）。删除未执行；请继续其他非删除工作，并在报告中标注该删除未执行。如仍需删除请重新申请（一次一议，新单重新进入审批）。", row.ID, row.ToolName, deleteApprovalTargets(row))})
}

// deleteApprovalErrStatus 业务失败（凭证无效/不在待审态）→ 409；其余 → 500。
func deleteApprovalErrStatus(err error) int {
	if err != nil && strings.Contains(err.Error(), "凭证无效") {
		return 409
	}
	return 500
}
