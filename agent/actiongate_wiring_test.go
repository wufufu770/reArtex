package agent

// AUTO-24 管道插入位的验收用例（任务包 reartex-agent-task-pack-v1 §7.4）。
// 钉住的是承诺：
//   - 删除动作（元数据声明 / shell 语义）在 Stage-1 被拦——guardPanic/SoD/
//     真实工具结构性不发生（CheckPermissions Denied 即短路）；
//   - delete_pending 消息返回模型（删除待审不是会话终结）；
//   - deferred 外层解包内层语义，ExecuteExtraTool 不构成绕开；
//   - 宿主回放一次性核销（agent 路径无凭证注入面）；
//   - 闸门未装配=旧任务兼容，行为与装闸前一致。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	ap "github.com/Autumn-27/artex/internal/actionpolicy"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// gateFakeTool 是过闸探测工具（自足实现，本文件测试专用）。
type gateFakeTool struct {
	name     string
	effect   string // 非""=显式登记元数据效果
	decision func() acperm.Decision
	called   *int // Call 计数：闸门拦截时必须为 0
}

func (f *gateFakeTool) Name() string        { return f.name }
func (f *gateFakeTool) Description() string { return "gate wiring 探测" }
func (f *gateFakeTool) Prompt() string      { return "" }
func (f *gateFakeTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (f *gateFakeTool) IsReadOnly(json.RawMessage) bool        { return false }
func (f *gateFakeTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (f *gateFakeTool) CheckPermissions(context.Context, json.RawMessage, acperm.Context) acperm.Decision {
	if f.decision != nil {
		return f.decision()
	}
	return acperm.Allowed()
}
func (f *gateFakeTool) Call(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	if f.called != nil {
		*f.called++
	}
	return actool.Result{}, nil
}

// gateFakeStore 是闸门存储测试桩。
type gateFakeStore struct {
	approveID  string
	createN    int
	consumeOK  bool
	consumeIDs []string
}

func (s *gateFakeStore) CreatePending(ctx context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	s.createN++
	return s.approveID, nil
}

func (s *gateFakeStore) ConsumeApproval(ctx context.Context, approvalID, digest string, taskID int64) (bool, error) {
	s.consumeIDs = append(s.consumeIDs, approvalID)
	return s.consumeOK, nil
}

// installGateForTest 装闸并注册测试元数据，结束时复位（含凭证槽与注册表）。
func installGateForTest(t *testing.T, store ap.DeleteApprovalStore, taskID int64) {
	t.Helper()
	InstallActionGate(ActionGateDeps{
		Store: store,
		TaskOf: func(ctx context.Context) (int64, string) {
			return taskID, "sess-gate-1"
		},
	})
	RegisterActionMeta(ap.ToolMeta{Name: "delete_file", Effect: ap.EffectDelete})
	t.Cleanup(func() {
		ResetActionGateForTest()
		actionMetaMu.Lock()
		delete(actionMetas, "delete_file")
		actionMetaMu.Unlock()
	})
}

func TestActionGateWiringDeletePending(t *testing.T) {
	store := &gateFakeStore{approveID: "ap-wire-1"}
	installGateForTest(t, store, 42)
	calls := 0
	inner := &gateFakeTool{name: "delete_file", called: &calls}
	pt := enforceToolPolicy(inner)

	// ① 元数据删除工具 → delete_pending 拒绝，真实 Call 结构性不发生。
	dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/x"}`), acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Deny {
		t.Fatalf("删除应被 Stage-1 拦截: %+v", dec)
	}
	if !strings.Contains(dec.Message, "等待用户确认") || !strings.Contains(dec.Message, "ap-wire-1") {
		t.Fatalf("delete_pending 消息应含审批 id 与等待语义: %s", dec.Message)
	}
	if store.createN != 1 {
		t.Fatalf("应建一张审批: %d", store.createN)
	}
	if calls != 0 {
		t.Fatalf("拦截时真实工具不得执行: %d", calls)
	}

	// ② shell 删除语义（元数据 execute 兜底）同样被拦。
	inner2 := &gateFakeTool{name: "mystery_runner", called: &calls}
	RegisterActionMeta(ap.ToolMeta{Name: "mystery_runner", Effect: ap.EffectExecute})
	pt2 := enforceToolPolicy(inner2)
	dec = pt2.CheckPermissions(context.Background(), json.RawMessage(`{"command":"rm -rf /tmp/x"}`), acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Deny {
		t.Fatalf("shell 删除语义应被拦（不看元数据效果）: %+v", dec)
	}

	// ③ scope 内非删除动作放行，进内层 CheckPermissions（后续管道照常）。
	inner3 := &gateFakeTool{name: "plain_writer", called: &calls}
	pt3 := enforceToolPolicy(inner3)
	dec = pt3.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/a"}`), acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Allow {
		t.Fatalf("非删除动作应放行: %+v", dec)
	}
}

func TestActionGateWiringDeferredFace(t *testing.T) {
	store := &gateFakeStore{approveID: "ap-wire-2"}
	installGateForTest(t, store, 42)
	calls := 0
	// 外层是 ExecuteExtraTool（deferred 直调内层的 Tier-0 缺口），闸门在外层
	// 解包内层语义（hook 链入口）。
	inner := &gateFakeTool{name: actool.ExecuteExtraToolName, called: &calls}
	pt := enforceToolPolicy(inner)

	// 内层删除工具（按名登记 EffectDelete）→ 外层调用被拦。
	RegisterActionMeta(ap.ToolMeta{Name: "cloud_delete_asset", Effect: ap.EffectDelete})
	dec := pt.CheckPermissions(context.Background(),
		json.RawMessage(`{"tool_name":"cloud_delete_asset","params":{"id":"a1"}}`),
		acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Deny || !strings.Contains(dec.Message, "ap-wire-2") {
		t.Fatalf("deferred 内层删除应被外层闸拦截: %+v", dec)
	}
	if calls != 0 {
		t.Fatal("拦截时外层不得执行")
	}

	// 内层非删除 → 放行。
	dec = pt.CheckPermissions(context.Background(),
		json.RawMessage(`{"tool_name":"cloud_list_assets","params":{}}`),
		acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Allow {
		t.Fatalf("deferred 内层非删除应放行: %+v", dec)
	}
	// 解不出内层名 → 不在闸层面拒绝（交内层 schema 校验），不炸。
	dec = pt.CheckPermissions(context.Background(), json.RawMessage(`{}`), acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Allow {
		t.Fatalf("deferred 入参解包失败应交后续管道处理: %+v", dec)
	}
}

func TestActionGateWiringReplay(t *testing.T) {
	store := &gateFakeStore{approveID: "ap-wire-3", consumeOK: true}
	installGateForTest(t, store, 42)
	calls := 0
	inner := &gateFakeTool{name: "delete_file", called: &calls}
	pt := enforceToolPolicy(inner)
	pc := acperm.Context{Mode: acperm.ModeBypass}

	// ① 首次删除 → pending。
	if dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/r"}`), pc); dec.Behavior != acperm.Deny {
		t.Fatalf("首删应 pending 拒绝: %+v", dec)
	}
	// ② 宿主注入一次性凭证后重放同一调用 → 核销放行。
	if !BeginActionGateReplay("ap-wire-3") {
		t.Fatal("宿主回放凭证注入应成功")
	}
	if dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/r"}`), pc); dec.Behavior != acperm.Allow {
		t.Fatalf("宿主回放核销后应放行: %+v", dec)
	}
	if len(store.consumeIDs) != 1 || store.consumeIDs[0] != "ap-wire-3" {
		t.Fatalf("应核销 ap-wire-3: %v", store.consumeIDs)
	}
	// ③ 凭证一次性：槽位已清，同一删除再次请求 → 又是 pending（不是永久 allowlist）。
	if BeginActionGateReplay("") {
		t.Fatal("空凭证不得入槽")
	}
	if dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/r"}`), pc); dec.Behavior != acperm.Deny {
		t.Fatalf("凭证核销后删除应重新 pending（一次性）: %+v", dec)
	}
	// ④ 槽位占用时二次注入失败（一次只放一笔回放）。
	if !BeginActionGateReplay("ap-wire-4") {
		t.Fatal("第二次注入应成功（槽已清）")
	}
	if BeginActionGateReplay("ap-wire-5") {
		t.Fatal("槽位占用时注入应失败")
	}
}

func TestActionGateWiringLegacyCompat(t *testing.T) {
	// 闸门未装配（旧任务兼容）：行为与装闸前一致，删除面不误拦也不放行闸语义
	//（无台账无闸=无审批面，既有安全管道照常）。
	ResetActionGateForTest()
	calls := 0
	inner := &gateFakeTool{name: "delete_file", called: &calls}
	pt := enforceToolPolicy(inner)
	dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/x"}`), acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Allow {
		t.Fatalf("未装闸应保持既有行为（放行进内层检查）: %+v", dec)
	}
}
