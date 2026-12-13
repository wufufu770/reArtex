package server

// 宿主回放执行器骨架（AUTO-57 / 0.18.28）。
//
// 缺口：AUTO-49 把批准与执行拆开（批准 API 只把单推到 queued），执行腿
// （queued → executing → consumed/failed）此前没有任何实现。本文件交付**骨架 +
// 合同**：认领 → 读回放凭证 → 注入请求级凭证 → 调用 invoker 接缝 → 按台账落账。
//
// ── 本卡刻意不交付的东西（红线）─────────────────────────────────────────
//   * **不造 invoker**：宿主侧不存在「走统一工具安全链发起一次工具调用」的可靠
//     入口（调用侧 execOne 是未导出类型的方法；agent.ExecuteBatch 会整批拒绝顶层
//     字符串 command，且其 ToolContext 不带 Env——生产 Bash 靠 BashEnv: proxyEnv(...)
//     做出网治理，缺 Env 等于那一次删除不经 NetGuard）。**不造任何旁路**。
//     invoker 接缝未装配时本执行器**拒绝认领**：不触库、不消耗审批、不刷通知、
//     不改变生产行为。
//   * **不接生产启动接线**（不改 server/server.go）：没有任何生产代码构造本执行器。
//   * **不实现「批准后唤醒/恢复原任务」**：只通知结果（超出 M1）。
//
// ── 状态与核销口径 ──────────────────────────────────────────────────────
//   * 认领：db.ClaimDeleteApprovalForExecution（queued 且未过期 → executing，单条
//     原子条件更新；并发/重复触发只有一方成功）。
//   * 核销仍**只**发生在闸门回放路径里（db.ConsumeDeleteApproval，前置状态
//     executing）：执行器自己**不核销**、不改状态绕过闸门。
//   * 落账判据（防旁路）：只有台账被闸门翻成 consumed 才算执行成功；invoker 返回
//     后台账仍是 executing ⇒ 一律按「未核销」落 failed + 审计 execution_unverified。
//   * 凭证不可用（不存在/已销毁/过期/主密钥不可用/解不开）→ failed + 通知，
//     **不执行、不降级**；闸门第 1 段或许可拒绝（凭证未被消耗）→ failed + 通知
//     （终态不重试，凭证随 executing → failed 同语句销毁，杜绝二次使用）。
//
// ── 滞留口径（不新增列、不动 schema 接线）───────────────────────────────
//   queued 到期 → expired（+ 凭证销毁 + DELETE_EXPIRED 通知）；executing 滞留
//   （执行器崩溃）到期前**不自动处置**（无 claimed_at 列），到期后 → failed + 通知。
//   SweepStranded 提供这两条，**本卡不把它接进 RunDeleteApprovalSweeper**（该文件
//   不在本卡允许清单内，且属生产启动接线）。
//
// ── 保密纪律 ────────────────────────────────────────────────────────────
//   原始入参（明文）只在「读凭证 → 交给 invoker」这一段存活；**不进日志、不进审计
//   payload、不进错误信息、不进通知**。通知只用工具名与台账目标引用。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// deleteApprovalStrandedBatch 是滞留处置的单轮水位（与过期扫描同量级）。
const deleteApprovalStrandedBatch = 200

// ErrDeleteApprovalInvokerNotWired 标记「宿主工具调用入口（invoker 接缝）未装配」。
// 执行器据此**拒绝认领**：不触库、不消耗审批、不刷通知、不改变生产行为。
var ErrDeleteApprovalInvokerNotWired = errors.New(
	"宿主工具调用入口（invoker 接缝）未装配：拒绝认领，不消耗审批、不刷通知")

// ErrDeleteApprovalGateNotInstalled 标记「删除闸未装配」。没有闸就没有核销凭证的
// 消费者，回放会绕过审批面 ⇒ fail-closed 拒绝认领。
var ErrDeleteApprovalGateNotInstalled = errors.New(
	"删除闸（ActionGate）未装配：拒绝认领（回放必须经闸门核销）")

// ErrDeleteApprovalReplayRefused 是 invoker 侧「闸门/当前许可拒绝」的标记：凭证
// **未被消耗**（AUTO-48 第 1 段不消耗凭证）。执行器据此落 failed + 通知。
var ErrDeleteApprovalReplayRefused = errors.New("回放被闸门或当前执行许可拒绝（凭证未被消耗）")

// DeleteApprovalInvoker 是**宿主工具调用接缝**：用注入了一次性回放凭证的 ctx、
// 台账行与**原始入参**发起那一次工具调用。
//
// 合同（实现方必须满足，本卡不实现）：
//   - 必须走统一工具安全链（enforceToolPolicy → ActionGate → guardPanic → SoD
//     executor → 真实工具），**不得**直调底层工具、不得另起旁路；
//   - 必须带上与生产一致的运行面：per-task ToolSet、任务 guard hooks + SoD 链、
//     WorkingDir、proxyEnv/BashEnv（**漏 BashEnv ⇒ 绕 NetGuard**）、ToolResolve 后的
//     工具面、deferred unlock、RunInfo/AgentKey/受管 scope；
//   - 不得把原始入参写进日志/审计/错误信息；
//   - 闸门拒绝时返回包住 ErrDeleteApprovalReplayRefused 的错误。
//
// 该接缝的**宿主入口本身**尚未存在，登记为 AUTO-58（待主控派卡，不在 M1 范围）。
type DeleteApprovalInvoker interface {
	InvokeDeleteApprovalReplay(ctx context.Context, approval *db.DeleteApproval, raw json.RawMessage) error
}

// DeleteApprovalExecutor 是宿主回放执行器骨架。生产未接线：没有任何生产代码构造它。
type DeleteApprovalExecutor struct {
	// S 是宿主（通知面与审计面经它取）。nil 时通知 best-effort 静默跳过。
	S *Server
	// Invoker 是宿主工具调用接缝。**nil ⇒ 拒绝认领**（不消耗审批、不刷通知）。
	Invoker DeleteApprovalInvoker
}

// pg 取数据库句柄（未装配返回 nil）。
func (e *DeleteApprovalExecutor) pg() *db.DB {
	if e == nil || e.S == nil || e.S.m == nil {
		return nil
	}
	return e.S.m.pg
}

// Execute 执行一条已入队的审批：认领 → 读凭证 → 注入请求级凭证 → 调用 invoker →
// 按台账落账。
//
// 返回 nil 只在「台账被闸门翻成 consumed」时成立；其余一律返回错误且台账落 failed
// （凭证不可用 / 闸门拒绝 / 落账未核销）或保持原状（认领被拒：重复触发、非 queued、
// 过期——那些不是本执行器的失败，不改台账、不通知）。
func (e *DeleteApprovalExecutor) Execute(ctx context.Context, id string) error {
	pg := e.pg()
	if pg == nil {
		return errors.New("回放执行器未装配数据库（fail-closed）")
	}
	// invoker 未装配：**拒绝认领**——不触库、不消耗审批、不刷通知、不改变生产行为。
	if e.Invoker == nil {
		return ErrDeleteApprovalInvokerNotWired
	}
	if !agent.ActionGateInstalled() {
		return ErrDeleteApprovalGateNotInstalled
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// ① 认领（queued 且未过期 → executing；并发/重复触发只有一方成功）。
	row, err := pg.ClaimDeleteApprovalForExecution(ctx, id)
	if err != nil {
		// 认领被拒不是执行失败：台账不动、不通知，只留一条审计痕（重复触发可回放）。
		e.audit(pg, "delete_approval.claim_rejected", id, map[string]any{
			"approval_id": id,
			"reason":      claimRejectReason(err),
		})
		log.Printf("[delete-approval] 认领被拒（#%s，不改台账）: %v", id, err)
		return err
	}
	e.audit(pg, "delete_approval.execution_started", row.ID, map[string]any{
		"approval_id": row.ID,
		"task_id":     row.TaskID,
		"tool_name":   row.ToolName,
		"status":      string(db.DeleteApprovalExecuting),
	})

	// ② 读回放凭证（明文原始入参）。不可用即 fail-closed：failed + 通知，**不执行**。
	raw, err := pg.DeleteApprovalReplayCredential(ctx, row.ID)
	if err != nil {
		return e.fail(pg, row, "credential_unavailable", err)
	}

	// ③ 注入请求级一次性凭证（键类型未导出，agent 输入无权伪造）。
	replayCtx, ok := agent.BeginActionGateReplay(ctx, row.ID)
	if !ok {
		return e.fail(pg, row, "replay_credential_rejected",
			errors.New("回放凭证注入被拒（空 id 或本请求链上已有未取走的凭证）"))
	}

	// ④ 调用 invoker 接缝。原始入参只在这一段存活，交给 invoker 后本函数不再持有。
	invokeErr := e.Invoker.InvokeDeleteApprovalReplay(replayCtx, row, raw)
	raw = nil

	// ⑤ 落账判据：只有台账被闸门翻成 consumed 才算执行成功。
	after, gerr := pg.DeleteApprovalByID(ctx, row.ID)
	if gerr != nil {
		return e.fail(pg, row, "ledger_unreadable", gerr)
	}
	if after != nil && after.Status == string(db.DeleteApprovalConsumed) {
		e.audit(pg, "delete_approval.execution_consumed", row.ID, map[string]any{
			"approval_id": row.ID,
			"task_id":     row.TaskID,
			"tool_name":   row.ToolName,
			"status":      string(db.DeleteApprovalConsumed),
		})
		e.notify(row, fmt.Sprintf(
			"DELETE_EXECUTED：删除审批 #%s（%s → %s）已由宿主回放执行器完成——闸门重跑当前许可并核销一次性凭证后放行。",
			row.ID, row.ToolName, deleteApprovalTargets(row)))
		return nil
	}
	// 台账仍是 executing ⇒ 未核销：一律 failed + execution_unverified。
	reason := "not_consumed"
	if invokeErr != nil && errors.Is(invokeErr, ErrDeleteApprovalReplayRefused) {
		reason = "gate_refused"
	}
	return e.fail(pg, row, reason, invokeErr)
}

// fail 把一条已被本执行器认领的单落 failed（终态、不重试，凭证随翻面同语句销毁），
// 落审计（含 execution_unverified 落账判据）并通知 Agent 与 UI。
func (e *DeleteApprovalExecutor) fail(pg *db.DB, row *db.DeleteApproval, reason string, cause error) error {
	_, terr := pg.TransitionDeleteApproval(context.Background(), row.ID,
		db.DeleteApprovalExecuting, db.DeleteApprovalFailed)
	if terr != nil {
		// 落不了 failed（并发下已被别处处置/已是终态）：如实记日志，不掩盖。
		log.Printf("[delete-approval] 执行失败后落 failed 失败（#%s）: %v", row.ID, terr)
	}
	payload := map[string]any{
		"approval_id": row.ID,
		"task_id":     row.TaskID,
		"tool_name":   row.ToolName,
		"status":      string(db.DeleteApprovalFailed),
		"reason":      reason,
	}
	e.audit(pg, "delete_approval.execution_failed", row.ID, payload)
	// 落账判据留痕：台账没有被闸门翻成 consumed ⇒ 本次调用**未核销**。
	e.audit(pg, "delete_approval.execution_unverified", row.ID, payload)
	e.notify(row, fmt.Sprintf(
		"DELETE_FAILED：删除审批 #%s（%s → %s）执行失败（%s），**未核销、工具未被放行**；该单已终结不重试，如仍需删除请重新申请（一次一议）。",
		row.ID, row.ToolName, deleteApprovalTargets(row), reason))
	if cause != nil {
		return fmt.Errorf("回放执行失败（%s）: %w", reason, cause)
	}
	return fmt.Errorf("回放执行失败（%s）", reason)
}

// SweepStranded 处置滞留单（**本卡不接进生产扫描循环**）：
// queued 到期 → expired（+ 凭证销毁 + DELETE_EXPIRED 通知，沿用 AUTO-46 通知面）；
// executing 到期 → failed（+ 凭证销毁 + 通知）。到期前的一律不碰。
func (e *DeleteApprovalExecutor) SweepStranded(ctx context.Context) error {
	pg := e.pg()
	if pg == nil {
		return errors.New("回放执行器未装配数据库（fail-closed）")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	expired, err := pg.ExpireQueuedDeleteApprovals(ctx, now, deleteApprovalStrandedBatch)
	if err != nil {
		return fmt.Errorf("处置滞留 queued: %w", err)
	}
	for _, row := range expired {
		if e.S != nil {
			e.S.announceDeleteApprovalExpired(pg, row, "stranded-queued")
		}
	}
	failed, err := pg.FailStrandedExecutingDeleteApprovals(ctx, now, deleteApprovalStrandedBatch)
	if err != nil {
		return fmt.Errorf("处置滞留 executing: %w", err)
	}
	for _, row := range failed {
		e.audit(pg, "delete_approval.execution_stranded_failed", row.ID, map[string]any{
			"approval_id": row.ID,
			"task_id":     row.TaskID,
			"tool_name":   row.ToolName,
			"status":      string(db.DeleteApprovalFailed),
			"reason":      "executing_stranded_expired",
		})
		e.notify(row, fmt.Sprintf(
			"DELETE_FAILED：删除审批 #%s（%s → %s）在执行中滞留至到期，已作废（闸门从未核销，工具确定未被调用）；该单已终结不重试，如仍需删除请重新申请（一次一议）。",
			row.ID, row.ToolName, deleteApprovalTargets(row)))
	}
	return nil
}

// audit 落审计链（增值层：失败只记日志，不回滚业务写）。payload 只含 id/任务/工具名/
// 状态/原因枚举——**绝不含原始入参或密文**。
func (e *DeleteApprovalExecutor) audit(pg *db.DB, action, approvalID string, payload map[string]any) {
	b, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[delete-approval] 审计 payload 序列化失败（action=%s）: %v", action, err)
		return
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "system",
		ToolName: "delete_approval",
		Action:   action,
		Payload:  b,
	}); err != nil {
		log.Printf("[delete-approval] 审计写失败（不回滚业务写，action=%s #%s）: %v", action, approvalID, err)
	}
}

// notify 把结果播报到审批所属任务的会话镜像（Agent 面）与活动流（UI 面）。
// best-effort：任务不在册/播报失败只记日志，不影响落账。措辞不含原始入参。
func (e *DeleteApprovalExecutor) notify(row *db.DeleteApproval, summary string) {
	if e == nil || e.S == nil || e.S.m == nil || row == nil {
		return
	}
	t, ok := e.S.m.Task(strconv.FormatInt(row.TaskID, 10))
	if !ok || t == nil {
		return // 任务不在册：审计链已留痕
	}
	e.S.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
}

// claimRejectReason 把认领被拒的原因折成封闭枚举（不进错误文案细节）。
func claimRejectReason(err error) string {
	switch {
	case errors.Is(err, db.ErrDeleteApprovalExpired):
		return "expired"
	case errors.Is(err, db.ErrDeleteApprovalInvalid):
		return "state_mismatch"
	default:
		return "error"
	}
}
