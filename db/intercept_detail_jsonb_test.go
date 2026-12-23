package db

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestInterceptAuditJSONBCleaningPG exercises the settle/complete audit patches
// against a real jsonb column: reason and output carry a NUL plus a literal
// \uD800 text plus surrogate-encoded (invalid UTF-8) bytes. Before cleaning the
// UPDATE died with 22P05 and the approval could never be settled.
func TestInterceptAuditJSONBCleaningPG(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	reason := "人工允许\x00执行 \\uD800 \xed\xa0\x80"
	output := "out\x00put"
	id, err := d.CreateInterceptPending(0, 0, "intercept-jsonb-clean", "worker", "Write",
		[]byte(`{"path":"a\u0000b"}`), "含 NUL 的入参",
		&InterceptAudit{RunID: "run", ToolUseID: "call", Correlation: "exact", InitialAction: "ask", ExecutionStatus: "not_started"})
	if err != nil {
		t.Fatalf("含 NUL 的入参写库失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })

	var toolInput string
	if err := d.QueryRow(`SELECT tool_input::text FROM intercept_pending WHERE id=$1`, id).Scan(&toolInput); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(toolInput, "u0000") || strings.Contains(toolInput, "\x00") {
		t.Fatalf("tool_input 仍含 NUL: %q", toolInput)
	}
	if !strings.Contains(toolInput, "ab") {
		t.Fatalf("NUL 周围的内容丢了: %q", toolInput)
	}

	ok, err := d.ResolveIntercept(id, "allowed", "allow", reason)
	if err != nil || !ok {
		t.Fatalf("含 NUL/代理项的 reason 结案失败: ok=%v err=%v", ok, err)
	}
	if err := d.CompleteIntercept(id, "run", "call", "succeeded", output, false); err != nil {
		t.Fatalf("含 NUL 的 output 写库失败: %v", err)
	}

	got, err := d.GetInterceptDetail(id)
	if err != nil || got == nil || got.Audit == nil {
		t.Fatalf("audit 读回失败（必须仍是对象）: %+v %v", got, err)
	}
	if strings.Contains(got.Audit.DecisionReason, "\x00") {
		t.Fatalf("decision_reason 仍含 NUL: %q", got.Audit.DecisionReason)
	}
	if !strings.Contains(got.Audit.DecisionReason, "人工允许") || !strings.Contains(got.Audit.DecisionReason, "执行") {
		t.Fatalf("decision_reason 内容丢失: %q", got.Audit.DecisionReason)
	}
	if !strings.Contains(got.Audit.DecisionReason, `\uD800`) {
		t.Fatalf("字面 \\uD800 应原样保留: %q", got.Audit.DecisionReason)
	}
	if !strings.Contains(got.Audit.DecisionReason, "\uFFFD") {
		t.Fatalf("代理项编码的非法字节应换成 U+FFFD: %q", got.Audit.DecisionReason)
	}
	if got.Audit.Output != "output" {
		t.Fatalf("output = %q, want %q", got.Audit.Output, "output")
	}
	if got.Audit.EffectiveAction != "allow" || got.Audit.ExecutionStatus != "succeeded" {
		t.Fatalf("audit 结案字段不对: %+v", got.Audit)
	}
	// audit 列本身必须仍是可解析的对象。
	var raw []byte
	if err := d.QueryRow(`SELECT audit FROM intercept_pending WHERE id=$1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("audit 不再是可解析对象: %v (%s)", err, raw)
	}
}

// TestCreateDecidedInterceptJSONBCleaningPG covers the second insert入口 with
// the same NUL-bearing input.
func TestCreateDecidedInterceptJSONBCleaningPG(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	id, err := d.CreateDecidedIntercept(0, 0, "intercept-jsonb-decided", "worker", "Bash",
		[]byte(`{"cmd":"x\u0000y"}`), "allowed", "规则放行", nil)
	if err != nil {
		t.Fatalf("含 NUL 的已决记录写库失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	var stored string
	if err := d.QueryRow(`SELECT tool_input::text FROM intercept_pending WHERE id=$1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "u0000") {
		t.Fatalf("已决记录的 tool_input 仍含 NUL: %s", stored)
	}
}
