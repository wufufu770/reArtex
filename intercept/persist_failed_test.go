package intercept

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// SD-4（0.18.34）：审批写库失败必须可观测（计数 + 日志 + 审计事件），判决不变。
//
// 现场造法：把 **派生测试库** 的连接池关掉（Close），HandleAsk 的
// CreateInterceptPending 随即拿到 sql: database is closed —— 真实写库失败路径，
// 不注入假 store、不碰现役库 artex（openTestDB 走 internal/testdb 派生的库）。

// rawInputWithSecret 是**合法 JSON 但带明显标记**的入参：日志/审计里出现它的任何
// 片段都等于泄漏原始入参。
const rawInputWithSecret = "{\"command\":\"curl -H 'Authorization: Bearer sk-SD4-DO-NOT-LOG-0123456789' https://example.invalid\"}"

const secretMarker = "sk-SD4-DO-NOT-LOG-0123456789"

// captureLog 把默认 logger 的输出接到 buffer（用例结束复原）。
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// closedTestDB 打开派生测试库再立刻关闭：之后任何写库都返回 sql: database is closed。
func closedTestDB(t *testing.T) *db.DB {
	t.Helper()
	d := openTestDB(t)
	if err := d.Close(); err != nil {
		t.Fatalf("关闭派生测试库失败: %v", err)
	}
	return d
}

// TestHandleAskPersistFailureIsObservable 钉住 SD-4 的核心承诺：pending 写库失败时
// ①计数 +1 ②写出含定位信息且**不含原始入参**的日志 ③审计事件确实被尝试落库
// ④HandleAsk 仍然返回 false（fail-closed，绝不放行、绝不重试）。
func TestHandleAskPersistFailureIsObservable(t *testing.T) {
	ic := &Interceptor{db: closedTestDB(t), pending: newPendingManager()}
	buf := captureLog(t)

	askBase, auditBase := AskPersistFailures(), AuditAppendFailures()
	dec := Decision{Action: "ask", RuleID: 4242, RuleName: "生产变更需审批", Message: "需人工确认"}

	if allowed := ic.HandleAsk(context.Background(), 0, dec, "Bash", []byte(rawInputWithSecret)); allowed {
		t.Fatal("写库失败必须 fail-closed：HandleAsk 应返回 false（未批准 ⇒ deny）")
	}
	if got := AskPersistFailures() - askBase; got != 1 {
		t.Fatalf("审批写库失败计数应 +1，实际 +%d", got)
	}

	out := buf.String()
	for _, want := range []string{
		"审批写库失败",
		"tool=Bash",
		"rule_id=4242",
		"source=rule",
		"input_digest=" + digestInput([]byte(rawInputWithSecret)),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志缺少定位信息 %q；实际日志：%s", want, out)
		}
	}
	// 日志不得含原始入参：既查秘密标记本身，也查它周边最容易连带出现的片段。
	for _, leak := range []string{secretMarker, "Bearer", "curl -H", rawInputWithSecret} {
		if strings.Contains(out, leak) {
			t.Fatalf("日志不得包含原始入参（命中 %q）：%s", leak, out)
		}
	}

	// 审计事件确实被尝试过：闭掉的池让 AppendAuditEvent 也失败，A-05 计数 +1。
	// 这条断言钉住「失败路径单独补了一条审计」，而不是被成功路径的调用顺序跳过。
	if got := AuditAppendFailures() - auditBase; got != 1 {
		t.Fatalf("失败路径应尝试落一条审计事件（A-05 计数 +1），实际 +%d", got)
	}
}

// TestLogPersistFailureIsObservable 钉住 Log（已裁决行）的同类失败面：允许/拒绝的
// 判定结果不受影响，但写不进库必须留痕。
func TestLogPersistFailureIsObservable(t *testing.T) {
	ic := &Interceptor{db: closedTestDB(t), pending: newPendingManager()}
	buf := captureLog(t)

	base, auditBase := DecidedPersistFailures(), AuditAppendFailures()
	dec := Decision{Action: "allow", RuleID: 7, RuleName: "只读放行"}

	// 不 panic、不影响调用方（Log 仍是 best-effort）。
	ic.Log(context.Background(), 0, dec, "Read", []byte(rawInputWithSecret), "allowed")

	if got := DecidedPersistFailures() - base; got != 1 {
		t.Fatalf("判定记录写库失败计数应 +1，实际 +%d", got)
	}
	out := buf.String()
	for _, want := range []string{"判定记录写库失败", "tool=Read", "rule_id=7", "status=allowed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志缺少定位信息 %q；实际日志：%s", want, out)
		}
	}
	for _, leak := range []string{secretMarker, "Bearer", "curl -H"} {
		if strings.Contains(out, leak) {
			t.Fatalf("日志不得包含原始入参（命中 %q）：%s", leak, out)
		}
	}
	// allow 不进审计链是既有口径（量太大），本卡不给 allow 面加链噪音。
	if got := AuditAppendFailures() - auditBase; got != 0 {
		t.Fatalf("allow 档不应新增审计链追加（既有口径），实际 +%d", got)
	}
}

// TestAskPersistFailedAuditEventLands 钉住审计事件本体：事件名 ask_persist_failed
// 走既有 appendAuditEvent 链路落进 audit_events 哈希链，payload 只有 input_digest，
// 不含原始入参。
func TestAskPersistFailedAuditEventLands(t *testing.T) {
	d := openTestDB(t)
	ic := New(d)
	base, err := d.AuditChainTail()
	if err != nil {
		t.Fatalf("读审计链尾失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec("DELETE FROM audit_events WHERE seq > $1", base) })

	ctx := WithTaskContext(context.Background(), "task-sd4", "worker-sd4", "", nil)
	dec := Decision{Action: "ask", RuleName: "[代码常量] 平台工具", Message: "需人工确认"}
	input := []byte(rawInputWithSecret)
	ic.appendAuditEvent(ctx, dec, "Bash", input, "ask_persist_failed")

	var seq int64
	var actor, toolName, action, reason, payload string
	err = d.QueryRow("SELECT seq, actor, tool_name, action, reason, payload FROM audit_events WHERE action = 'ask_persist_failed' ORDER BY seq DESC LIMIT 1").
		Scan(&seq, &actor, &toolName, &action, &reason, &payload)
	if err != nil {
		t.Fatalf("失败路径的审计事件没有落库: %v", err)
	}
	if seq <= base {
		t.Fatalf("审计事件应追加在链尾之后：seq=%d base=%d", seq, base)
	}
	if action != "ask_persist_failed" || toolName != "Bash" || actor != "worker-sd4" {
		t.Fatalf("审计事件字段不对：action=%q tool=%q actor=%q", action, toolName, actor)
	}
	if !strings.Contains(payload, digestInput(input)) {
		t.Fatalf("审计 payload 应含入参 digest（便于与日志对齐），实际：%s", payload)
	}
	for _, leak := range []string{secretMarker, "Bearer", "curl -H"} {
		if strings.Contains(payload, leak) || strings.Contains(reason, leak) {
			t.Fatalf("审计 payload/理由不得含原始入参（命中 %q）：payload=%s reason=%s", leak, payload, reason)
		}
	}
}

// TestHandleAskSuccessPathUnchanged 是回归钉子：写库成功时行为与落库形态完全不变
// （审批按超时策略结案、计数不动、tool_input 仍是原载荷）。
func TestHandleAskSuccessPathUnchanged(t *testing.T) {
	d := openTestDB(t)
	ic := New(d)
	base := AskPersistFailures()

	taskID := "sd4-success-fixture"
	ctx := WithTaskContext(context.Background(), taskID, "worker-sd4", "", nil)
	dec := Decision{
		Action:         "ask",
		RuleName:       "[代码常量] 平台工具",
		Message:        "需人工确认",
		TimeoutEnabled: true,
		TimeoutSeconds: 1,
		TimeoutAction:  "allow",
	}
	if allowed := ic.HandleAsk(ctx, 0, dec, "Bash", []byte("{\"command\":\"pwd\"}")); !allowed {
		t.Fatal("成功路径（1 秒超时按 allow 结案）应返回 true：本卡只加可观测性，不改判决")
	}
	if got := AskPersistFailures() - base; got != 0 {
		t.Fatalf("成功路径不应计入写库失败，实际 +%d", got)
	}

	var status, raw string
	err := d.QueryRow("SELECT status, tool_input::text FROM intercept_pending WHERE task_id = $1 AND tool_name = 'Bash' ORDER BY id DESC LIMIT 1", taskID).
		Scan(&status, &raw)
	if err != nil {
		t.Fatalf("成功路径的 pending 行应已落库: %v", err)
	}
	if status != "timeout" {
		t.Fatalf("按超时策略结案后 status 应为 timeout，实际 %q", status)
	}
	if !strings.Contains(raw, "pwd") {
		t.Fatalf("成功路径的 tool_input 应仍是原载荷，实际 %q", raw)
	}
	t.Cleanup(func() { _, _ = d.Exec("DELETE FROM intercept_pending WHERE task_id = $1", taskID) })
}
