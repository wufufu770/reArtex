package agent

import (
	"context"
	"net/url"
	"testing"

	"github.com/Autumn-27/artex/traffic"
)

// TestArch22RunInfoIntentPassesToEgressProxy pins ③：RunInfo 的 IntentID 透传进
// 代理令牌；任务号不一致时不伪造意图（fail-closed）；旧调用不带意图仍兼容。
func TestArch22RunInfoIntentPassesToEgressProxy(t *testing.T) {
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: 9, ExplorationID: 3, IntentID: 42})
	taskID, intentID := egressRunIdentity(ctx, 9)
	if taskID != 9 || intentID != 42 {
		t.Fatalf("egressRunIdentity = %d,%d; want 9,42", taskID, intentID)
	}
	// 任务号与 RunInfo 不一致：只保留任务身份，不带外来意图。
	taskID, intentID = egressRunIdentity(ctx, 10)
	if taskID != 10 || intentID != 0 {
		t.Fatalf("不一致任务号带了意图: %d,%d", taskID, intentID)
	}

	taskID, intentID = egressRunIdentity(ctx, 9)
	raw := egressProxyURL("http://127.0.0.1:8788", taskID, intentID)
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	gotTask, gotIntent, ok := traffic.ParseEgressToken(u.User.Username())
	if !ok || gotTask != 9 || gotIntent != 42 {
		t.Fatalf("代理令牌解析 = %d,%d,%v; want 9,42,true", gotTask, gotIntent, ok)
	}
	env := proxyEnvWithIdentity("http://127.0.0.1:8788", "", taskID, intentID)
	if err := validateProxyEnv(env, "http://127.0.0.1:8788", taskID, intentID); err != nil {
		t.Fatalf("带意图的代理环境校验失败: %v", err)
	}
	if err := validateProxyEnv(env, "http://127.0.0.1:8788", taskID); err == nil {
		t.Fatal("带意图的代理环境不应通过旧版纯任务令牌校验")
	}
}
