package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// 任务 1.6 钉断言：两层熔断 + 软警告进模型上下文 + ResetOnProgress 严格清零。
//
// 全部断言先于实现落地（红→绿）；不放宽 1.1–1.5 既有阈值与 fail-closed。

func TestLoopGuardNormalizedTargetBlocksMicroTweakBypass(t *testing.T) {
	// 第二层归一目标签名 sha256(tool_name + method + normalized_host_path)：
	// 微调 query/无关参数、颠倒参数键序、换高基数路径 id 都不得绕过。
	g := NewLoopGuard()
	inputs := []string{
		`{"url":"https://api.example.com/api/users/123?ts=1&page=2","header":"A","method":"GET"}`,
		`{"method":"GET","header":"B","url":"https://api.example.com/api/users/456?page=2&ts=999"}`,
		`{"url":"HTTPS://API.EXAMPLE.COM:443/api/users/789?nonce=xyz","method":"GET","header":"C"}`,
	}
	for i, raw := range inputs {
		v := g.Observe("http_probe", []byte(raw))
		switch i {
		case 0:
			if v.Block || v.Warn {
				t.Fatalf("第 1 次归一目标调用应放行: %+v", v)
			}
		case 1:
			if v.Block || !v.Warn {
				t.Fatalf("第 2 次不同无关参数应放行并软警告: %+v", v)
			}
			if v.Layer != 2 {
				t.Fatalf("软警告应来自第二层归一目标层，got layer=%d", v.Layer)
			}
		case 2:
			if !v.Block {
				t.Fatalf("第 3 次微调绕过应被第二层硬拦: %+v", v)
			}
			if v.Layer != 2 || !v.SwitchIntent {
				t.Fatalf("第二层连击至 3 次应标记挂起当前意图并切换方向: %+v", v)
			}
		}
	}
	if !g.ShouldSwitchIntent() {
		t.Fatal("第二层连续 3 次应触发切换方向判定")
	}
	// 真正不同的目标（主机/路径不同）不受影响。
	if v := g.Observe("http_probe", []byte(`{"url":"https://api.example.com/api/admin","method":"GET"}`)); v.Block {
		t.Fatalf("不同目标不应被拦: %+v", v)
	}
}

func TestLoopGuardRunnerAppendsWarningToToolResult(t *testing.T) {
	// 连续相同 2 次的提醒必须追加到工具返回值尾部（进入模型上下文），
	// 不再只是 log.Printf 的人可见降级。
	g := NewLoopGuard()
	r := NewLoopGuardRunner(nil, g)
	ctx := WithLoopGuard(t.Context(), g)
	tool := loopguardResultWrap(actool.Build(actool.Spec{
		Name:   "http_probe",
		Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			return actool.Text("probe ok"), nil
		},
	}))
	in := []byte(`{"url":"https://a.example.com/login","method":"POST"}`)
	for i := 0; i < 2; i++ {
		if block, _, _ := r.PreToolUse(ctx, "http_probe", in); block {
			t.Fatalf("第 %d 次不应拦", i+1)
		}
		res, err := tool.Call(ctx, in, &actool.ToolContext{})
		if err != nil {
			t.Fatalf("工具调用失败: %v", err)
		}
		flat := res.Flatten()
		if !strings.HasSuffix(strings.TrimSpace(flat), "probe ok") && i == 0 {
			t.Fatalf("第 1 次结果不应有提醒: %q", flat)
		}
		if i == 1 {
			if !strings.Contains(flat, "\n\n[loopguard]") || !strings.Contains(flat, "换策略") {
				t.Fatalf("第 2 次提醒必须追加到工具返回值尾部: %q", flat)
			}
		}
	}
}

func TestLoopGuardResetOnProgressOnlyForNewDedupNode(t *testing.T) {
	g := NewLoopGuard()
	in := []byte(`{"command":"curl http://x"}`)
	for i := 0; i < 2; i++ {
		_ = g.Observe("Bash", in)
	}
	_ = g.Observe("Bash", in) // 第 3 次硬拦（blocked=1）
	if g.BlockedCount() != 1 {
		t.Fatalf("硬拦计数应为 1，got %d", g.BlockedCount())
	}

	// 新去重事实/资产节点 ⇒ 清零（per-run 内，无跨 run 持久化）。
	if !g.ResetOnProgress("fact:42") {
		t.Fatal("新事实节点应触发清零")
	}
	if g.BlockedCount() != 0 {
		t.Fatalf("清零后硬拦计数应为 0，got %d", g.BlockedCount())
	}
	if v := g.Observe("Bash", in); v.Block || v.Warn {
		t.Fatalf("清零后同签名第 1 次应放行且无警告: %+v", v)
	}

	// 同一去重节点重复写入不二次清零；纯备注 (record_progress) 路径不调用钩子 ⇒ 不清零。
	_ = g.Observe("Bash", in) // warn
	_ = g.Observe("Bash", in) // block
	if g.ResetOnProgress("fact:42") {
		t.Fatal("重复的去重节点不得再次清零")
	}
	if g.BlockedCount() != 1 {
		t.Fatalf("重复节点不应清零硬拦计数，got %d", g.BlockedCount())
	}
}

func TestLoopGuardProgressToolWrapperClearsOnlyNewNode(t *testing.T) {
	g := NewLoopGuard()
	ctx := WithLoopGuard(t.Context(), g)
	r := NewLoopGuardRunner(nil, g)
	in := []byte(`{"summary":"note only"}`)
	for i := 0; i < 3; i++ {
		_, _, _ = r.PreToolUse(ctx, "record_progress", in)
	}
	noteTool := loopguardResultWrap(actool.Build(actool.Spec{
		Name: "record_progress",
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			return actool.Text("progress recorded"), nil
		},
	}))
	if _, err := noteTool.Call(ctx, in, &actool.ToolContext{}); err != nil {
		t.Fatal(err)
	}
	if g.BlockedCount() != 1 {
		t.Fatalf("纯备注 record_progress 不得清零熔断: blocked=%d", g.BlockedCount())
	}

	factTool := loopguardResultWrap(actool.Build(actool.Spec{
		Name: "record_fact",
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			return actool.Text("fact recorded: 101"), nil
		},
	}))
	if _, err := factTool.Call(ctx, []byte(`{"summary":"new fact"}`), &actool.ToolContext{}); err != nil {
		t.Fatal(err)
	}
	if g.BlockedCount() != 0 {
		t.Fatalf("写入新事实节点应清零熔断: blocked=%d", g.BlockedCount())
	}
}

func TestLoopGuardRunnerHaltsAndSwitchesDirectionOnTargetStreak(t *testing.T) {
	inner := &stubHookRunner{}
	r := NewLoopGuardRunner(inner, NewLoopGuard())
	inputs := [][]byte{
		[]byte(`{"url":"https://api.example.com/api/users/123?ts=1","method":"GET","header":"A"}`),
		[]byte(`{"header":"B","method":"GET","url":"https://api.example.com/api/users/456?ts=2"}`),
		[]byte(`{"url":"https://api.example.com/api/users/789?nonce=zzz","method":"GET","header":"C"}`),
	}
	for _, in := range inputs {
		_, _, _ = r.PreToolUse(t.Context(), "http_probe", in)
	}
	prevent, _, msg := r.Stop(t.Context(), nil)
	if !prevent {
		t.Fatal("归一目标层连续 3 次应在 Stop 边界挂起当前意图")
	}
	if !strings.Contains(msg, "切换方向") || !strings.Contains(msg, "下一意图") {
		t.Fatalf("挂起消息应明确切换方向/下一意图: %q", msg)
	}
}
