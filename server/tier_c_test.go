package server

// Tier C 升级流测试（D-11-W4，0.15.152）。卡面四路径：升级→暂停→批准恢复 /
// 拒绝保持 / 超时 deny / 双响应单生效。夹具复用 exception_center_test.go 的
// exceptionCenterFixture（共享派生库 + 每用例自建任务按 ExpID 隔离）。
//
// 纪律钉子：升级单 = cannot_judge_safely 异常（exception id 即 escalation_id）；
// 先响应锁 = ResolveException 的 DB 原子 CAS；超时 deny = D-12-W2 既有
// SweepTimeouts（reject_action 默认处置——不是放行）；授权消费一次即失效。

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	ap "github.com/Autumn-27/artex/internal/actionpolicy"
)

// tierCTestRec 构造一次 Tier C 分流的留痕记录（Decide 的 C 分支产物形态）。
func tierCTestRec(taskID string) TierGuardAudit {
	return TierGuardAudit{TS: time.Now().Unix(), TaskID: taskID, ToolKey: "Bash",
		VerdictTier: "3", Category: "state_change", Tier: "C", Decision: "deny",
		Reason: "Tier C 需人工升级裁决，动作按 fail-closed 拒绝（测试注入）"}
}

// tierCOpenEscalation 取任务的在办升级单（无则 nil）。
func tierCOpenEscalation(t *testing.T, f *exceptionCenterFixture) *db.Exception {
	t.Helper()
	open, err := f.pg.OpenByTask(f.task.ExpID)
	if err != nil {
		t.Fatalf("OpenByTask: %v", err)
	}
	for i := range open {
		if open[i].Kind == db.ExceptionCannotJudgeSafely {
			return &open[i]
		}
	}
	return nil
}

// tierCAuditCount 按 (action, payload 的 exception_id) 数审计行。
func tierCAuditCount(t *testing.T, f *exceptionCenterFixture, action string, escID int64) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM audit_events
		  WHERE action=$1 AND payload::jsonb->>'exception_id'=$2`,
		action, strconv.FormatInt(escID, 10),
	).Scan(&n); err != nil {
		t.Fatalf("审计计数 %s: %v", action, err)
	}
	return n
}

// ── 路径①：拒绝→立案记录→审计（AUTO-30：记录不停世界，含 open 去重）──────────

func TestTierCEscalateRecordsAndContinues(t *testing.T) {
	f := newExceptionCenterFixture(t, "记录立案", "Tier C 记录流")
	e := f.server.engine

	blocked, msg := e.tierCEscalate(f.task, "Bash", tierCTestRec(f.task.ID))
	if !blocked {
		t.Fatal("Tier C 动作必须拒绝")
	}
	if !strings.Contains(msg, "平台管控") || !strings.Contains(msg, "记录 #") {
		t.Fatalf("拒绝回执应保留平台管控框架并引用记录编号，实际 %q", msg)
	}
	if !strings.Contains(msg, "换一条安全路径") {
		t.Fatalf("AUTO-30 回执应引导换安全路径（任务继续），实际 %q", msg)
	}
	ex := tierCOpenEscalation(t, f)
	if ex == nil {
		t.Fatal("记录单应已立案（cannot_judge_safely）")
	}
	if ex.Status != db.ExceptionStatusOpen || ex.RaisedBy != "system" {
		t.Fatalf("记录单应为 system 来源的 open 卡: %+v", ex)
	}
	var payload map[string]any
	if err := json.Unmarshal(ex.Payload, &payload); err != nil {
		t.Fatalf("记录单 payload 应是合法 JSON: %v", err)
	}
	if payload["tool_key"] != "Bash" || payload["task_id"] != f.task.ID {
		t.Fatalf("记录单 payload 应绑定 task/tool: %v", payload)
	}
	// AUTO-30：记录不是停世界——任务绝不因立案被暂停（继续其他分支）。
	if e.IsPaused(f.task.ID) {
		t.Fatal("记录流不得暂停任务（AUTO-30：其余任务继续）")
	}
	if tierCAuditCount(t, f, "tier_c.escalated", ex.ID) != 1 {
		t.Fatal("立案应审计恰好一条（tier_c.escalated，payload 带 exception_id）")
	}
	// 会话播报（Web UI 广播面）：活动流里能找到记录单引用与自动恢复标记。
	var acts int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM activity WHERE exploration_id=$1 AND summary LIKE $2`,
		f.task.ExpID, "%【自动恢复】%记录 #"+strconv.FormatInt(ex.ID, 10)+"%",
	).Scan(&acts); err != nil {
		t.Fatalf("活动流查询: %v", err)
	}
	if acts == 0 {
		t.Fatal("记录应播报到任务活动流（记录单引用可见）")
	}

	// 去重：在办单未裁决时再次触发 Tier C → 照拒但不堆卡（同一单被引用）。
	blocked2, msg2 := e.tierCEscalate(f.task, "Write", tierCTestRec(f.task.ID))
	if !blocked2 {
		t.Fatal("去重路径同样必须拒绝")
	}
	ex2 := tierCOpenEscalation(t, f)
	if ex2 == nil || ex2.ID != ex.ID {
		t.Fatalf("在办记录单不得重复立案: %d vs %d", ex2.ID, ex.ID)
	}
	if !strings.Contains(msg2, "记录 #"+strconv.FormatInt(ex.ID, 10)) {
		t.Fatalf("去重拒绝回执应引用同一记录单，实际 %q", msg2)
	}
}

// ── 路径②：批准恢复 + 一次性授权消费一次即失效 ──────────────────────────────

func TestTierCApproveResumesWithGrant(t *testing.T) {
	f := newExceptionCenterFixture(t, "批准恢复", "一次性授权")
	e := f.server.engine
	e.tierCEscalate(f.task, "Bash", tierCTestRec(f.task.ID))
	ex := tierCOpenEscalation(t, f)

	if err := e.RespondTierCEscalation(ex.ID, true, "alice"); err != nil {
		t.Fatalf("批准响应: %v", err)
	}
	// AUTO-30：记录流从不停世界——批准只是下发授权，任务照常（未暂停过）。
	if e.IsPaused(f.task.ID) {
		t.Fatal("记录流不得暂停任务（批准只下发一次性授权）")
	}
	// 升级单落终态：approve: 前缀 + resolved_by 三件套。
	got, err := f.pg.ExceptionByID(ex.ID)
	if err != nil || got == nil {
		t.Fatalf("读回升级单: %+v err=%v", got, err)
	}
	if got.Status != db.ExceptionStatusResolved || !strings.HasPrefix(got.Resolution, "approve:") {
		t.Fatalf("批准应 resolved 且 resolution 带 approve: 前缀: %+v", got)
	}
	if got.ResolvedBy != "alice" || !got.ResolvedAt.Valid {
		t.Fatalf("响应应留人留痕: %+v", got)
	}
	// 一次性授权：消费一次放行，再查即失效。
	if !e.tierCGgrantConsume(f.task, "Bash") {
		t.Fatal("批准应下发 (task, tool) 一次性授权")
	}
	if e.tierCGgrantConsume(f.task, "Bash") {
		t.Fatal("授权消费一次即失效，不得重复放行")
	}
	if tierCAuditCount(t, f, "tier_c.grant_used", ex.ID) != 1 {
		t.Fatal("授权消费应审计一条（放行也留痕）")
	}
	// 响应审计：exception.resolved 恰好一条，Actor=alice。
	if n := tierCAuditCount(t, f, "exception.resolved", ex.ID); n != 1 {
		t.Fatalf("响应应审计恰好一条，实际 %d", n)
	}
}

// ── 路径③：拒绝保持暂停 ─────────────────────────────────────────────────────

func TestTierCDenyKeepsPaused(t *testing.T) {
	f := newExceptionCenterFixture(t, "拒绝保持", "人工拒绝升级动作")
	e := f.server.engine
	e.tierCEscalate(f.task, "Bash", tierCTestRec(f.task.ID))
	ex := tierCOpenEscalation(t, f)

	if err := e.RespondTierCEscalation(ex.ID, false, "bob"); err != nil {
		t.Fatalf("拒绝响应: %v", err)
	}
	// AUTO-30：任务照常运行（记录流不停世界）；拒绝复核只是落终态+不下发授权。
	if e.IsPaused(f.task.ID) {
		t.Fatal("拒绝复核不得暂停任务（任务照常运行）")
	}
	got, _ := f.pg.ExceptionByID(ex.ID)
	if got.Status != db.ExceptionStatusResolved || !strings.HasPrefix(got.Resolution, "deny:") {
		t.Fatalf("拒绝应 resolved 且 resolution 带 deny: 前缀: %+v", got)
	}
	// 拒绝不下发授权。
	if e.tierCGgrantConsume(f.task, "Bash") {
		t.Fatal("拒绝不得下发一次性授权")
	}
}

// ── 路径④：超时自动恢复（AUTO-30 sweep：deny_continue——动作维持拒绝不是放行）──

func TestTierCTimeoutDenies(t *testing.T) {
	f := newExceptionCenterFixture(t, "超时自动恢复", "记录超时按 deny_continue 自动处置")
	e := f.server.engine
	e.tierCEscalate(f.task, "Bash", tierCTestRec(f.task.ID))
	ex := tierCOpenEscalation(t, f)
	f.backdate(t, ex.ID)

	if err := f.newTestCenter().SweepTimeouts(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	got, _ := f.pg.ExceptionByID(ex.ID)
	if got.Status != db.ExceptionStatusResolved ||
		!strings.Contains(got.Resolution, "auto-recovery:deny_continue") {
		t.Fatalf("超时应按 auto-recovery:deny_continue 自动恢复（deny 语义）: %+v", got)
	}
	// 任务不被暂停（AUTO-30：动作维持拒绝、任务继续其他分支）——绝不是放行，
	// 动作本身仍被守卫面拒绝。
	live, ok := f.server.m.Task(f.task.ID)
	if !ok || live.lifecycleSnapshot().Paused {
		t.Fatal("超时自动恢复不得暂停任务（deny_continue=继续其他分支）")
	}
	if n := tierCAuditCount(t, f, "exception.resolved", ex.ID); n != 1 {
		t.Fatalf("自动恢复处置应审计恰好一条，实际 %d", n)
	}
}

// ── 路径⑤：双响应单生效（先响应锁）+ 非升级单拒响应 ─────────────────────────

func TestTierCDoubleRespondSingleEffect(t *testing.T) {
	f := newExceptionCenterFixture(t, "先响应锁", "第一个响应者裁决")
	e := f.server.engine
	e.tierCEscalate(f.task, "Bash", tierCTestRec(f.task.ID))
	ex := tierCOpenEscalation(t, f)

	if err := e.RespondTierCEscalation(ex.ID, true, "carol"); err != nil {
		t.Fatalf("第一响应: %v", err)
	}
	// 第二响应（无论 approve/deny）必须拿「已终态」错误——不产生第二次裁决。
	if err := e.RespondTierCEscalation(ex.ID, false, "dave"); err == nil ||
		!strings.Contains(err.Error(), "终态") {
		t.Fatalf("锁竞争失败必须报错且明示已终态，实际 %v", err)
	}
	got, _ := f.pg.ExceptionByID(ex.ID)
	if got.ResolvedBy != "carol" || !strings.HasPrefix(got.Resolution, "approve:") {
		t.Fatalf("生效的必须是第一个响应者的裁决: %+v", got)
	}
	if n := tierCAuditCount(t, f, "exception.resolved", ex.ID); n != 1 {
		t.Fatalf("双响应只能产生一条生效审计，实际 %d", n)
	}
	if e.IsPaused(f.task.ID) {
		t.Fatal("记录流不得暂停任务（批准只下发授权，不受第二响应影响）")
	}

	// 非升级单（其他 kind）不得走升级响应通道。
	budgetID := f.raise(t, db.ExceptionBudgetExhausted)
	if err := e.RespondTierCEscalation(budgetID, true, "eve"); err == nil ||
		!strings.Contains(err.Error(), "不是升级单") {
		t.Fatalf("非 cannot_judge_safely 异常必须拒绝响应，实际 %v", err)
	}
	// 参数面：不存在的单 / 空 responder。
	if err := e.RespondTierCEscalation(999999, true, "frank"); err == nil {
		t.Fatal("不存在的升级单必须报错")
	}
	if err := e.RespondTierCEscalation(ex.ID, true, ""); err == nil {
		t.Fatal("空 responder 必须报错（响应必须留人）")
	}
}

// ============================================================================
// AUTO-29（0.17.32）：Tier C 语义处置——不再为高 Tier 一律创建人工审批
// ============================================================================

// tierCDispRec 构造一次 C 分流的底稿留痕（处置面在此基础上定稿）。
func tierCDispRec(category string) TierGuardAudit {
	return TierGuardAudit{TS: time.Now().Unix(), ToolKey: "Bash",
		VerdictTier: "3", Category: category, Tier: "C", Decision: "deny",
		Reason: "Tier C 需人工升级裁决，动作按 fail-closed 拒绝（底稿）"}
}

// TestTierCDispositionRouting 钉住三路分流（卡面 8.2 D-11 改造）：
// ① 越 scope / 未授权目标直接拒绝（不立案不暂停不产生人工放行入口），且 scope
//
//	优先于删除路由（越 scope 的删除同样直拒——审批只在有效 scope 内有意义）；
//
// ② 删除语义放行进管道（blocked=false + passthrough 留痕），由 ActionGate 转
//
//	DeleteApproval——含 adjudication 类别（无法安全判定 ≠ 不能识别删除）与
//	元数据声明的专用删除工具；闸未装配时 fail-closed 拒绝；
//
// ③ 其余（unlisted 等）保留既有记录流（立案记录，AUTO-30 起不停世界）。
func TestTierCDispositionRouting(t *testing.T) {
	f := newExceptionCenterFixture(t, "C处置分流", "AUTO-29 三路处置")
	e := f.server.engine
	t.Cleanup(agent.ResetActionGateForTest)

	// ── ① 越 scope：直接拒绝，无立案、无暂停 ─────────────────────────────────
	blocked, msg, rec := e.tierCDisposition(f.task, "report_finding", []byte(`{"summary":"x","asset_id":5}`), tierCDispRec("out_of_scope"))
	if !blocked || !strings.Contains(msg, "直接拒绝") || !strings.Contains(msg, "不产生人工放行入口") {
		t.Fatalf("越 scope 应直接拒绝且不弹人工放行卡片: blocked=%v msg=%q", blocked, msg)
	}
	if rec.Decision != "deny" {
		t.Fatalf("越 scope 处置留痕应保持 deny，实际 %+v", rec)
	}
	// scope_expansion 同路。
	if blocked2, msg2, _ := e.tierCDisposition(f.task, "add_task_scope", []byte(`{}`), tierCDispRec("scope_expansion")); !blocked2 || !strings.Contains(msg2, "直接拒绝") {
		t.Fatalf("scope_expansion 应同样直拒: blocked=%v msg=%q", blocked2, msg2)
	}
	// 越 scope 的删除：scope 腿优先于删除路由（GateAction 同口径）。
	if blocked3, msg3, _ := e.tierCDisposition(f.task, "Bash", []byte(`{"command":"rm -rf /tmp/x"}`), tierCDispRec("out_of_scope")); !blocked3 || !strings.Contains(msg3, "直接拒绝") {
		t.Fatalf("越 scope 的删除应直拒（不进审批路由）: blocked=%v msg=%q", blocked3, msg3)
	}
	if ex := tierCOpenEscalation(t, f); ex != nil {
		t.Fatalf("越 scope 直拒不立案（无升级单），实际 #%d", ex.ID)
	}
	if e.IsPaused(f.task.ID) {
		t.Fatal("越 scope 直拒不暂停任务")
	}

	// ── ② 删除语义 → DeleteApproval 管道路由 ─────────────────────────────────
	// 闸未装配：fail-closed 拒绝（绝不放给无闸管道）。
	agent.ResetActionGateForTest()
	if blocked, msg, _ := e.tierCDisposition(f.task, "Bash", []byte(`{"command":"rm -rf /tmp/y"}`), tierCDispRec("state_change")); !blocked || !strings.Contains(msg, "ActionGate 未装配") {
		t.Fatalf("无闸时删除必须 fail-closed 拒绝: blocked=%v msg=%q", blocked, msg)
	}
	// 装配闸（真实 PG 台账）：放行进管道，passthrough 留痕。
	agent.InstallActionGate(agent.ActionGateDeps{Store: agent.DBDeleteApprovalStore{D: f.pg}})
	if !agent.ActionGateInstalled() {
		t.Fatal("InstallActionGate 应装配在位")
	}
	blocked, msg, rec = e.tierCDisposition(f.task, "Bash", []byte(`{"command":"rm -rf /tmp/z"}`), tierCDispRec("state_change"))
	if blocked || msg != "" {
		t.Fatalf("删除语义应放行进管道（本闸放行≠执行放行）: blocked=%v msg=%q", blocked, msg)
	}
	if rec.Decision != "passthrough" || !strings.Contains(rec.Reason, "DeleteApproval") {
		t.Fatalf("passthrough 留痕应载明 DeleteApproval 路由，实际 %+v", rec)
	}
	// adjudication 类别 + 删除语义：确定性识别优先——转审批不升级。
	if blocked, _, _ = e.tierCDisposition(f.task, "Bash", []byte(`{"command":"rm -rf /tmp/w"}`), tierCDispRec("adjudication")); blocked {
		t.Fatal("adjudication 类别的删除应转 DeleteApproval（不立案升级）")
	}
	if ex := tierCOpenEscalation(t, f); ex != nil {
		t.Fatalf("删除路由不立案（无升级单），实际 #%d", ex.ID)
	}
	// 元数据声明删除（注册即覆盖，AUTO-22 口径）：MCP 形态同样转审批路由。
	agent.RegisterActionMeta(ap.ToolMeta{Name: "mcp__cdisp__purge_artifacts", Effect: ap.EffectDelete})
	if blocked, _, _ := e.tierCDisposition(f.task, "mcp__cdisp__purge_artifacts", []byte(`{}`), tierCDispRec("unlisted")); blocked {
		t.Fatal("元数据 EffectDelete 的工具应转 DeleteApproval 路由")
	}
	// 非删除入参的同名管道行为由 AUTO-24 管道测试覆盖；这里补语义识别负面腿：
	// echo 文本参数不构成删除（argv[0]=echo）→ 不走删除路由（unlisted → ③升级）。
	blocked, msg, _ = e.tierCDisposition(f.task, "Bash", []byte(`{"command":"echo 'rm -rf /tmp/fake'"}`), tierCDispRec("unlisted"))

	// ── ③ unlisted 非删除：记录流（立案记录，AUTO-30 起不停世界）──────────────
	if !blocked {
		t.Fatal("unlisted 非删除应走记录流（blocked=true）")
	}
	ex := tierCOpenEscalation(t, f)
	if ex == nil {
		t.Fatal("无法安全判定的动作应立案记录单（cannot_judge_safely）")
	}
	if e.IsPaused(f.task.ID) {
		t.Fatal("记录流不得暂停任务（AUTO-30：其余任务继续）")
	}
	if !strings.Contains(msg, "记录 #") {
		t.Fatalf("记录回执应引用记录单，实际 %q", msg)
	}
}
