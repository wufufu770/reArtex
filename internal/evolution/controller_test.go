package evolution

import (
	"testing"
)

// TestRunLifecycleTransitions 钉住 run 生命周期确定性转迁表（对齐 db 七值）：
// 关键通道在表（no-op selecting→stopped / canary 败 canary→stopped / 晋升通
// 道）；表外转迁拒；终态无出边。
func TestRunLifecycleTransitions(t *testing.T) {
	okPairs := [][2]string{
		{RunQueued, RunRunning}, {RunRunning, RunSelecting},
		{RunSelecting, RunCanary}, {RunSelecting, RunStopped}, {RunSelecting, RunFailed},
		{RunCanary, RunPromoted}, {RunCanary, RunStopped}, {RunCanary, RunFailed},
		{RunQueued, RunFailed},
	}
	for _, p := range okPairs {
		if !ValidRunTransition(p[0], p[1]) {
			t.Fatalf("合法转迁 %s→%s 被拒", p[0], p[1])
		}
	}
	badPairs := [][2]string{
		{RunQueued, RunPromoted}, {RunQueued, RunCanary}, {RunRunning, RunPromoted},
		{RunPromoted, RunRunning}, {RunStopped, RunRunning}, {RunFailed, RunQueued},
		{RunPromoted, RunStopped},
	}
	for _, p := range badPairs {
		if ValidRunTransition(p[0], p[1]) {
			t.Fatalf("表外转迁 %s→%s 应拒（终态无出边/跳段不允许）", p[0], p[1])
		}
	}
	for _, s := range []string{RunPromoted, RunStopped, RunFailed} {
		if !IsTerminalRunStatus(s) {
			t.Fatalf("%s 应是终态", s)
		}
	}
	for _, s := range []string{RunQueued, RunRunning, RunSelecting, RunCanary} {
		if IsTerminalRunStatus(s) {
			t.Fatalf("%s 不应是终态", s)
		}
	}
	if KnownRunStatus("flying") {
		t.Fatalf("越七值状态应不在册")
	}
}

// TestAttemptHistoryViews 钉住 history 语义面：三视图各归其位+全零过滤=全量
// （完整历史不截断）+坏账（缺归属）拒。
func TestAttemptHistoryViews(t *testing.T) {
	aDeploy := SIMAttempt{RunKey: "r1", ProblemKey: "pk-1", DeployState: SIMAttemptDeployed}
	aReject := SIMAttempt{RunKey: "r1", ProblemKey: "pk-1", DeployState: SIMAttemptRejected}
	aRoll := SIMAttempt{RunKey: "r2", ProblemKey: "pk-2", DeployState: SIMAttemptRollback}
	aEval := SIMAttempt{RunKey: "r2", ProblemKey: "pk-2", DeployState: SIMAttemptEvaluated}
	all := []SIMAttempt{aDeploy, aReject, aRoll, aEval}

	if got := AcceptedAttempts(all); len(got) != 1 {
		t.Fatalf("accepted 视图应 1 条: %d", len(got))
	}
	if got := RejectedAttempts(all); len(got) != 1 || got[0].DeployState != SIMAttemptRejected {
		t.Fatalf("rejected 视图应 1 条")
	}
	if got := RolledBackAttempts(all); len(got) != 1 || got[0].ProblemKey != "pk-2" {
		t.Fatalf("rolled-back 视图应 1 条")
	}
	// attempted（全部）视图=全量。
	if got := FilterAttempts(all, AttemptHistoryFilter{}); len(got) != 4 {
		t.Fatalf("attempted 全量视图=4 条（不截断）: %d", len(got))
	}
	// 按 run 过滤。
	if got := FilterAttempts(all, AttemptHistoryFilter{RunKey: "r1"}); len(got) != 2 {
		t.Fatalf("按 run 过滤应 2 条: %d", len(got))
	}
	// 坏账。
	if err := HistoryComplete([]SIMAttempt{{DeployState: SIMAttemptDeployed}}); err == nil {
		t.Fatalf("缺归属坏账应拒")
	}
	if err := HistoryComplete(all); err != nil {
		t.Fatalf("健康历史应完整: %v", err)
	}
}

// TestContextFingerprintStability 钉住上下文指纹：同输入同指纹；五维任一变
// 化指纹变（含 AUTO task profile 维，CRSI-28 Phase-1⑥）；空指纹不算同环境
// （transfer 对照依据）。
func TestContextFingerprintStability(t *testing.T) {
	base := ContextFingerprint("glm:m1", "web", "ts-3", "h0", "depth=standard/topo=single")
	if ContextFingerprint("glm:m1", "web", "ts-3", "h0", "depth=standard/topo=single") != base {
		t.Fatalf("指纹应确定性可重算")
	}
	for _, v := range []struct{ m, t, s, h, p string }{
		{"glm:m2", "web", "ts-3", "h0", "depth=standard/topo=single"},
		{"glm:m1", "api", "ts-3", "h0", "depth=standard/topo=single"},
		{"glm:m1", "web", "ts-4", "h0", "depth=standard/topo=single"},
		{"glm:m1", "web", "ts-3", "h1", "depth=standard/topo=single"},
		{"glm:m1", "web", "ts-3", "h0", "depth=deep/topo=multi"},
	} {
		if ContextFingerprint(v.m, v.t, v.s, v.h, v.p) == base {
			t.Fatalf("维度变化应换指纹: %+v", v)
		}
	}
	if !SameContextFingerprint(base, base) {
		t.Fatalf("同指纹应判定同环境")
	}
	if SameContextFingerprint(base, "") {
		t.Fatalf("空指纹不得算同环境")
	}
	if err := ControllerSelfCheck(); err != nil {
		t.Fatalf("controller 自检: %v", err)
	}
	if err := ContextSelfCheck(); err != nil {
		t.Fatalf("context 自检: %v", err)
	}
	if err := HistorySelfCheck(); err != nil {
		t.Fatalf("history 自检: %v", err)
	}
}
