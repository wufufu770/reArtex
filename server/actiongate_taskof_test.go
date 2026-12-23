package server

// AUTO-55（0.18.22）生产装配接线的验收用例。
//
// 钉住的是承诺：
//   - 生产装配（wireAgentAugment）下，一次删除类工具调用能在台账里建出 pending
//     审批单（task_id 非 0、session_id 与运行上下文一致）；
//   - 解析不出任务身份时仍然 fail-closed（不建单、不放行、不建 task_id=0 的单）；
//   - 非删除动作行为不变（allow）；
//   - 闸未装配时行为不变（gate == nil ⇒ 放行，与既有「旧任务兼容」口径一致）。
//
// ⚠️ 走真实测试库（db.Open + 真实 delete_approvals 台账）与真实装配点
// wireAgentAugment —— 本卡改的就是那一行，装配必须真跑。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	ap "github.com/Autumn-27/artex/internal/actionpolicy"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	auto55DeleteTool = "auto55_delete_file"
	auto55PlainTool  = "auto55_plain_writer"
)

// auto55Tool 是过闸探测工具（自足实现，本文件测试专用）。
type auto55Tool struct{ name string }

func (t auto55Tool) Name() string        { return t.name }
func (t auto55Tool) Description() string { return "AUTO-55 生产装配探测" }
func (t auto55Tool) Prompt() string      { return "" }
func (t auto55Tool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t auto55Tool) IsReadOnly(json.RawMessage) bool        { return false }
func (t auto55Tool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t auto55Tool) CheckPermissions(context.Context, json.RawMessage, acperm.Context) acperm.Decision {
	return acperm.Allowed()
}
func (t auto55Tool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	return actool.Result{}, nil
}

// auto55Fixture 是「生产装配 + 真实台账 + 装饰后的工具」的测试夹具。
type auto55Fixture struct {
	pg         *db.DB
	taskID     int64
	deleteTool actool.CoreTool
	plainTool  actool.CoreTool
}

// newAuto55Fixture 起真实测试库，跑生产装配点 wireAgentAugment（本卡改动处），
// 再用 agent.AugmentTools 拿装饰后的工具（enforceToolPolicy 最外层）。
func newAuto55Fixture(t *testing.T) *auto55Fixture {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("no test database configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = pg.Close() })

	oldAugment, oldResolve := agent.ToolAugment, agent.ToolResolve
	t.Cleanup(func() {
		agent.ToolAugment, agent.ToolResolve = oldAugment, oldResolve
		agent.ResetActionGateForTest()
	})

	// 生产装配点：装闸（Store + TaskOf 都在这里接线）。
	wireAgentAugment(pg, t.TempDir(), nil)
	if !agent.ActionGateInstalled() {
		t.Fatal("生产装配后删除闸应在位")
	}
	// 工具表装配（可见 skills/MCP、DB 工具表过滤）与本卡断言无关，摘掉以免
	// 测试库里的行影响工具表；闸的装配不受影响。
	agent.ToolAugment, agent.ToolResolve = nil, nil

	// 删除工具按元数据声明（专用删除工具的识别面），普通工具不登记（execute 兜底）。
	agent.RegisterActionMeta(ap.ToolMeta{Name: auto55DeleteTool, Effect: ap.EffectDelete})
	t.Cleanup(func() {
		// 覆盖回非删除，避免污染同包后续用例的识别面。
		agent.RegisterActionMeta(ap.ToolMeta{Name: auto55DeleteTool})
	})

	taskID := delApprovalTask(t, pg)

	ctx := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskID, SessionID: "sess-auto55"})
	tools, _, cleanup := agent.AugmentTools(ctx, "worker", []actool.CoreTool{
		auto55Tool{name: auto55DeleteTool},
		auto55Tool{name: auto55PlainTool},
	})
	t.Cleanup(cleanup)

	f := &auto55Fixture{pg: pg, taskID: taskID}
	for _, tl := range tools {
		switch tl.Name() {
		case auto55DeleteTool:
			f.deleteTool = tl
		case auto55PlainTool:
			f.plainTool = tl
		}
	}
	if f.deleteTool == nil || f.plainTool == nil {
		t.Fatalf("工具表里缺探测工具（前提不成立）: delete=%v plain=%v", f.deleteTool, f.plainTool)
	}
	if !agent.IsPolicyWrapped(f.deleteTool) || !agent.IsPolicyWrapped(f.plainTool) {
		t.Fatal("探测工具必须被 enforceToolPolicy 装饰（否则测不到闸）")
	}
	return f
}

// auto55CountRows 数台账里本卡探测工具的行数（fail-closed 断言用）。
func auto55CountRows(t *testing.T, pg *db.DB, toolName string) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT COUNT(*) FROM delete_approvals WHERE tool_name=$1`, toolName).Scan(&n); err != nil {
		t.Fatalf("数台账行: %v", err)
	}
	return n
}

// TestActionGateTaskOfResolvesRunInfo 钉住解析口径：任务身份只来自 ctx 上的
// RunInfo；没有就如实返回 (0,"")，不伪造、不回落默认值。
func TestActionGateTaskOfResolvesRunInfo(t *testing.T) {
	if id, sess := actionGateTaskOf(agent.WithRunInfo(context.Background(),
		agent.RunInfo{TaskID: 77, SessionID: "sess-x"})); id != 77 || sess != "sess-x" {
		t.Fatalf("带运行上下文应解析出 (77, sess-x)，实得 (%d, %q)", id, sess)
	}
	if id, sess := actionGateTaskOf(context.Background()); id != 0 || sess != "" {
		t.Fatalf("无运行上下文应返回 (0, \"\")，实得 (%d, %q)", id, sess)
	}
	if id, _ := actionGateTaskOf(agent.WithAgentKey(context.Background(), "worker")); id != 0 {
		t.Fatalf("只有 agent key 不构成任务身份，实得 task_id=%d", id)
	}
	// 纯 chat 会话：有会话、没有任务 ⇒ task_id 必须仍是 0（不编造）。
	if id, sess := actionGateTaskOf(agent.WithRunInfo(context.Background(),
		agent.RunInfo{SessionID: "conv-1"})); id != 0 || sess != "conv-1" {
		t.Fatalf("chat 会话应返回 (0, conv-1)，实得 (%d, %q)", id, sess)
	}
	if id, sess := actionGateTaskOf(nil); id != 0 || sess != "" { //nolint:staticcheck // nil ctx 防御腿
		t.Fatalf("nil ctx 应返回 (0, \"\")，实得 (%d, %q)", id, sess)
	}
}

// TestActionGateProductionAssemblyCreatesPendingApproval 钉住本卡目标：生产装配
// 下一次删除工具调用能建出 pending 审批单（task_id 非 0、session_id 正确）。
func TestActionGateProductionAssemblyCreatesPendingApproval(t *testing.T) {
	f := newAuto55Fixture(t)
	// TESTISO-1（0.18.136）：AUTO-59 起建单要求运行面身份三面齐全（AgentKey /
	// IntentID>0 / WorkingDir）。夹具此前只给 TaskID+SessionID，必被 fail-closed
	// 拒绝。这里补齐身份（IntentID 用稳定正数：建单侧只校验 >0，意图↔任务绑定
	// 由 SoD 回放面另行校验）。
	ctx := agent.WithAgentKey(agent.WithRunInfo(context.Background(),
		agent.RunInfo{TaskID: f.taskID, SessionID: "sess-auto55-prod", IntentID: 1}), "worker")

	dec := f.deleteTool.CheckPermissions(ctx, json.RawMessage(`{"path":"/tmp/auto55/target"}`),
		acperm.Context{Mode: acperm.ModeBypass, WorkingDir: t.TempDir()})
	if dec.Behavior != acperm.Deny {
		t.Fatalf("删除应被 Stage-1 拦成待审: %+v", dec)
	}
	if !strings.Contains(dec.Message, "等待用户确认") {
		t.Fatalf("拒绝消息应载明等待用户确认: %s", dec.Message)
	}

	var taskID int64
	var sessionID, toolName, status string
	if err := f.pg.QueryRow(
		`SELECT task_id, session_id, tool_name, status FROM delete_approvals
		  WHERE task_id=$1 ORDER BY requested_at DESC LIMIT 1`, f.taskID).
		Scan(&taskID, &sessionID, &toolName, &status); err != nil {
		t.Fatalf("生产装配下应建出审批单: %v", err)
	}
	if taskID != f.taskID {
		t.Fatalf("审批单 task_id=%d，期望 %d（非 0 且是本次运行的任务）", taskID, f.taskID)
	}
	if sessionID != "sess-auto55-prod" {
		t.Fatalf("审批单 session_id=%q，期望 sess-auto55-prod", sessionID)
	}
	if toolName != auto55DeleteTool || status != string(db.DeleteApprovalPending) {
		t.Fatalf("审批单应挂在 %s 且 pending: tool=%q status=%q", auto55DeleteTool, toolName, status)
	}
}

// TestActionGateProductionAssemblyFailsClosedWithoutTaskIdentity 钉住 fail-closed：
// 解析不出任务身份（无 RunInfo / 纯 chat 会话）时仍然拒绝、不建单。
func TestActionGateProductionAssemblyFailsClosedWithoutTaskIdentity(t *testing.T) {
	f := newAuto55Fixture(t)
	pc := acperm.Context{Mode: acperm.ModeBypass, WorkingDir: t.TempDir()}
	input := json.RawMessage(`{"path":"/tmp/auto55/no-task"}`)

	for name, ctx := range map[string]context.Context{
		"无运行上下文":    context.Background(),
		"纯 chat 会话": agent.WithRunInfo(context.Background(), agent.RunInfo{SessionID: "conv-auto55"}),
	} {
		dec := f.deleteTool.CheckPermissions(ctx, input, pc)
		if dec.Behavior != acperm.Deny {
			t.Fatalf("[%s] 缺任务身份的删除必须拒绝，实得 %+v", name, dec)
		}
		if !strings.Contains(dec.Message, "fail-closed") {
			t.Fatalf("[%s] 拒绝理由应载明 fail-closed: %s", name, dec.Message)
		}
	}
	if n := auto55CountRows(t, f.pg, auto55DeleteTool); n != 0 {
		t.Fatalf("缺任务身份不得建任何审批单（更不得建 task_id=0 的单）: %d", n)
	}
}

// TestActionGateProductionAssemblyNonDeleteUnchanged 钉住非删除动作行为不变。
func TestActionGateProductionAssemblyNonDeleteUnchanged(t *testing.T) {
	f := newAuto55Fixture(t)
	pc := acperm.Context{Mode: acperm.ModeBypass, WorkingDir: t.TempDir()}
	input := json.RawMessage(`{"path":"/tmp/auto55/plain"}`)

	ctx := agent.WithRunInfo(context.Background(),
		agent.RunInfo{TaskID: f.taskID, SessionID: "sess-auto55-plain"})
	if dec := f.plainTool.CheckPermissions(ctx, input, pc); dec.Behavior != acperm.Allow {
		t.Fatalf("带任务身份的非删除动作应放行: %+v", dec)
	}
	if dec := f.plainTool.CheckPermissions(context.Background(), input, pc); dec.Behavior != acperm.Allow {
		t.Fatalf("无任务身份的非删除动作应照旧放行: %+v", dec)
	}
	if n := auto55CountRows(t, f.pg, auto55PlainTool); n != 0 {
		t.Fatalf("非删除动作不得产生审批单: %d", n)
	}
}

// TestActionGateUninstalledKeepsLegacyBehavior 钉住装配缺失时行为不变（gate == nil
// ⇒ 放行，与既有「旧任务兼容」口径一致）。
func TestActionGateUninstalledKeepsLegacyBehavior(t *testing.T) {
	f := newAuto55Fixture(t)
	agent.ResetActionGateForTest()
	if agent.ActionGateInstalled() {
		t.Fatal("用例前提：闸应已摘除")
	}
	dec := f.deleteTool.CheckPermissions(
		agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: f.taskID}),
		json.RawMessage(`{"path":"/tmp/auto55/legacy"}`),
		acperm.Context{Mode: acperm.ModeBypass, WorkingDir: t.TempDir()})
	if dec.Behavior != acperm.Allow {
		t.Fatalf("未装闸应保持既有行为（放行进内层检查）: %+v", dec)
	}
	if n := auto55CountRows(t, f.pg, auto55DeleteTool); n != 0 {
		t.Fatalf("未装闸不得产生审批单: %d", n)
	}
}
