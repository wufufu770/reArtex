package actionpolicy

// AUTO-59（A59-2）闸核侧验收：运行面身份三面（AgentKey / IntentID / WorkingDir）
// 的投影口径。钉住三条承诺：
//   - **两条腿同源**：建单腿（CreatePending 收 envelope）与回放腿（ConsumeApproval
//     收 binding）的三面都取自**本次封套**，同一运行面两条腿逐字相等；
//   - **入参 JSON 不得自报身份**：入参里的 agent_key / intent_id / working_dir 是
//     死字段，投影不解析它（采信入参等于让调用方伪造绑定）；
//   - **不兜底**：封套给空，两腿就投空（不填 "/"、不填进程 cwd、不填任务级目录、
//     不填零值冒充）。**闸核不新增任何 deny 分支**——空身份照样走原四步流（删除
//     照常 delete_pending），拒绝点在台账侧（db 的三条精确相等谓词与建单校验），
//     方向是删不了。

import (
	"context"
	"encoding/json"
	"testing"
)

// runIdentityEnv 造一个删除封套（身份三面由参数给，便于逐面篡改）。
func runIdentityEnv(input json.RawMessage, agentKey string, intentID int64, workingDir string) ActionEnvelope {
	return ActionEnvelope{
		TaskID:     42,
		SessionID:  "sess-1",
		ToolName:   "delete_file",
		Effect:     EffectDelete,
		Input:      input,
		AgentKey:   agentKey,
		IntentID:   intentID,
		WorkingDir: workingDir,
	}
}

// identityTestGate 造一台吃测试桩的闸（scope 直通：scope 腿口径不在本卡范围）。
func identityTestGate(store DeleteApprovalStore) *ActionGate {
	return &ActionGate{
		Scope: func(context.Context, ActionEnvelope) error { return nil },
		Del:   store,
	}
}

// TestGateRunIdentityProjectedFromEnvelopeBothLegs 钉「两条腿同源」：建单腿收到的
// 封套三面与回放腿投影出的绑定三面逐字相等，且都等于本次封套给的值。
func TestGateRunIdentityProjectedFromEnvelopeBothLegs(t *testing.T) {
	ctx := context.Background()
	input := json.RawMessage(`{"path":"/work/intent-7/out.bin"}`)
	store := &fakeDeleteStore{approveID: "ap-identity-1", consumeOK: true}
	gate := identityTestGate(store)

	// ① 建单腿：封套 → CreatePending（收 envelope）。
	res, err := gate.BeforeExecute(ctx, runIdentityEnv(input, "worker", 7, "/work/intent-7"))
	if err != nil {
		t.Fatalf("建单腿不得报错: %v", err)
	}
	if res.Decision != DecisionDeletePending {
		t.Fatalf("删除应转 delete_pending（闸核不因身份做新判定）: %+v", res)
	}
	if store.lastEnv.AgentKey != "worker" || store.lastEnv.IntentID != 7 || store.lastEnv.WorkingDir != "/work/intent-7" {
		t.Fatalf("建单腿应收到封套三面: agent=%q intent=%d dir=%q",
			store.lastEnv.AgentKey, store.lastEnv.IntentID, store.lastEnv.WorkingDir)
	}

	// ② 回放腿：同一封套（+ 凭证、operator）→ ConsumeApproval（收 binding）。
	replayEnv := runIdentityEnv(input, "worker", 7, "/work/intent-7")
	replayEnv.CallerKind = "operator"
	replayEnv.ApprovalID = "ap-identity-1"
	res, err = gate.BeforeExecute(ctx, replayEnv)
	if err != nil {
		t.Fatalf("回放腿不得报错: %v", err)
	}
	if res.Decision != DecisionAllow {
		t.Fatalf("同身份回放应放行（桩返回核销成功）: %+v", res)
	}
	if bind := store.lastBind; bind.AgentKey != "worker" || bind.IntentID != 7 || bind.WorkingDir != "/work/intent-7" {
		t.Fatalf("回放腿应投影封套三面: agent=%q intent=%d dir=%q",
			bind.AgentKey, bind.IntentID, bind.WorkingDir)
	}

	// ③ 两条腿逐面相等（同源）。
	if store.lastBind.AgentKey != store.lastEnv.AgentKey ||
		store.lastBind.IntentID != store.lastEnv.IntentID ||
		store.lastBind.WorkingDir != store.lastEnv.WorkingDir {
		t.Fatalf("两条腿的三面必须同源: create={%q %d %q} consume={%q %d %q}",
			store.lastEnv.AgentKey, store.lastEnv.IntentID, store.lastEnv.WorkingDir,
			store.lastBind.AgentKey, store.lastBind.IntentID, store.lastBind.WorkingDir)
	}

	// ④ digest 与目标引用口径未变（不因新增三面而改动）。
	if store.lastDigest != InputDigest(input) {
		t.Fatalf("建单 digest 口径必须仍是入参摘要: %q", store.lastDigest)
	}
	if store.lastBind.Digest != InputDigest(input) {
		t.Fatalf("回放 digest 口径必须仍是入参摘要: %q", store.lastBind.Digest)
	}
}

// TestGateRunIdentityIgnoresInputJSON 钉「身份不由调用方自报」：入参里塞满
// agent_key / intent_id / working_dir 伪造值，两条腿投影的仍是封套给的身份。
func TestGateRunIdentityIgnoresInputJSON(t *testing.T) {
	ctx := context.Background()
	forged := json.RawMessage(`{"path":"/work/intent-7/out.bin","agent_key":"planner","intent_id":99,"working_dir":"/etc"}`)

	// 前置：入参里的伪造字段不影响动作识别（识别面按 path 判删除）。
	class, targets, err := ClassifyAction(ToolMeta{Name: "delete_file", Effect: EffectDelete}, forged)
	if err != nil || class != ActionDelete {
		t.Fatalf("前置：入参应仍识别为删除: class=%v err=%v", class, err)
	}
	if len(targets) == 0 {
		t.Fatal("前置：应识别出目标引用")
	}

	store := &fakeDeleteStore{approveID: "ap-identity-2", consumeOK: true}
	gate := identityTestGate(store)

	if res, err := gate.BeforeExecute(ctx, runIdentityEnv(forged, "worker", 7, "/work/intent-7")); err != nil ||
		res.Decision != DecisionDeletePending {
		t.Fatalf("建单腿: %v %+v", err, res)
	}
	if store.lastEnv.AgentKey != "worker" || store.lastEnv.IntentID != 7 || store.lastEnv.WorkingDir != "/work/intent-7" {
		t.Fatalf("建单腿身份被入参伪造值污染: agent=%q intent=%d dir=%q",
			store.lastEnv.AgentKey, store.lastEnv.IntentID, store.lastEnv.WorkingDir)
	}

	replayEnv := runIdentityEnv(forged, "worker", 7, "/work/intent-7")
	replayEnv.CallerKind = "operator"
	replayEnv.ApprovalID = "ap-identity-2"
	if res, err := gate.BeforeExecute(ctx, replayEnv); err != nil || res.Decision != DecisionAllow {
		t.Fatalf("回放腿: %v %+v", err, res)
	}
	if bind := store.lastBind; bind.AgentKey != "worker" || bind.IntentID != 7 || bind.WorkingDir != "/work/intent-7" {
		t.Fatalf("回放腿身份被入参伪造值污染: agent=%q intent=%d dir=%q",
			bind.AgentKey, bind.IntentID, bind.WorkingDir)
	}
}

// TestGateRunIdentityEmptyIsNotDefaulted 钉「空值不兜底」：封套三面为空，两腿就投
// 空（不是 "/"、不是进程 cwd、不是任务级目录、不是 0 冒充）。台账替身按真实台账
// 语义返回「核销不命中」⇒ deny——**拒绝点是台账谓词**，闸核本身没有新增分支。
func TestGateRunIdentityEmptyIsNotDefaulted(t *testing.T) {
	ctx := context.Background()
	input := json.RawMessage(`{"path":"/work/intent-7/out.bin"}`)

	// 建单腿：闸核照原四步流转 delete_pending（不因空身份提前 deny），空值原样下传。
	createStore := &fakeDeleteStore{approveID: "ap-identity-3"}
	gate := identityTestGate(createStore)
	res, err := gate.BeforeExecute(ctx, runIdentityEnv(input, "", 0, ""))
	if err != nil || res.Decision != DecisionDeletePending {
		t.Fatalf("空身份不得改变闸核既有判定: %v %+v", err, res)
	}
	if createStore.lastEnv.AgentKey != "" || createStore.lastEnv.IntentID != 0 || createStore.lastEnv.WorkingDir != "" {
		t.Fatalf("空身份必须原样下传，不得兜底: agent=%q intent=%d dir=%q",
			createStore.lastEnv.AgentKey, createStore.lastEnv.IntentID, createStore.lastEnv.WorkingDir)
	}

	// 回放腿：绑定同样投空；台账 0 行 ⇒ deny（模拟真实台账的精确相等谓词）。
	replayStore := &fakeDeleteStore{approveID: "ap-identity-3", consumeOK: false}
	gate = identityTestGate(replayStore)
	replayEnv := runIdentityEnv(input, "", 0, "")
	replayEnv.CallerKind = "operator"
	replayEnv.ApprovalID = "ap-identity-3"
	res, err = gate.BeforeExecute(ctx, replayEnv)
	if err != nil {
		t.Fatalf("回放腿不得报错: %v", err)
	}
	if res.Decision != DecisionDeny {
		t.Fatalf("空身份回放必须 deny（台账谓词失配）: %+v", res)
	}
	if bind := replayStore.lastBind; bind.AgentKey != "" || bind.IntentID != 0 || bind.WorkingDir != "" {
		t.Fatalf("回放绑定不得兜底身份: agent=%q intent=%d dir=%q",
			bind.AgentKey, bind.IntentID, bind.WorkingDir)
	}
}

// TestGateRunIdentityBindingFollowsReplayEnvelopePerFace 钉「投影是**本次封套**的
// 纯函数」：建单腿用身份 A，回放腿用逐面只改**一面**的身份 B（其余两面与 A 逐字
// 相同）⇒ 回放绑定必须在**那一面**变成 B 的值、另两面仍是 A 的值。
//
// 这排除三种走样（任一成立都会让跨身份借用重新成立）：
//   - 把建单时的三面缓存/复用给回放腿（绑定会整体退回 A）；
//   - 从台账行反查身份（此处无台账行可查，回放绑定会多出 A 的值）；
//   - 三面里漏投一面（漏投的那面会退回零值/建单值，等于该面失效）。
//
// 台账替身按 consumeOK=true 应答，故本节只验投影口径；「失配 ⇒ 0 行 ⇒ 拒绝」的
// 台账判定归 db 侧 T4/T5/T6/T8/T9。
func TestGateRunIdentityBindingFollowsReplayEnvelopePerFace(t *testing.T) {
	ctx := context.Background()
	input := json.RawMessage(`{"path":"/work/intent-9/out.bin"}`)
	const (
		createAgent  = "worker"
		createIntent = int64(9)
		createDir    = "/work/intent-9"
	)

	cases := []struct {
		name       string
		agentKey   string
		intentID   int64
		workingDir string
	}{
		{"只换 agent_key", "auditor", createIntent, createDir},
		{"只换 intent_id", createAgent, createIntent + 1, createDir},
		{"只换 working_dir", createAgent, createIntent, "/work"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &fakeDeleteStore{approveID: "ap-identity-face", consumeOK: true}
			gate := identityTestGate(store)

			// ① 建单腿：身份 A（三面齐全 ⇒ 转 delete_pending）。
			if res, err := gate.BeforeExecute(ctx,
				runIdentityEnv(input, createAgent, createIntent, createDir)); err != nil ||
				res.Decision != DecisionDeletePending {
				t.Fatalf("建单腿: %v %+v", err, res)
			}

			// ② 回放腿：身份 B（逐面只改一面）。
			replayEnv := runIdentityEnv(input, c.agentKey, c.intentID, c.workingDir)
			replayEnv.CallerKind = "operator"
			replayEnv.ApprovalID = "ap-identity-face"
			if res, err := gate.BeforeExecute(ctx, replayEnv); err != nil || res.Decision != DecisionAllow {
				t.Fatalf("回放腿: %v %+v", err, res)
			}

			// ③ 绑定如实投影本次封套（不是建单身份、不是零值）。
			bind := store.lastBind
			if bind.AgentKey != c.agentKey || bind.IntentID != c.intentID || bind.WorkingDir != c.workingDir {
				t.Fatalf("回放绑定必须如实投影本次封套: agent=%q intent=%d dir=%q",
					bind.AgentKey, bind.IntentID, bind.WorkingDir)
			}
			// 自检：绑定与建单身份**恰好差一面**（只差被改的那一面）。
			diff := 0
			if bind.AgentKey != createAgent {
				diff++
			}
			if bind.IntentID != createIntent {
				diff++
			}
			if bind.WorkingDir != createDir {
				diff++
			}
			if diff != 1 {
				t.Fatalf("用例必须只改一面，实际差 %d 面（改多了就证明不了是哪一面在跟着封套走）", diff)
			}
			// ④ 回放腿不得反向污染建单腿的投影（建单腿收到的仍是 A）。
			if store.lastEnv.AgentKey != createAgent || store.lastEnv.IntentID != createIntent ||
				store.lastEnv.WorkingDir != createDir {
				t.Fatalf("建单腿身份被回放污染: agent=%q intent=%d dir=%q",
					store.lastEnv.AgentKey, store.lastEnv.IntentID, store.lastEnv.WorkingDir)
			}
		})
	}
}
