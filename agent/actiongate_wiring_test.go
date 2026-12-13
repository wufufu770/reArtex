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
	"fmt"
	"strings"
	"sync"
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
	lastBind   ap.ApprovalBinding
}

func (s *gateFakeStore) CreatePending(ctx context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	s.createN++
	return s.approveID, nil
}

func (s *gateFakeStore) ConsumeApproval(ctx context.Context, approvalID string, bind ap.ApprovalBinding) (bool, error) {
	s.consumeIDs = append(s.consumeIDs, approvalID)
	s.lastBind = bind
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
	// ② 宿主把一次性凭证注入**本次请求**的 ctx 后重放同一调用 → 核销放行。
	rctx, ok := BeginActionGateReplay(context.Background(), "ap-wire-3")
	if !ok {
		t.Fatal("宿主回放凭证注入应成功")
	}
	if dec := pt.CheckPermissions(rctx, json.RawMessage(`{"path":"/tmp/r"}`), pc); dec.Behavior != acperm.Allow {
		t.Fatalf("宿主回放核销后应放行: %+v", dec)
	}
	if len(store.consumeIDs) != 1 || store.consumeIDs[0] != "ap-wire-3" {
		t.Fatalf("应核销 ap-wire-3: %v", store.consumeIDs)
	}
	// ③ 凭证一次性：同一 ctx 链上凭证已取走，同一删除再次请求 → 又是 pending
	//（不是永久 allowlist）。
	if _, ok := BeginActionGateReplay(context.Background(), ""); ok {
		t.Fatal("空凭证不得注入")
	}
	if dec := pt.CheckPermissions(rctx, json.RawMessage(`{"path":"/tmp/r"}`), pc); dec.Behavior != acperm.Deny {
		t.Fatalf("凭证取走后删除应重新 pending（一次性）: %+v", dec)
	}
	// ④ 同一请求链上已有未取走凭证时二次注入失败（一次只放一笔回放）。
	rctx2, ok := BeginActionGateReplay(context.Background(), "ap-wire-4")
	if !ok {
		t.Fatal("第二次注入应成功（新请求 ctx）")
	}
	if _, ok := BeginActionGateReplay(rctx2, "ap-wire-5"); ok {
		t.Fatal("同一请求链上已有未取走凭证时注入应失败")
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

// ---------- AUTO-47：请求级凭证 + 全绑定核销 ----------

// gateTaskKey 是测试用的任务身份 ctx 键（让 TaskOf 能按请求区分任务/会话）。
type gateTaskKey struct{}

type gateTask struct {
	taskID  int64
	session string
}

func withGateTask(ctx context.Context, taskID int64, session string) context.Context {
	return context.WithValue(ctx, gateTaskKey{}, gateTask{taskID: taskID, session: session})
}

// bindingStore 是全绑定校验型存储桩：建单记下绑定，核销时逐项精确匹配且一次性
// （真实台账语义的最小代理）。并发安全。
type bindingStore struct {
	mu       sync.Mutex
	seq      int
	pending  map[string]ap.ApprovalBinding
	consumed map[string]bool
	consumeN int
}

func newBindingStore() *bindingStore {
	return &bindingStore{pending: map[string]ap.ApprovalBinding{}, consumed: map[string]bool{}}
}

func (s *bindingStore) CreatePending(_ context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("ap-bind-%d", s.seq)
	s.pending[id] = ap.ApprovalBinding{
		TaskID: a.TaskID, SessionID: a.SessionID, ToolName: a.ToolName,
		TargetRefs: targets, Digest: digest,
	}
	return id, nil
}

func (s *bindingStore) ConsumeApproval(_ context.Context, approvalID string, bind ap.ApprovalBinding) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consumeN++
	want, ok := s.pending[approvalID]
	if !ok || s.consumed[approvalID] {
		return false, nil
	}
	if want.TaskID != bind.TaskID || want.SessionID != bind.SessionID || want.ToolName != bind.ToolName ||
		want.Digest != bind.Digest || !sameTargetRefs(want.TargetRefs, bind.TargetRefs) {
		return false, nil
	}
	s.consumed[approvalID] = true
	return true, nil
}

func (s *bindingStore) consumeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.consumeN
}

func (s *bindingStore) consumedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.consumed)
}

// installScopedGateForTest 装闸并让任务身份按请求 ctx 解析（多请求可并发）。
func installScopedGateForTest(t *testing.T, store ap.DeleteApprovalStore) {
	t.Helper()
	InstallActionGate(ActionGateDeps{
		Store: store,
		TaskOf: func(ctx context.Context) (int64, string) {
			if v, ok := ctx.Value(gateTaskKey{}).(gateTask); ok {
				return v.taskID, v.session
			}
			return 0, ""
		},
	})
	RegisterActionMeta(ap.ToolMeta{Name: "delete_file", Effect: ap.EffectDelete})
	RegisterActionMeta(ap.ToolMeta{Name: "delete_other", Effect: ap.EffectDelete})
	t.Cleanup(func() {
		ResetActionGateForTest()
		actionMetaMu.Lock()
		delete(actionMetas, "delete_file")
		delete(actionMetas, "delete_other")
		actionMetaMu.Unlock()
	})
}

// TestActionGateReplayRequestScoped 钉 AUTO-47 的核心验收点：凭证是请求级的——
// 别的请求的工具调用既消费不了、也清不掉它；两个并发审批各核销各的，不串单。
func TestActionGateReplayRequestScoped(t *testing.T) {
	store := newBindingStore()
	installScopedGateForTest(t, store)
	pc := acperm.Context{Mode: acperm.ModeBypass}
	callsA, callsB, callsC := 0, 0, 0
	ptA := enforceToolPolicy(&gateFakeTool{name: "delete_file", called: &callsA})
	ptB := enforceToolPolicy(&gateFakeTool{name: "delete_other", called: &callsB})
	ptC := enforceToolPolicy(&gateFakeTool{name: "file_reader", called: &callsC})
	ctxA := withGateTask(context.Background(), 42, "sess-a")
	ctxB := withGateTask(context.Background(), 43, "sess-b")
	inA := json.RawMessage(`{"path":"/tmp/req-a"}`)
	inB := json.RawMessage(`{"path":"/tmp/req-b"}`)

	// ① 两个请求各自建单（各自任务/会话/工具/目标）。
	if dec := ptA.CheckPermissions(ctxA, inA, pc); dec.Behavior != acperm.Deny {
		t.Fatalf("A 首删应 pending: %+v", dec)
	}
	if dec := ptB.CheckPermissions(ctxB, inB, pc); dec.Behavior != acperm.Deny {
		t.Fatalf("B 首删应 pending: %+v", dec)
	}
	const idA, idB = "ap-bind-1", "ap-bind-2"

	// ② 宿主各把凭证注入自己的请求 ctx。
	rctxA, ok := BeginActionGateReplay(ctxA, idA)
	if !ok {
		t.Fatal("A 凭证注入应成功")
	}
	rctxB, ok := BeginActionGateReplay(ctxB, idB)
	if !ok {
		t.Fatal("B 凭证注入应成功")
	}

	// ③ 无关请求的一次无关工具调用：不得消费、也不得清掉 A/B 的凭证。
	if dec := ptC.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/read"}`), pc); dec.Behavior != acperm.Allow {
		t.Fatalf("无关非删除调用应放行: %+v", dec)
	}
	if store.consumeCalls() != 0 {
		t.Fatalf("无关调用不得触达核销: %d", store.consumeCalls())
	}

	// ④ A、B 并发回放：各自核销自己的凭证（不串单）。
	var wg sync.WaitGroup
	var decA, decB acperm.Decision
	wg.Add(2)
	go func() { defer wg.Done(); decA = ptA.CheckPermissions(rctxA, inA, pc) }()
	go func() { defer wg.Done(); decB = ptB.CheckPermissions(rctxB, inB, pc) }()
	wg.Wait()
	if decA.Behavior != acperm.Allow || decB.Behavior != acperm.Allow {
		t.Fatalf("两个并发审批应各自核销放行: A=%+v B=%+v", decA, decB)
	}
	if store.consumedCount() != 2 {
		t.Fatalf("应恰核销两笔各自凭证: %d", store.consumedCount())
	}

	// ⑤ 一次性：同一 ctx 链上凭证已取走，再删又是 pending。
	if dec := ptA.CheckPermissions(rctxA, inA, pc); dec.Behavior != acperm.Deny {
		t.Fatalf("凭证取走后应重新 pending: %+v", dec)
	}
	if callsA != 0 || callsB != 0 {
		t.Fatalf("删除未获准时真实工具不得执行: A=%d B=%d", callsA, callsB)
	}
}

// TestActionGateReplayBindingFaces 钉凭证不能挪作他用：换工具、换目标、换参数
// （digest）、换任务、换会话一律核销失败（fail-closed），原样重放才放行；同一
// 审批不得二次核销。
func TestActionGateReplayBindingFaces(t *testing.T) {
	store := newBindingStore()
	installScopedGateForTest(t, store)
	pc := acperm.Context{Mode: acperm.ModeBypass}
	calls := 0
	ptDel := enforceToolPolicy(&gateFakeTool{name: "delete_file", called: &calls})
	ptOther := enforceToolPolicy(&gateFakeTool{name: "delete_other", called: &calls})
	ctxA := withGateTask(context.Background(), 42, "sess-a")
	orig := json.RawMessage(`{"path":"/tmp/orig"}`)
	if dec := ptDel.CheckPermissions(ctxA, orig, pc); dec.Behavior != acperm.Deny {
		t.Fatalf("首删应 pending: %+v", dec)
	}
	const id = "ap-bind-1"
	replay := func(ctx context.Context, pt actool.CoreTool, in json.RawMessage) acperm.Decision {
		rctx, ok := BeginActionGateReplay(ctx, id)
		if !ok {
			t.Fatal("凭证注入应成功")
		}
		return pt.CheckPermissions(rctx, in, pc)
	}
	faces := []struct {
		name string
		ctx  context.Context
		pt   actool.CoreTool
		in   json.RawMessage
	}{
		{"换工具", ctxA, ptOther, orig},
		{"换目标", ctxA, ptDel, json.RawMessage(`{"path":"/tmp/other"}`)},
		{"换参数（同目标）", ctxA, ptDel, json.RawMessage(`{"path":"/tmp/orig","force":true}`)},
		{"换任务", withGateTask(context.Background(), 43, "sess-a"), ptDel, orig},
		{"换会话", withGateTask(context.Background(), 42, "sess-b"), ptDel, orig},
	}
	for _, f := range faces {
		dec := replay(f.ctx, f.pt, f.in)
		if dec.Behavior != acperm.Deny || !strings.Contains(dec.Message, "无效或不匹配") {
			t.Fatalf("[%s] 凭证不得挪作他用: %+v", f.name, dec)
		}
	}
	if calls != 0 {
		t.Fatalf("失配回放不得执行真实工具: %d", calls)
	}
	// 原样重放（任务/会话/工具/目标/参数全一致）才核销放行。
	if dec := replay(ctxA, ptDel, orig); dec.Behavior != acperm.Allow {
		t.Fatalf("原样重放应核销放行: %+v", dec)
	}
	// 同一审批再核销一次失败（台账侧一次性）。
	if dec := replay(ctxA, ptDel, orig); dec.Behavior != acperm.Deny {
		t.Fatalf("同一审批不得二次核销: %+v", dec)
	}
}

// TestActionGateReplayAgentChannelDenied 钉 agent 通道不可伪造：闸核对
// CallerKind=agent 且带凭证的调用一律 deny，且不触达核销。
func TestActionGateReplayAgentChannelDenied(t *testing.T) {
	store := newBindingStore()
	g := &ap.ActionGate{Del: store}
	res, err := g.BeforeExecute(context.Background(), ap.ActionEnvelope{
		TaskID: 42, SessionID: "sess-a", ToolName: "delete_file", Effect: ap.EffectDelete,
		Input:      json.RawMessage(`{"path":"/tmp/x"}`),
		TargetRefs: []string{"/tmp/x"},
		CallerKind: ap.CallerKindAgent, ApprovalID: "ap-forged",
	})
	if err != nil {
		t.Fatalf("闸核: %v", err)
	}
	if res.Decision != ap.DecisionDeny || !strings.Contains(res.Reason, "宿主回放注入") {
		t.Fatalf("agent 通道凭证注入应 deny: %+v", res)
	}
	if store.consumeCalls() != 0 {
		t.Fatalf("agent 伪造凭证不得触达核销: %d", store.consumeCalls())
	}
}

// TestActionGateReplayCredentialIgnoredWhenGateNotInstalled 钉闸门未装配时行为
// 不变：ctx 上带着凭证也照旧放行（不消费、不拒绝）。
func TestActionGateReplayCredentialIgnoredWhenGateNotInstalled(t *testing.T) {
	ResetActionGateForTest()
	t.Cleanup(ResetActionGateForTest)
	calls := 0
	pt := enforceToolPolicy(&gateFakeTool{name: "delete_file", called: &calls})
	rctx, ok := BeginActionGateReplay(context.Background(), "ap-none")
	if !ok {
		t.Fatal("凭证注入应成功")
	}
	if dec := pt.CheckPermissions(rctx, json.RawMessage(`{"path":"/tmp/x"}`), acperm.Context{Mode: acperm.ModeBypass}); dec.Behavior != acperm.Allow {
		t.Fatalf("未装闸应保持既有行为: %+v", dec)
	}
}

// TestActionGateWiringReplayRechecksCurrentPermission 钉 AUTO-48 的接线面：
//   - 回放不再短路：带删除凭证回放**非删除**工具被拒，且不触达核销（凭证不消耗）；
//   - 原样回放删除调用时，核销绑定的目标引用由闸核识别产出（接线层不再自己投影）。
func TestActionGateWiringReplayRechecksCurrentPermission(t *testing.T) {
	store := &gateFakeStore{approveID: "ap-wire-48", consumeOK: true}
	installGateForTest(t, store, 42)
	calls := 0
	pc := acperm.Context{Mode: acperm.ModeBypass}
	del := enforceToolPolicy(&gateFakeTool{name: "delete_file", called: &calls})
	reader := enforceToolPolicy(&gateFakeTool{name: "file_reader", called: &calls})

	// ① 拿删除凭证回放非删除工具 → 拒绝，且不得触达核销。
	rctx, ok := BeginActionGateReplay(context.Background(), "ap-wire-48")
	if !ok {
		t.Fatal("凭证注入应成功")
	}
	dec := reader.CheckPermissions(rctx, json.RawMessage(`{"path":"/tmp/x"}`), pc)
	if dec.Behavior != acperm.Deny || !strings.Contains(dec.Message, "不是删除") {
		t.Fatalf("带删除凭证回放非删除动作应拒绝: %+v", dec)
	}
	if len(store.consumeIDs) != 0 {
		t.Fatalf("非删除回放不得触达核销（凭证不消耗）: %v", store.consumeIDs)
	}

	// ② 原样回放删除调用 → 核销放行；目标引用由闸核产出。
	rctx2, ok := BeginActionGateReplay(context.Background(), "ap-wire-48")
	if !ok {
		t.Fatal("凭证注入应成功")
	}
	dec = del.CheckPermissions(rctx2, json.RawMessage(`{"path":"/tmp/r48"}`), pc)
	if dec.Behavior != acperm.Allow {
		t.Fatalf("原样回放应核销放行: %+v", dec)
	}
	if len(store.consumeIDs) != 1 {
		t.Fatalf("应恰核销一次: %v", store.consumeIDs)
	}
	if len(store.lastBind.TargetRefs) != 1 || store.lastBind.TargetRefs[0] != "/tmp/r48" {
		t.Fatalf("核销目标引用应由闸核识别产出: %+v", store.lastBind)
	}
	if calls != 0 {
		t.Fatalf("本用例只走 CheckPermissions，不应执行真实工具: %d", calls)
	}
}
