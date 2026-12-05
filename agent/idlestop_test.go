package agent

// H-04 空转停止测试：进展分类、窗口→nudge→冻结的状态机、失败不计进展、
// 状态变更复位、runner 注入通道。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func readSame(n int) []byte { return []byte(`{"file":"/etc/hosts","n":` + string(rune('0'+n)) + `}`) }

func TestIdleStopNudgesThenFreezes(t *testing.T) {
	s := NewIdleStop()
	// 重复读同一文件：第 1 次新键=进展，其后每次重复推进窗口（满窗=6 次重复）。
	s.ObserveResult("Read", []byte(`{"file":"/etc/hosts"}`), false)
	for i := 0; i < idleStopWindowCalls; i++ {
		s.ObserveResult("Read", []byte(`{"file":"/etc/hosts"}`), false)
	}
	// 窗口满 ⇒ 下一次调用前注入 nudge（grace 轮）。
	block, msg := s.ObserveCall()
	if !block || !strings.Contains(msg, "没有产生新进展") {
		t.Fatalf("空转窗口满应注入 nudge: %v %q", block, msg)
	}
	if s.Frozen() {
		t.Fatal("nudge 轮不应冻结")
	}
	// grace 轮仍空转：再攒满一个窗口 ⇒ 冻结。
	for i := 0; i < idleStopWindowCalls; i++ {
		s.ObserveResult("Read", []byte(`{"file":"/etc/hosts"}`), false)
	}
	block, msg = s.ObserveCall()
	if !block || !strings.Contains(msg, "冻结") {
		t.Fatalf("第二窗口空转应冻结: %v %q", block, msg)
	}
	// 冻结后所有调用全拒（确定性）。
	for i := 0; i < 3; i++ {
		if block, msg := s.ObserveCall(); !block || !strings.Contains(msg, "不再执行新工具调用") {
			t.Fatalf("冻结后应持续拒绝: %v %q", block, msg)
		}
	}
}

func TestIdleStopProgressResets(t *testing.T) {
	s := NewIdleStop()
	// 攒 5 次零进展，一次成功写回（状态变更）⇒ 复位。
	for i := 0; i < idleStopWindowCalls-1; i++ {
		s.ObserveResult("Read", []byte(`{"file":"/a"}`), false)
	}
	s.ObserveResult("report_finding", []byte(`{"title":"x"}`), false)
	if block, _ := s.ObserveCall(); block {
		t.Fatal("状态变更应复位窗口，不 nudge")
	}
	// 新文件读也是进展；失败调用既不算进展也不推进窗口。
	s.ObserveResult("Read", []byte(`{"file":"/b"}`), false)
	s.ObserveResult("Bash", []byte(`{"command":"failing"}`), true)
	s.ObserveResult("Bash", []byte(`{"command":"failing"}`), true)
	if block, _ := s.ObserveCall(); block {
		t.Fatal("失败调用不应推进空转窗口")
	}
}

func TestIdleStopNewSearchHitsAreProgress(t *testing.T) {
	s := NewIdleStop()
	// 检索类：新签名=进展，同签名重复=零进展。
	s.ObserveResult("Grep", []byte(`{"pattern":"a"}`), false)
	for i := 0; i < idleStopWindowCalls; i++ {
		s.ObserveResult("Grep", []byte(`{"pattern":"a"}`), false)
	}
	if block, msg := s.ObserveCall(); !block || !strings.Contains(msg, "没有产生新进展") {
		t.Fatalf("重复检索攒满窗口应 nudge: %v %q", block, msg)
	}
	// 换签名检索=进展 ⇒ 复位。
	s.ObserveResult("Grep", []byte(`{"pattern":"b"}`), false)
	if block, _ := s.ObserveCall(); block {
		t.Fatal("新检索签名应复位窗口")
	}
}

func TestIdleStopVolatileOnlyDiffIsNotProgress(t *testing.T) {
	// 只差 timestamp 的重复调用不算新进展（loopSignature 的 volatile 剥离复用）。
	s := NewIdleStop()
	s.ObserveResult("Bash", []byte(`{"command":"c","timestamp":1}`), false)
	for i := 0; i < idleStopWindowCalls; i++ {
		s.ObserveResult("Bash", []byte(`{"command":"c","timestamp":`+string(rune('0'+i))+`}`), false)
	}
	if block, _ := s.ObserveCall(); !block {
		t.Fatal("只差 timestamp 的重复调用应计零进展并触发 nudge")
	}
}

func TestIdleStopRunnerWiring(t *testing.T) {
	inner := &stubHookRunner{}
	r := NewIdleStopRunner(inner, NewIdleStop())
	// 未空转：透传内层。
	if block, _ := r.Stop_.ObserveCall(); block {
		t.Fatal("空状态机不应拦")
	}
	// 攒满窗口（首读=进展 + 6 次重复）⇒ runner 在 PreToolUse 拦（内层不被调）。
	for i := 0; i < idleStopWindowCalls+1; i++ {
		r.PostToolUse(t.Context(), "Read", []byte(`{"file":"/same"}`), nil, false)
	}
	block, msg, _ := r.PreToolUse(t.Context(), "Read", []byte(`{"file":"/same"}`))
	if !block || !strings.Contains(msg, "没有产生新进展") || inner.calls != 0 {
		t.Fatalf("runner 应在 PreToolUse 注入 nudge（内层 calls=%d）: %v %q", inner.calls, block, msg)
	}
}

func TestIdleStopRunnerNilPassthrough(t *testing.T) {
	inner := &stubHookRunner{}
	r := NewIdleStopRunner(inner, nil)
	if block, _, _ := r.PreToolUse(t.Context(), "Read", nil); block {
		t.Fatal("nil 状态机应纯透传")
	}
	r.PostToolUse(t.Context(), "Read", nil, nil, false)
	if prevent, _, _ := r.Stop(t.Context(), []llm.Message{}); prevent {
		t.Fatal("nil 状态机 Stop 应透传")
	}
}
