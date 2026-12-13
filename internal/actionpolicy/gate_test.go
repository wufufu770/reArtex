package actionpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// fakeDeleteStore 是 DeleteApprovalStore 测试桩：记录调用并按脚本应答。
type fakeDeleteStore struct {
	createCalls int
	lastTargets []string
	lastDigest  string
	lastEnv     ActionEnvelope
	approveID   string
	createErr   error
	consumeOK   bool
	consumeErr  error
	consumedIDs []string
	lastBind    ApprovalBinding
}

func (f *fakeDeleteStore) CreatePending(ctx context.Context, a ActionEnvelope, targets []string, digest string) (string, error) {
	f.createCalls++
	f.lastTargets = targets
	f.lastDigest = digest
	f.lastEnv = a
	if f.createErr != nil {
		return "", f.createErr
	}
	return f.approveID, nil
}

func (f *fakeDeleteStore) ConsumeApproval(ctx context.Context, approvalID string, bind ApprovalBinding) (bool, error) {
	f.consumedIDs = append(f.consumedIDs, approvalID)
	f.lastBind = bind
	if f.consumeErr != nil {
		return false, f.consumeErr
	}
	return f.consumeOK, nil
}

// TestActionGateBeforeExecute 钉住四步流：scope 越界 deny / 识别失败 deny /
// 删除 pending / 非删除 allow / 宿主回放核销 / fail-closed 装配缺失。
func TestActionGateBeforeExecute(t *testing.T) {
	ctx := context.Background()
	delMeta := ToolMeta{Name: "delete_file", Effect: EffectDelete}
	delInput := json.RawMessage(`{"path":"/tmp/secret.txt"}`)
	// passScope 是直通 Scope 校验器（AUTO-48 起回放也必须真的调用闸核的 Scope 腿）。
	passScope := func(context.Context, ActionEnvelope) error { return nil }

	// ① scope 越界直接 deny（不透传错误、不建审批）。
	store := &fakeDeleteStore{}
	gate := &ActionGate{
		Scope: func(ctx context.Context, a ActionEnvelope) error { return errors.New("越界: 超出任务 scope") },
		Del:   store,
	}
	res, err := gate.BeforeExecute(ctx, ActionEnvelope{ToolName: "read_file", Effect: EffectRead})
	if err != nil || res.Decision != DecisionDeny || res.Reason != "越界: 超出任务 scope" {
		t.Fatalf("scope 越界应 deny: res=%v err=%v", res.String(), err)
	}
	if store.createCalls != 0 {
		t.Fatal("scope 越界不得触达审批存储")
	}

	// ② 识别失败 deny（fail-closed）：元数据缺名。
	gateOK := &ActionGate{
		Scope: func(ctx context.Context, a ActionEnvelope) error { return nil },
		Del:   store,
	}
	res, err = gateOK.BeforeExecute(ctx, ActionEnvelope{ToolName: "", Effect: EffectWrite})
	if err != nil || res.Decision != DecisionDeny || res.Reason != "action cannot be classified" {
		t.Fatalf("识别失败应 deny: res=%v err=%v", res.String(), err)
	}

	// ③ 删除 → CreatePending → delete_pending（digest 精确绑定）。
	store = &fakeDeleteStore{approveID: "ap-123"}
	gateOK = &ActionGate{
		Scope: func(ctx context.Context, a ActionEnvelope) error { return nil },
		Del:   store,
	}
	res, err = gateOK.BeforeExecute(ctx, ActionEnvelope{TaskID: 7, ToolName: delMeta.Name, Effect: delMeta.Effect, Input: delInput})
	if err != nil || res.Decision != DecisionDeletePending || res.ApprovalID != "ap-123" {
		t.Fatalf("删除应 delete_pending: res=%v err=%v", res.String(), err)
	}
	if res.Reason != "删除操作等待用户确认；尚未执行" {
		t.Fatalf("pending 理由应为「等待用户确认尚未执行」: %s", res.Reason)
	}
	if store.lastDigest != InputDigest(delInput) {
		t.Fatal("审批应绑定精确入参 digest")
	}
	if len(store.lastTargets) != 1 || store.lastTargets[0] != "/tmp/secret.txt" {
		t.Fatalf("审批应携带目标引用: %v", store.lastTargets)
	}
	if store.lastEnv.TaskID != 7 {
		t.Fatal("审批应绑定任务 ID")
	}
	// 同一输入两次 → 两张独立 pending（不是永久 allowlist）。
	if _, err = gateOK.BeforeExecute(ctx, ActionEnvelope{ToolName: delMeta.Name, Effect: delMeta.Effect, Input: delInput}); err != nil {
		t.Fatal(err)
	}
	if store.createCalls != 2 {
		t.Fatalf("同一删除两次应产生两张 pending（一次一议）: %d", store.createCalls)
	}

	// ④ scope 内非删除动作 allow（不弹审批、不触存储）。
	before := store.createCalls
	res, err = gateOK.BeforeExecute(ctx, ActionEnvelope{ToolName: "edit_file", Effect: EffectWrite, Input: json.RawMessage(`{"path":"/tmp/a"}`)})
	if err != nil || res.Decision != DecisionAllow || res.Reason != "" {
		t.Fatalf("scope 内非删除应 allow: res=%v err=%v", res.String(), err)
	}
	if store.createCalls != before {
		t.Fatal("非删除动作不得触达审批存储")
	}

	// ⑤ 宿主回放：凭证核销通过 → allow；agent 通道注入凭证 deny；核销失败 deny。
	replayEnv := ActionEnvelope{
		TaskID: 7, SessionID: "sess-1", ToolName: delMeta.Name, Effect: delMeta.Effect,
		// TargetRefs 是调用方可填字段：AUTO-48 起核销绑定不采信它（闸核自己识别）。
		Input: delInput, TargetRefs: []string{"/tmp/caller-supplied-not-trusted"},
		CallerKind: "operator", ApprovalID: "ap-123",
	}
	store = &fakeDeleteStore{consumeOK: true}
	gateOK = &ActionGate{Scope: passScope, Del: store}
	res, err = gateOK.BeforeExecute(ctx, replayEnv)
	if err != nil || res.Decision != DecisionAllow {
		t.Fatalf("宿主回放核销通过应 allow: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != 1 || store.consumedIDs[0] != "ap-123" {
		t.Fatalf("回放应核销凭证 ap-123: %v", store.consumedIDs)
	}
	// AUTO-47：核销必须带全绑定（任务/会话/工具/目标/digest），缺一项即不可核销。
	// AUTO-48：目标引用由闸核识别产出（信封套自报值不被采信）。
	if store.lastBind.TaskID != 7 || store.lastBind.SessionID != "sess-1" ||
		store.lastBind.ToolName != delMeta.Name || store.lastBind.Digest != InputDigest(delInput) ||
		len(store.lastBind.TargetRefs) != 1 || store.lastBind.TargetRefs[0] != "/tmp/secret.txt" {
		t.Fatalf("核销应携带全绑定: %+v", store.lastBind)
	}
	agentForged := replayEnv
	agentForged.CallerKind = CallerKindAgent
	res, err = gateOK.BeforeExecute(ctx, agentForged)
	if err != nil || res.Decision != DecisionDeny {
		t.Fatalf("agent 通道注入凭证应 deny: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != 1 {
		t.Fatal("agent 伪造凭证不得触达核销")
	}
	store = &fakeDeleteStore{consumeOK: false}
	gateOK = &ActionGate{Scope: passScope, Del: store}
	if res, err = gateOK.BeforeExecute(ctx, replayEnv); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("核销失败应 deny: res=%v err=%v", res.String(), err)
	}

	// ⑥ fail-closed：Scope 未装配全 deny；Del 未装配删除 deny；CreatePending
	// 错误透传。
	gateBare := &ActionGate{Del: store}
	if res, err = gateBare.BeforeExecute(ctx, ActionEnvelope{ToolName: "ls", Effect: EffectRead}); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("scope 校验器未装配应 deny: res=%v err=%v", res.String(), err)
	}
	store = &fakeDeleteStore{}
	gateNoStore := &ActionGate{Scope: func(ctx context.Context, a ActionEnvelope) error { return nil }}
	if res, err = gateNoStore.BeforeExecute(ctx, ActionEnvelope{ToolName: delMeta.Name, Effect: delMeta.Effect, Input: delInput}); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("审批存储未装配删除应 deny: res=%v err=%v", res.String(), err)
	}
	store = &fakeDeleteStore{createErr: errors.New("db down")}
	gateOK = &ActionGate{Scope: func(ctx context.Context, a ActionEnvelope) error { return nil }, Del: store}
	if _, err = gateOK.BeforeExecute(ctx, ActionEnvelope{ToolName: delMeta.Name, Effect: delMeta.Effect, Input: delInput}); err == nil {
		t.Fatal("存储错误应透传（基础设施故障不伪装成决策）")
	}

	// ⑦ 旧任务兼容：空字段 envelope（历史任务无 SessionID/ScopeID 填充）照常流转。
	store = &fakeDeleteStore{approveID: "ap-legacy"}
	gateOK = &ActionGate{Scope: func(ctx context.Context, a ActionEnvelope) error { return nil }, Del: store}
	res, err = gateOK.BeforeExecute(ctx, ActionEnvelope{ToolName: "edit", Effect: EffectWrite, Input: json.RawMessage(`{}`)})
	if err != nil || res.Decision != DecisionAllow {
		t.Fatalf("旧任务空字段 envelope 应照常 allow: res=%v err=%v", res.String(), err)
	}
	// nil receiver 安全：零值闸不炸，fail-closed。
	var gateNil *ActionGate
	if res, err = gateNil.BeforeExecute(ctx, ActionEnvelope{ToolName: "ls"}); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("nil 闸应 fail-closed deny 不炸: res=%v err=%v", res.String(), err)
	}
}

// TestInputDigest 钉住 digest 精确性：一字节之差即失配。
func TestInputDigest(t *testing.T) {
	a := InputDigest(json.RawMessage(`{"path":"/tmp/a"}`))
	b := InputDigest(json.RawMessage(`{"path":"/tmp/a"}`))
	c := InputDigest(json.RawMessage(`{"path":"/tmp/b"}`))
	if a != b {
		t.Fatal("相同入参 digest 必须一致（审批精确绑定）")
	}
	if a == c {
		t.Fatal("不同入参 digest 不得相同")
	}
}

// TestActionGateReplayTwoPhase 钉 AUTO-48 的回放两段校验（顺序：先当前许可、后原子
// 核销）与「已批准不构成通行证」：
//   - 第 1 段真的重跑闸核自己的 Scope 校验器（可计数桩）与 ClassifyAction；
//   - 识别失败 / 识别为非删除 / Scope 越界 / 装配缺失 → 一律 deny，且**不消耗凭证**；
//   - 核销绑定的目标引用由闸核产出，不采信封套自报值；
//   - agent 通道注入凭证一律 deny 且不触达核销。
func TestActionGateReplayTwoPhase(t *testing.T) {
	ctx := context.Background()
	delMeta := ToolMeta{Name: "delete_file", Effect: EffectDelete}
	delInput := json.RawMessage(`{"path":"/tmp/secret.txt"}`)
	env := func() ActionEnvelope {
		return ActionEnvelope{
			TaskID: 7, SessionID: "sess-1", ToolName: delMeta.Name, Effect: delMeta.Effect,
			Input: delInput, TargetRefs: []string{"/tmp/caller-supplied-not-trusted"},
			CallerKind: "operator", ApprovalID: "ap-two-phase",
		}
	}

	// ① Scope 校验器真的被调用（计数桩），越界 → deny 且不消耗凭证。
	scopeCalls := 0
	store := &fakeDeleteStore{consumeOK: true}
	gate := &ActionGate{
		Scope: func(context.Context, ActionEnvelope) error {
			scopeCalls++
			return errors.New("越界: 目标已移出任务 scope")
		},
		Del: store,
	}
	res, err := gate.BeforeExecute(ctx, env())
	if err != nil || res.Decision != DecisionDeny || res.Reason != "越界: 目标已移出任务 scope" {
		t.Fatalf("回放时 scope 越界应 deny: res=%v err=%v", res.String(), err)
	}
	if scopeCalls != 1 {
		t.Fatalf("回放必须真的重跑闸核 Scope 校验器: %d", scopeCalls)
	}
	if len(store.consumedIDs) != 0 {
		t.Fatalf("前置检查失败不得消耗凭证: %v", store.consumedIDs)
	}

	// ② 识别失败（元数据缺名）→ deny，不消耗凭证。
	store = &fakeDeleteStore{consumeOK: true}
	gate = &ActionGate{Scope: func(context.Context, ActionEnvelope) error { return nil }, Del: store}
	bad := env()
	bad.ToolName = ""
	res, err = gate.BeforeExecute(ctx, bad)
	if err != nil || res.Decision != DecisionDeny || res.Reason != "action cannot be classified" {
		t.Fatalf("回放识别失败应 deny: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != 0 {
		t.Fatalf("识别失败不得消耗凭证: %v", store.consumedIDs)
	}

	// ③ 识别为非删除（拿删除凭证回放读取动作）→ deny，不消耗凭证。
	readEnv := env()
	readEnv.ToolName = "read_file"
	readEnv.Effect = EffectRead
	readEnv.Input = json.RawMessage(`{"path":"/tmp/secret.txt"}`)
	res, err = gate.BeforeExecute(ctx, readEnv)
	if err != nil || res.Decision != DecisionDeny {
		t.Fatalf("回放非删除动作应 deny: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != 0 {
		t.Fatalf("非删除回放不得消耗凭证: %v", store.consumedIDs)
	}

	// ④ 两段都过 → allow；绑定目标引用由闸核识别产出。
	scopeCalls = 0
	gate = &ActionGate{Scope: func(context.Context, ActionEnvelope) error { scopeCalls++; return nil }, Del: store}
	res, err = gate.BeforeExecute(ctx, env())
	if err != nil || res.Decision != DecisionAllow {
		t.Fatalf("两段校验通过应 allow: res=%v err=%v", res.String(), err)
	}
	if scopeCalls != 1 {
		t.Fatalf("放行前也必须重跑 Scope: %d", scopeCalls)
	}
	if len(store.consumedIDs) != 1 {
		t.Fatalf("两段都过才核销一次: %v", store.consumedIDs)
	}
	if len(store.lastBind.TargetRefs) != 1 || store.lastBind.TargetRefs[0] != "/tmp/secret.txt" {
		t.Fatalf("核销目标引用必须由闸核识别产出（不采信封套自报值）: %+v", store.lastBind)
	}

	// ⑤ 装配缺失 fail-closed：Scope 未装配 / Del 未装配 → deny，不消耗凭证。
	consumed := len(store.consumedIDs)
	bare := &ActionGate{Del: store}
	if res, err = bare.BeforeExecute(ctx, env()); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("Scope 未装配的回放应 deny: res=%v err=%v", res.String(), err)
	}
	noStore := &ActionGate{Scope: func(context.Context, ActionEnvelope) error { return nil }}
	if res, err = noStore.BeforeExecute(ctx, env()); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("Del 未装配的回放应 deny: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != consumed {
		t.Fatalf("装配缺失不得消耗凭证: %v", store.consumedIDs)
	}

	// ⑥ agent 通道一律 deny 且不触达核销。
	agentEnv := env()
	agentEnv.CallerKind = CallerKindAgent
	if res, err = gate.BeforeExecute(ctx, agentEnv); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("agent 通道注入凭证应 deny: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != consumed {
		t.Fatalf("agent 伪造凭证不得触达核销: %v", store.consumedIDs)
	}

	// ⑦ 核销失败（范围已变更/已核销/过期/失配）→ deny。
	denyStore := &fakeDeleteStore{consumeOK: false}
	denyGate := &ActionGate{Scope: func(context.Context, ActionEnvelope) error { return nil }, Del: denyStore}
	if res, err = denyGate.BeforeExecute(ctx, env()); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("核销失败应 deny: res=%v err=%v", res.String(), err)
	}
}
