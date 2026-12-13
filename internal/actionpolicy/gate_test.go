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
		Input: delInput, TargetRefs: []string{"/tmp/secret.txt"},
		CallerKind: "operator", ApprovalID: "ap-123",
	}
	store = &fakeDeleteStore{consumeOK: true}
	gateOK = &ActionGate{Del: store}
	res, err = gateOK.BeforeExecute(ctx, replayEnv)
	if err != nil || res.Decision != DecisionAllow {
		t.Fatalf("宿主回放核销通过应 allow: res=%v err=%v", res.String(), err)
	}
	if len(store.consumedIDs) != 1 || store.consumedIDs[0] != "ap-123" {
		t.Fatalf("回放应核销凭证 ap-123: %v", store.consumedIDs)
	}
	// AUTO-47：核销必须带全绑定（任务/会话/工具/目标/digest），缺一项即不可核销。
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
	gateOK = &ActionGate{Del: store}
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
