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
	"encoding/json"
	"io"
	"log"
	"net/http"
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
	writeJSON(w, 200, map[string]any{"approval_id": id, "status": "denied"})
}

// deleteApprovalErrStatus 业务失败（凭证无效/不在待审态）→ 409；其余 → 500。
func deleteApprovalErrStatus(err error) int {
	if err != nil && strings.Contains(err.Error(), "凭证无效") {
		return 409
	}
	return 500
}
