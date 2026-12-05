package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// loopguard 单测（0.15.34 起步；H-03 0.15.199 补软警告/振荡/volatile 剥离/halt）。
func TestLoopGuardBlocksThirdIdenticalCall(t *testing.T) {
	g := NewLoopGuard()
	input := []byte(`{"command":"curl http://x","flag":1,"ts":123}`) // H-03 后 ts 键被剥离，不再进签名
	v := g.Observe("Bash", input)
	if v.Block {
		t.Fatal("第 1 次不应拦")
	}
	v = g.Observe("Bash", input)
	if v.Block || !v.Warn {
		t.Fatalf("第 2 次应放行+软警告（模型可见性差异登记于 loopguard.go）: %+v", v)
	}
	if !strings.Contains(v.Message, "换策略") {
		t.Fatalf("软警告应给换策略指引: %q", v.Message)
	}
	v = g.Observe("Bash", input)
	if !v.Block {
		t.Fatal("第 3 次相同调用应拦")
	}
	if !strings.Contains(v.Message, "换方法") {
		t.Fatalf("拦截消息应给换策略指引: %q", v.Message)
	}
}

func TestLoopGuardSignatureIsParameterOrderInsensitive(t *testing.T) {
	// 键序不同的等价参数 → 同一签名 → 计数累计（键序变换不构成「换了方法」）。
	g := NewLoopGuard()
	a := []byte(`{"command":"curl http://x","flag":1}`)
	b := []byte(`{"flag":1,"command":"curl http://x"}`)
	g.Observe("Bash", a)
	g.Observe("Bash", b)
	v := g.Observe("Bash", a)
	if !v.Block {
		t.Fatal("键序不同的等价参数应计入同一签名并触发拦截")
	}
}

func TestLoopGuardDifferentCallsNotBlocked(t *testing.T) {
	// 换参数 = 新签名：渗透工作流的正常迭代不受影响。
	g := NewLoopGuard()
	base := []byte(`{"command":"curl http://x?id=1"}`)
	for i := 2; i <= 10; i++ {
		in := []byte(`{"command":"curl http://x?id=` + string(rune('0'+i)) + `"}`)
		_ = base
		if v := g.Observe("Bash", in); v.Block {
			t.Fatalf("不同参数不应被拦（i=%d）", i)
		}
	}
}

func TestLoopGuardEscalatesAfterRepeatedBlocks(t *testing.T) {
	g := NewLoopGuard()
	in := []byte(`{"command":"same"} `)
	in = []byte(`{"command":"same"}`)
	var last LoopVerdict
	for i := 0; i < 6; i++ {
		last = g.Observe("Bash", in)
	}
	if !last.Block {
		t.Fatal("持续重复应持续拦截")
	}
	if !strings.Contains(last.Message, "收尾") {
		t.Fatalf("累计拦截后消息应升级为收尾指引: %q", last.Message)
	}
}

func TestLoopGuardRunnerPassesThroughToInner(t *testing.T) {
	// 未达阈值时透传内层：内层的拒绝结果原样上抛，loopguard 不改写不吞掉。
	inner := &stubHookRunner{blockMsg: "sod deny"}
	r := NewLoopGuardRunner(inner, NewLoopGuard())
	block, msg, _ := r.PreToolUse(t.Context(), "Bash", []byte(`{"command":"a"}`))
	if !block || msg != "sod deny" {
		t.Fatalf("内层拒绝应原样透传（loopguard 未拦）: %v %q", block, msg)
	}
	// 第二次相同调用：loopguard 仍未达 3×，仍透传内层（内层被调两次）。
	block, msg, _ = r.PreToolUse(t.Context(), "Bash", []byte(`{"command":"a"}`))
	if !block || msg != "sod deny" || inner.calls != 2 {
		t.Fatalf("透传应继续到内层（calls=%d）: %v %q", inner.calls, block, msg)
	}
}

func TestLoopGuardRunnerBlocksBeforeInner(t *testing.T) {
	inner := &stubHookRunner{}
	r := NewLoopGuardRunner(inner, NewLoopGuard())
	for i := 0; i < 3; i++ {
		r.PreToolUse(t.Context(), "Bash", []byte(`{"command":"loop"}`))
	}
	block, msg, _ := r.PreToolUse(t.Context(), "Bash", []byte(`{"command":"loop"}`))
	if !block || !strings.Contains(msg, "loopguard") {
		t.Fatalf("阈值达到后应拦且消息来自 loopguard: %v %q", block, msg)
	}
}

// stubHookRunner 是测试桩（记录调用并可返回固定拦截消息）。
type stubHookRunner struct {
	blockMsg string
	calls    int
}

func (s *stubHookRunner) PreToolUse(_ context.Context, _ string, _ []byte) (bool, string, []byte) {
	s.calls++
	if s.blockMsg != "" {
		return true, s.blockMsg, nil
	}
	return false, "", nil
}

func (s *stubHookRunner) PostToolUse(context.Context, string, []byte, []byte, bool) {}

func (s *stubHookRunner) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

// ---- H-03（0.15.199）增量测试 ----

func TestLoopGuardVolatileFieldsSameSignature(t *testing.T) {
	// 卡面验收：参数只差 timestamp/request_id 时仍算同一签名（被拦）。
	g := NewLoopGuard()
	a := []byte(`{"command":"curl http://x","timestamp":1,"request_id":"aaa"} `)
	a = []byte(`{"command":"curl http://x","timestamp":1,"request_id":"aaa"}`)
	b := []byte(`{"command":"curl http://x","timestamp":999,"request_id":"zzz"}`)
	g.Observe("Bash", a)
	g.Observe("Bash", b)
	v := g.Observe("Bash", a)
	if !v.Block {
		t.Fatal("只差 volatile 字段的重复调用应计同一签名并在第 3 次拦截")
	}
	// 实质不同参数不拦（volatile 剥离不吞掉真实差异）。
	g2 := NewLoopGuard()
	g2.Observe("Bash", []byte(`{"command":"curl http://x?id=1","timestamp":1}`))
	g2.Observe("Bash", []byte(`{"command":"curl http://x?id=2","timestamp":1}`))
	if v := g2.Observe("Bash", []byte(`{"command":"curl http://x?id=3","timestamp":1}`)); v.Block {
		t.Fatal("实质不同参数不应被拦")
	}
}

func TestLoopGuardOscillationBlocked(t *testing.T) {
	// 卡面验收：A→B→A→B 振荡序列被拦。骨架算法（周期 2 检出给环内另一签名
	// +1）的实际落点：t3 检出 …A,B,A ⇒ bump B=2；t4 B 自身 +1 ⇒ n=3 立即拦——
	// 比纯同签名计数（t5）早一拍，真实执行的环内调用 A×2+B×1=3 次，第 4 次
	// （t4）未执行即被确定性拒绝。
	g := NewLoopGuard()
	A := []byte(`{"q":"probe-a"}`)
	B := []byte(`{"q":"probe-b"}`)
	for i, in := range [][]byte{A, B, A} {
		if v := g.Observe("Search", in); v.Block {
			t.Fatalf("环内第 %d 次调用不应被拦（阈值未到）: %+v", i+1, v)
		}
	}
	v := g.Observe("Search", B) // t4：环完成，bump 使 B 撞线
	if !v.Block {
		t.Fatalf("振荡环完成时应拦（t4）: %+v", v)
	}
}

func TestLoopGuardAlternationWithNewArgsNotBlocked(t *testing.T) {
	// 0.15.34 的担心场景：两个探测【换参数】交替是正常节奏——不同签名不受
	// 振荡检测影响。
	g := NewLoopGuard()
	for i := 0; i < 6; i++ {
		a := []byte(`{"q":"probe-a","iter":` + fmt.Sprintf("%d", i) + `}`)
		b := []byte(`{"q":"probe-b","iter":` + fmt.Sprintf("%d", i) + `}`)
		if v := g.Observe("Search", a); v.Block {
			t.Fatalf("换参数交替 A 不应被拦（iter=%d）: %+v", i, v)
		}
		if v := g.Observe("Search", b); v.Block {
			t.Fatalf("换参数交替 B 不应被拦（iter=%d）: %+v", i, v)
		}
	}
}

func TestLoopGuardRunnerHaltAtStopAfterEscalation(t *testing.T) {
	// 卡面验收 2：拦满 LoopGuardEscalateAfter ⇒ Stop 边界优雅 halt（prevent=true
	// + 结构化摘要），先于内层；未达阈值不 halt。
	inner := &stubHookRunner{}
	r := NewLoopGuardRunner(inner, NewLoopGuard())
	in := []byte(`{"command":"loop"}`)
	for i := 0; i < LoopGuardEscalateAfter+2; i++ {
		r.PreToolUse(t.Context(), "Bash", in) // 3 次起拦（前 2 次放行/警告），累计 4 次硬拦需 6 次调用
	}
	prevent, blocking, msg := r.Stop(t.Context(), nil)
	if !prevent || len(blocking) != 0 || !strings.Contains(msg, "优雅收尾") {
		t.Fatalf("拦满 %d 次应优雅 halt: prevent=%v blocking=%v msg=%q", LoopGuardEscalateAfter, prevent, blocking, msg)
	}
	// 未达阈值：透传内层（stub 返回不拦）。
	r2 := NewLoopGuardRunner(inner, NewLoopGuard())
	r2.PreToolUse(t.Context(), "Bash", in)
	r2.PreToolUse(t.Context(), "Bash", in)
	if prevent, _, _ := r2.Stop(t.Context(), nil); prevent {
		t.Fatal("未达硬拦上限不应 halt")
	}
}
