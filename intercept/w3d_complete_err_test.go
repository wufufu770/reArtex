package intercept

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// W3D §6 尾：`_ = CompleteIntercept` 静默丢弃错误 → 显式记录日志（mismatch 单独分类），
// 且不削弱 db.CompleteIntercept 的 fail-closed 语义。
func TestW3DCompleteInterceptMismatchLoggedFailClosed(t *testing.T) {
	d := openTestDB(t)
	t.Cleanup(func() { _ = d.Close() })
	ic := &Interceptor{db: d}

	audit := &db.InterceptAudit{
		RunID:           "run-w3d",
		ToolUseID:       "call-w3d",
		Correlation:     "exact",
		InitialAction:   "ask",
		EffectiveAction: "allow",
		ExecutionStatus: "awaiting_result",
	}
	id, err := d.CreateInterceptPending(0, 0, "w3d-task", "agent", "Bash", []byte(`{"command":"echo hi"}`), "确认执行", audit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })

	buf := captureLog(t)
	ctx, trace := WithTrace(context.Background(), "w3d", nil)
	trace.Start("call-w3d", "Bash", []byte(`{"command":"echo hi"}`))
	// 用不同的 runID 触发 CompleteIntercept 的 mismatch 守卫。
	bad := *audit
	bad.RunID = "different-run"
	ic.bindResult(ctx, id, &bad)
	trace.Complete("call-w3d", "SHOULD-NOT-BE-ATTACHED", false)

	out := buf.String()
	if !strings.Contains(out, "[intercept] CompleteIntercept 完成失败") || !strings.Contains(out, "mismatch") {
		t.Fatalf("CompleteIntercept mismatch 必须显式记日志并分类为 mismatch: %q", out)
	}
	got, err := d.GetInterceptDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Audit == nil || got.Audit.ExecutionStatus != "awaiting_result" || got.Audit.Output != "" {
		t.Fatalf("mismatch 时不得写入运行结果（fail-closed 不得削弱）: %+v", got.Audit)
	}
}

// 取消路径（intercept.go 两处 ctx.Done 分支）同样不得静默丢弃 mismatch。
func TestW3DHandleAskCancelLogsCompleteMismatch(t *testing.T) {
	d := openTestDB(t)
	t.Cleanup(func() { _ = d.Close() })
	ic := &Interceptor{db: d, pending: newPendingManager()}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id='w3d-cancel-task'`) })

	input := []byte(`{"command":"echo hi"}`)
	ctx, trace := WithTrace(context.Background(), "w3d-cancel", nil)
	trace.Start("call-cancel", "Bash", input)
	ctx = WithCall(ctx, "Bash", input)
	ctx = WithTaskContext(ctx, "w3d-cancel-task", "agent", "", nil)
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	buf := captureLog(t)
	if allowed := ic.HandleAsk(canceled, 0, Decision{Action: "ask", RuleID: 0, RuleName: "测试"}, "Bash", input); allowed {
		t.Fatal("工作取消时不得放行")
	}
	out := buf.String()
	if !strings.Contains(out, "[intercept] CompleteIntercept 完成失败") || !strings.Contains(out, "mismatch") {
		t.Fatalf("取消路径的 CompleteIntercept mismatch 必须显式记日志: %q", out)
	}
}
