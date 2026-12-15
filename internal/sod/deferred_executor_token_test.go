package sod

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 这组用例钉住 0.18.50 的延迟转发执行凭证修复：
// 外层 ExecuteExtraTool 被批准后，内层工具（deferred.Run 直调、ctx 继承受管
// 路径、被 WrapExecutor 包着）必须能消费到四元组匹配的一次性凭证。
// 反向腿同样重要：deny / needs_review / 坏载荷不补铸；内层键不可转让、不可重放。

func approveDeferred(t *testing.T, env *sodE2E, outer []byte) []byte {
	t.Helper()
	block, msg, updated := env.chain.PreToolUse(env.ctx, "ExecuteExtraTool", outer)
	if block {
		t.Fatalf("期望外层延迟转发被放行, 却被拒: %s", msg)
	}
	return updated
}

// 1. 外层批 ⇒ 内层键可消费（内层执行器 Take 成功，底层工具真执行）。
func TestDeferredApproveMintsConsumableInnerToken(t *testing.T) {
	env := newSoDE2E(t, sodE2EOptions{})
	outer := []byte(`{"tool_name":"record_cell","params":{"cell":"c1","value":"v"}}`)
	approveDeferred(t, env, outer)

	inner := &countingTool{name: "record_cell"}
	exec := WrapExecutor(inner, env.tokens, true)
	params := json.RawMessage(`{"cell":"c1","value":"v"}`)
	res, err := exec.Call(env.ctx, params, nil)
	if err != nil {
		t.Fatalf("内层执行出错: %v", err)
	}
	if res.IsError {
		t.Fatalf("内层执行被拒（内层凭证缺失）: %s", res.Flatten())
	}
	if inner.calls != 1 {
		t.Fatalf("底层内层工具被调用 %d 次, 期望 1 次", inner.calls)
	}
	if string(inner.inputs[0]) != string(params) {
		t.Fatalf("底层工具收到的入参 = %q, 期望 %q", inner.inputs[0], params)
	}
}

// 2. 外层拒（deny / needs_review）⇒ 内层键不存在，内层执行器拒绝。
func TestDeferredDenyOrNeedsReviewMintsNoInnerToken(t *testing.T) {
	cases := []struct {
		name    string
		opts    sodE2EOptions
		payload []byte
		inner   string
		params  string
	}{
		{
			name:    "deny",
			opts:    sodE2EOptions{scopeInScope: false},
			payload: []byte(`{"tool_name":"insert_assets","params":{"host":"a.example.test"}}`),
			inner:   "insert_assets",
			params:  `{"host":"a.example.test"}`,
		},
		{
			name:    "needs_review",
			opts:    sodE2EOptions{scopeInScope: true, anomaly: true},
			payload: []byte(`{"tool_name":"insert_assets","params":{"host":"a.example.test"}}`),
			inner:   "insert_assets",
			params:  `{"host":"a.example.test"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newSoDE2E(t, tc.opts)
			block, msg, _ := env.chain.PreToolUse(env.ctx, "ExecuteExtraTool", tc.payload)
			if !block {
				t.Fatalf("期望外层被拒/复核, 却被放行: %s", msg)
			}

			inner := &countingTool{name: tc.inner}
			exec := WrapExecutor(inner, env.tokens, true)
			res, err := exec.Call(env.ctx, json.RawMessage(tc.params), nil)
			if err != nil {
				t.Fatalf("内层执行出错: %v", err)
			}
			if !res.IsError {
				t.Fatal("外层被拒/复核时内层工具不得执行")
			}
			if inner.calls != 0 {
				t.Fatalf("底层工具被调用 %d 次, 期望 0 次", inner.calls)
			}
			if env.tokens.Take(CanonicalDigest([]byte(tc.params)), env.taskID, "worker", tc.inner) {
				t.Fatal("deny/needs_review 路径不得铸内层凭证")
			}
		})
	}
}

// 3. 载荷坏 / tool_name 为空 ⇒ 不铸内层键（且外层被正常裁决）。
func TestDeferredBadPayloadMintsNoInnerToken(t *testing.T) {
	cases := []struct {
		name       string
		payload    []byte
		candTool   string
		candParams []byte
	}{
		{
			name:       "broken_json",
			payload:    []byte(`{broken`),
			candTool:   "ExecuteExtraTool",
			candParams: []byte(`{}`),
		},
		{
			name:       "empty_tool_name",
			payload:    []byte(`{"tool_name":"","params":{"a":1}}`),
			candTool:   "ExecuteExtraTool",
			candParams: []byte(`{"a":1}`),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newSoDE2E(t, sodE2EOptions{scopeInScope: true})
			approveDeferred(t, env, tc.payload)

			// 外层凭证确实铸了（证明走的是 approve 路径），只是没有补铸内层键。
			if !env.tokens.Take(CanonicalDigest(tc.payload), env.taskID, "worker", "ExecuteExtraTool") {
				t.Fatal("外层放行凭证应当存在")
			}
			if env.tokens.Take(CanonicalDigest(tc.candParams), env.taskID, "worker", tc.candTool) {
				t.Fatalf("%s: 解不出内层名时不得补铸内层凭证", tc.name)
			}
			if _, _, ok := deferredInnerCall("ExecuteExtraTool", tc.payload); ok {
				t.Fatalf("%s: deferredInnerCall 应返回 ok=false", tc.name)
			}
		})
	}
}

// 4. params 缺省 ⇒ 按 {} 铸键且与执行器口径一致。
func TestDeferredMissingParamsDefaultsToEmptyObject(t *testing.T) {
	env := newSoDE2E(t, sodE2EOptions{})
	outer := []byte(`{"tool_name":"record_cell"}`)
	approveDeferred(t, env, outer)

	name, params, ok := deferredInnerCall("ExecuteExtraTool", outer)
	if !ok || name != "record_cell" || string(params) != "{}" {
		t.Fatalf("deferredInnerCall = (%q, %q, %v), 期望 (record_cell, {}, true)", name, params, ok)
	}

	inner := &countingTool{name: "record_cell"}
	exec := WrapExecutor(inner, env.tokens, true)
	res, err := exec.Call(env.ctx, json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("内层执行出错: %v", err)
	}
	if res.IsError {
		t.Fatalf("params 缺省时内层执行被拒: %s", res.Flatten())
	}
	if inner.calls != 1 {
		t.Fatalf("底层工具被调用 %d 次, 期望 1 次", inner.calls)
	}
	if string(inner.inputs[0]) != "{}" {
		t.Fatalf("底层工具收到的入参 = %q, 期望 {}", inner.inputs[0])
	}
}

// 5. hook 改写载荷（updated 非空）⇒ 内层键与执行字节一致。
func TestDeferredInnerTokenFollowsHookUpdatedPayload(t *testing.T) {
	original := []byte(`{"tool_name":"record_cell","params":{"cell":"old"}}`)
	updated := []byte(`{"tool_name":"record_cell","params":{"cell":"new"}}`)
	env := newSoDE2E(t, sodE2EOptions{innerUpdated: updated})

	got := approveDeferred(t, env, original)
	if string(got) != string(updated) {
		t.Fatalf("链返回的改写字节 = %q, 期望 %q", got, updated)
	}

	inner := &countingTool{name: "record_cell"}
	exec := WrapExecutor(inner, env.tokens, true)

	// 旧 params 不得命中（内层键必须从改写后的字节解出）。
	resOld, err := exec.Call(env.ctx, json.RawMessage(`{"cell":"old"}`), nil)
	if err != nil {
		t.Fatalf("旧参数执行出错: %v", err)
	}
	if !resOld.IsError {
		t.Fatal("按改写前 params 铸造的凭证不得存在")
	}
	if inner.calls != 0 {
		t.Fatalf("旧参数下底层工具被调用 %d 次, 期望 0 次", inner.calls)
	}

	// 新 params 必须可消费并真正执行。
	resNew, err := exec.Call(env.ctx, json.RawMessage(`{"cell":"new"}`), nil)
	if err != nil {
		t.Fatalf("新参数执行出错: %v", err)
	}
	if resNew.IsError {
		t.Fatalf("改写后字节对应的内层凭证应可消费: %s", resNew.Flatten())
	}
	if inner.calls != 1 {
		t.Fatalf("底层工具被调用 %d 次, 期望 1 次", inner.calls)
	}
}

// 6 + 7. 内层键不可转让（换 task/agent/工具名/params 全部查不到）且不可重放。
func TestDeferredInnerTokenNonTransferableAndSingleUse(t *testing.T) {
	env := newSoDE2E(t, sodE2EOptions{})
	outer := []byte(`{"tool_name":"record_cell","params":{"cell":"c1"}}`)
	approveDeferred(t, env, outer)

	params := []byte(`{"cell":"c1"}`)
	digest := CanonicalDigest(params)
	if env.tokens.Take(digest, env.taskID+1, "worker", "record_cell") {
		t.Fatal("内层凭证可换 taskID 使用（应不可转让）")
	}
	if env.tokens.Take(digest, env.taskID, "other-agent", "record_cell") {
		t.Fatal("内层凭证可换 agent 使用（应不可转让）")
	}
	if env.tokens.Take(digest, env.taskID, "worker", "other_tool") {
		t.Fatal("内层凭证可换内层工具名使用（应不可转让）")
	}
	if env.tokens.Take(CanonicalDigest([]byte(`{"cell":"c2"}`)), env.taskID, "worker", "record_cell") {
		t.Fatal("内层凭证可换 params 使用（应不可转让）")
	}

	// 上述失败不得消耗有效凭证；正确四元组第一次可用，第二次（重放）必失败。
	if !env.tokens.Take(digest, env.taskID, "worker", "record_cell") {
		t.Fatal("四元组全等的内层凭证应当可消费")
	}
	if env.tokens.Take(digest, env.taskID, "worker", "record_cell") {
		t.Fatal("内层凭证可重放（第二次使用必须失败）")
	}
}

// 8. 人工改判（approve 的另一处 Mint）也必须补铸内层键。
func TestDeferredManualOverrideMintsConsumableInnerToken(t *testing.T) {
	env := newSoDE2E(t, sodE2EOptions{scopeInScope: false})
	outer := []byte(`{"tool_name":"record_cell","params":{"cell":"ov"}}`)
	if _, err := env.db.CreateSodManualOverride(&db.SodManualOverride{
		ToolKey:       "ExecuteExtraTool",
		TaskID:        env.taskID,
		AgentKey:      "worker",
		PayloadDigest: CanonicalDigest(outer),
		Scope:         "once",
		Reason:        "test manual override",
		CreatedBy:     "test",
	}); err != nil {
		t.Fatalf("登记人工改判凭据失败: %v", err)
	}

	approveDeferred(t, env, outer)

	inner := &countingTool{name: "record_cell"}
	exec := WrapExecutor(inner, env.tokens, true)
	res, err := exec.Call(env.ctx, json.RawMessage(`{"cell":"ov"}`), nil)
	if err != nil {
		t.Fatalf("内层执行出错: %v", err)
	}
	if res.IsError {
		t.Fatalf("人工改判放行后内层执行被拒: %s", res.Flatten())
	}
	if inner.calls != 1 {
		t.Fatalf("底层工具被调用 %d 次, 期望 1 次", inner.calls)
	}
}

// 补充：内层工具在放行清单里（执行器不套装饰器）⇒ 跳过补铸，不产生无谓凭证。
func TestDeferredAllowlistedInnerSkipsMint(t *testing.T) {
	env := newSoDE2E(t, sodE2EOptions{})
	outer := []byte(`{"tool_name":"record_fact","params":{"fact":"f1"}}`)
	approveDeferred(t, env, outer)

	if GatedTool("record_fact") {
		t.Fatal("前置：record_fact 应在放行清单内")
	}
	if env.tokens.Take(CanonicalDigest([]byte(`{"fact":"f1"}`)), env.taskID, "worker", "record_fact") {
		t.Fatal("放行清单内层工具不应被补铸凭证")
	}
	if !strings.Contains(string(outer), "record_fact") {
		t.Fatal("用例构造错误")
	}
}
