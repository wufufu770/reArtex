package server

// G3-a（0.18.59）验收用例：goal_unreachable 目标不可达表达 + 异常中心新类型
// + 仅暂停不自动结算 + abandon_goal 名实对齐但行为未变。
//
// 夹具直接复用 exception_center_test.go 的 newExceptionCenterFixture /
// f.newTestCenter() / f.raise(...)（只读复用，不改既有测试文件）。共享派生库
// 由 TestMain 准备好（ARTEX_PG_DSN），每用例自建任务按 ExpID 隔离。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// resetGoalUnreachableCenterSlot 复位异常中心单例（处理 handler 走
// s.exceptionCenter() 时的进程级单例；避免前一用例已 Close 的 PG 被后续
// 用例复用）。与 delete_approvals_api_test.go 的 SoD 单例复位同款。
func resetGoalUnreachableCenterSlot(t *testing.T) {
	t.Helper()
	reset := func() {
		exceptionCenterOnce = sync.Once{}
		sharedExceptionCenter = nil
	}
	reset()
	t.Cleanup(reset)
}

// postGoalUnreachable 直接调用 markGoalUnreachable handler（与 assets_scope_test
// 等既有 handler 测试同款：手工 SetPathValue，不走 auth 中间件）。
func postGoalUnreachable(t *testing.T, f *exceptionCenterFixture, gid int64, reason string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		t.Fatalf("编码请求体: %v", err)
	}
	gidStr := strconv.FormatInt(gid, 10)
	req := httptest.NewRequest(http.MethodPost,
		"/api/tasks/"+f.task.ID+"/goals/"+gidStr+"/unreachable", strings.NewReader(string(body)))
	req.SetPathValue("id", f.task.ID)
	req.SetPathValue("gid", gidStr)
	rec := httptest.NewRecorder()
	f.server.markGoalUnreachable(rec, req)
	return rec
}

// ── ① 白名单 + 落库 + ② AutoRecoveryFor + ⑦ ActionsFor ─────────────────────

func TestGoalUnreachableKindAndAutoRecovery(t *testing.T) {
	if !db.ValidExceptionKind(db.ExceptionGoalUnreachable) {
		t.Fatal("goal_unreachable 应在七类白名单内")
	}

	f := newExceptionCenterFixture(t, "不可达白名单", "目标不可达是一等异常类型")
	id, err := f.pg.RaiseException(f.task.ExpID, db.ExceptionGoalUnreachable,
		[]byte(`{"goal_id":1,"reason":"环境无法访问"}`), "system")
	if err != nil {
		t.Fatalf("以 goal_unreachable 立案: %v", err)
	}
	e, err := f.pg.ExceptionByID(id)
	if err != nil || e == nil {
		t.Fatalf("读回 goal_unreachable 异常: %+v err=%v", e, err)
	}
	if e.Kind != db.ExceptionGoalUnreachable || e.Status != db.ExceptionStatusOpen {
		t.Fatalf("goal_unreachable 立案应为 open，实际 kind=%q status=%q", e.Kind, e.Status)
	}

	// 非法 kind 仍被拒且错误文案保留「拒绝立案」。
	if _, err := f.pg.RaiseException(f.task.ExpID, "bogus_unreachable_kind", nil, "human"); err == nil {
		t.Fatal("白名单外 kind 必须报错")
	} else if !strings.Contains(err.Error(), "拒绝立案") {
		t.Fatalf("白名单外报错应含「拒绝立案」，实际 %v", err)
	}

	// ② AutoRecoveryFor：人工类、Redirect 非空、Action 为空。
	pol, ok := AutoRecoveryFor(db.ExceptionGoalUnreachable)
	if !ok {
		t.Fatal("AutoRecoveryFor(goal_unreachable) 应命中处置表")
	}
	if !pol.Human {
		t.Fatalf("goal_unreachable 应是人工类（Human=true）: %+v", pol)
	}
	if pol.Redirect == "" {
		t.Fatalf("goal_unreachable 人工类 Redirect 必须非空: %+v", pol)
	}
	if pol.Action != "" {
		t.Fatalf("goal_unreachable 人工类 Action 应为空，实际 %q", pol.Action)
	}

	// ⑦ ActionsFor(goal_unreachable) 只含 settle_task（Tier 2）。
	acts := ActionsFor(db.ExceptionGoalUnreachable)
	if len(acts) != 1 {
		t.Fatalf("goal_unreachable 动作集应只有 1 项，实际 %+v", acts)
	}
	if acts[0].Key != "settle_task" || acts[0].Tier != 2 {
		t.Fatalf("goal_unreachable 动作应只有 settle_task/Tier2，实际 %+v", acts[0])
	}
}

// ── ③ sweep 不自动结算：goal_unreachable 超时仍 open，任务不落终态 ──────────

func TestGoalUnreachableSweepDoesNotAutoSettle(t *testing.T) {
	f := newExceptionCenterFixture(t, "不可达不自动结算", "超时也不自动洗白成 resolved")
	c := f.newTestCenter()

	id := f.raise(t, db.ExceptionGoalUnreachable)
	f.backdate(t, id)

	if err := c.SweepTimeouts(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	e, err := f.pg.ExceptionByID(id)
	if err != nil || e == nil {
		t.Fatalf("读回异常: %+v err=%v", e, err)
	}
	if e.Status != db.ExceptionStatusOpen {
		t.Fatalf("goal_unreachable 超时后仍应保持 open（人工类永不自动处置），实际 %q", e.Status)
	}
	if got := f.server.m.TaskStatus(f.task.ID); got == "timeout" || got == "done" {
		t.Fatalf("goal_unreachable 超时 sweep 不得把任务落成 timeout/done，实际 %q", got)
	}
}

// ── ④ 标不可达 + ⑤ 拒绝路径 ─────────────────────────────────────────────────

func TestMarkGoalUnreachableEndpoint(t *testing.T) {
	resetGoalUnreachableCenterSlot(t)
	f := newExceptionCenterFixture(t, "标目标不可达", "不可达落库并仅暂停")

	gid, err := f.task.Store.AddGoal(map[string]any{"text": "拿到域控"}, "human")
	if err != nil {
		t.Fatalf("建 goal: %v", err)
	}

	rec := postGoalUnreachable(t, f, gid, "目标主机已下线，当前路径不可达")
	if rec.Code != http.StatusOK {
		t.Fatalf("标不可达应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// ④ blocked_reason 落库 + goalDTO 带出 + 任务暂停。
	node, err := f.task.Store.GetNode(gid)
	if err != nil || node == nil {
		t.Fatalf("读回 goal 节点: %+v err=%v", node, err)
	}
	if node.BlockedReason != "目标主机已下线，当前路径不可达" {
		t.Fatalf("goal blocked_reason 应落库，实际 %q", node.BlockedReason)
	}
	if node.State != "open" {
		t.Fatalf("标不可达不得改变 goal state，实际 %q", node.State)
	}
	if got := goalDTO(node).BlockedReason; got != node.BlockedReason {
		t.Fatalf("goalDTO 应带出 blocked_reason，实际 %q", got)
	}
	var resp GoalDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if resp.BlockedReason != node.BlockedReason || resp.State != "open" {
		t.Fatalf("响应 DTO 应带 blocked_reason 且 state=open，实际 %+v", resp)
	}
	if !f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("标不可达后任务应处于暂停态（仅暂停不自动结算）")
	}
	if got := f.server.m.TaskStatus(f.task.ID); got == "timeout" || got == "done" {
		t.Fatalf("标不可达不得把任务落成 timeout/done，实际 %q", got)
	}
	kinds := f.openKindsOf(t)
	if !kinds[db.ExceptionGoalUnreachable] {
		t.Fatal("标不可达应立案 goal_unreachable")
	}

	// 差异登记 #3：同一任务第二个目标被标不可达——blocked_reason 仍落库，
	// 但同类 open 去重不产生第二张卡，任务仍暂停。
	gid2, err := f.task.Store.AddGoal(map[string]any{"text": "第二个目标"}, "human")
	if err != nil {
		t.Fatalf("建第二个 goal: %v", err)
	}
	rec2 := postGoalUnreachable(t, f, gid2, "第二条路径也不可达")
	if rec2.Code != http.StatusOK {
		t.Fatalf("第二个目标标不可达应 200，实际 %d: %s", rec2.Code, rec2.Body.String())
	}
	node2, err := f.task.Store.GetNode(gid2)
	if err != nil || node2 == nil || node2.BlockedReason != "第二条路径也不可达" {
		t.Fatalf("第二个 goal blocked_reason 应落库: %+v err=%v", node2, err)
	}
	var unreachableCards int
	open, err := f.pg.OpenByTask(f.task.ExpID)
	if err != nil {
		t.Fatalf("OpenByTask: %v", err)
	}
	for _, ex := range open {
		if ex.Kind == db.ExceptionGoalUnreachable {
			unreachableCards++
		}
	}
	if unreachableCards != 1 {
		t.Fatalf("同任务同类 open 去重应只有 1 张卡，实际 %d", unreachableCards)
	}
	if !f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("第二个目标标不可达后任务仍应保持暂停")
	}

	// 解除不可达：只清 blocked_reason，不自动复活任务。
	rec3 := postGoalUnreachable(t, f, gid, "")
	if rec3.Code != http.StatusOK {
		t.Fatalf("解除不可达应 200，实际 %d: %s", rec3.Code, rec3.Body.String())
	}
	node, err = f.task.Store.GetNode(gid)
	if err != nil || node == nil {
		t.Fatalf("解除后读回 goal: %+v err=%v", node, err)
	}
	if node.BlockedReason != "" {
		t.Fatalf("解除不可达应清空 blocked_reason，实际 %q", node.BlockedReason)
	}
	if !f.server.engine.IsPaused(f.task.ID) {
		t.Fatal("解除不可达只清标记，不自动复活任务（应保持暂停）")
	}
}

func TestMarkGoalUnreachableRejectsMetGoalAndTerminalTask(t *testing.T) {
	resetGoalUnreachableCenterSlot(t)

	// 已 met 的 goal：SetGoalBlockedReason 报错，handler 409。
	fMet := newExceptionCenterFixture(t, "已达成目标拒绝不可达", "met 不能标不可达")
	metID, err := fMet.task.Store.AddNode(db.KindGoal,
		map[string]any{"text": "已达成目标"}, 0, "met", "human", nil)
	if err != nil {
		t.Fatalf("建 met goal: %v", err)
	}
	if err := fMet.task.Store.SetGoalBlockedReason(metID, "不应写入"); err == nil {
		t.Fatal("已 met 的 goal 调 SetGoalBlockedReason 应报错")
	}
	rec := postGoalUnreachable(t, fMet, metID, "不应写入")
	if rec.Code != http.StatusConflict {
		t.Fatalf("已 met 的 goal 标不可达应 409，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// 已终态任务：handler 409。
	fTerm := newExceptionCenterFixture(t, "终态任务拒绝不可达", "终态不能标不可达")
	gid, err := fTerm.task.Store.AddGoal(map[string]any{"text": "开放目标"}, "human")
	if err != nil {
		t.Fatalf("建 goal: %v", err)
	}
	if won, err := fTerm.server.m.SetTaskStatusGuarded(fTerm.task.ID, "timeout"); err != nil || !won {
		t.Fatalf("预置终态任务: won=%v err=%v", won, err)
	}
	rec = postGoalUnreachable(t, fTerm, gid, "终态任务不应接受")
	if rec.Code != http.StatusConflict {
		t.Fatalf("已终态任务标不可达应 409，实际 %d: %s", rec.Code, rec.Body.String())
	}
	node, err := fTerm.task.Store.GetNode(gid)
	if err != nil || node == nil {
		t.Fatalf("终态拒绝后读回 goal: %+v err=%v", node, err)
	}
	if node.BlockedReason != "" {
		t.Fatalf("409 拒绝不应写入 blocked_reason，实际 %q", node.BlockedReason)
	}
}

// ── ⑥ abandon_goal 名实对齐但 key/行为未变 ─────────────────────────────────

func TestGoalUnreachableAbandonGoalUnchanged(t *testing.T) {
	f := newExceptionCenterFixture(t, "abandon_goal 名实对齐", "key 保留且行为不变")

	acts := ActionsFor(db.ExceptionGoalChanged)
	found := false
	for _, a := range acts {
		if a.Key == "abandon_goal" {
			found = true
			if a.Tier != 2 {
				t.Fatalf("abandon_goal 应保持 Tier2，实际 %+v", a)
			}
			if !strings.Contains(a.Label, "收尾结算") {
				t.Fatalf("abandon_goal label 应为诚实的收尾结算描述，实际 %q", a.Label)
			}
		}
	}
	if !found {
		t.Fatalf("ActionsFor(goal_changed) 必须仍含 key abandon_goal，实际 %+v", acts)
	}

	// 行为未变：仍走 settleOnBudgetTimeout——终态任务上必须返回 error（与
	// TestExceptionCenterTier3ActionNeedsHuman 同口径）。
	c := f.newTestCenter()
	if _, err := f.server.m.SetTaskStatusGuarded(f.task.ID, "timeout"); err != nil {
		t.Fatalf("预置终态: %v", err)
	}
	if err := c.ExecuteAction(f.task, db.ExceptionGoalChanged, "abandon_goal"); err == nil {
		t.Fatal("终态任务上的 abandon_goal 应显式报错（行为未变，仍走 settleOnBudgetTimeout）")
	}
}
