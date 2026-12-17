package agent

// OBS-1（0.18.65）闸门计数测试：用既有闸门 API 驱动每个分支，验证动作标签、
// 未知 Code 归 other、判定结果未被埋点改变、并发计数无丢失、快照只读且单调。

import (
	"strings"
	"sync"
	"testing"
)

func gateMetricsMap() map[string]int64 {
	m := make(map[string]int64)
	for _, s := range GateMetricsSnapshot() {
		m[s.Gate+"/"+s.Action] = s.Value
	}
	return m
}

func assertGateDelta(t *testing.T, before, after map[string]int64, gate, action string, want int64) {
	t.Helper()
	key := gate + "/" + action
	got := after[key] - before[key]
	if got != want {
		t.Fatalf("gate metric %s delta = %d, want %d (before=%d after=%d)", key, got, want, before[key], after[key])
	}
}

func TestGateMetricsLoopGuardBranches(t *testing.T) {
	before := gateMetricsMap()
	g := NewLoopGuard()
	in := []byte(`{"command":"probe-same"}`)

	v1 := g.Observe("Bash", in)
	if v1.Block || v1.Warn {
		t.Fatalf("call 1 verdict changed: %+v", v1)
	}
	v2 := g.Observe("Bash", in)
	if v2.Block || !v2.Warn || !strings.Contains(v2.Message, "换策略") {
		t.Fatalf("call 2 verdict changed: %+v", v2)
	}
	v3 := g.Observe("Bash", in)
	if !v3.Block || !strings.Contains(v3.Message, "换方法") {
		t.Fatalf("call 3 verdict changed: %+v", v3)
	}
	v4 := g.Observe("Bash", in)
	v5 := g.Observe("Bash", in)
	if !v4.Block || !v5.Block {
		t.Fatalf("calls 4-5 should block: %+v %+v", v4, v5)
	}
	if g.BlockedCount() != 3 {
		t.Fatalf("blocked count after 5 calls = %d, want 3", g.BlockedCount())
	}
	v6 := g.Observe("Bash", in)
	if !v6.Block || !strings.Contains(v6.Message, "收尾") {
		t.Fatalf("call 6 should escalate: %+v", v6)
	}

	after := gateMetricsMap()
	assertGateDelta(t, before, after, gateLabelLoopGuard, loopActionAllow, 1)
	assertGateDelta(t, before, after, gateLabelLoopGuard, loopActionWarn, 1)
	assertGateDelta(t, before, after, gateLabelLoopGuard, loopActionBlock, 3)
	assertGateDelta(t, before, after, gateLabelLoopGuard, loopActionEscalate, 1)
}

func TestGateMetricsIdleStopBranches(t *testing.T) {
	before := gateMetricsMap()
	s := NewIdleStop()
	read := []byte(`{"file":"/tmp/gate-metrics-demo"}`)

	if block, msg := s.ObserveCall(); block || msg != "" {
		t.Fatalf("fresh ObserveCall verdict changed: %v %q", block, msg)
	}
	// 首读=进展，随后 6 次重复读填满一个空转窗口。
	s.ObserveResult("Read", read, false)
	for i := 0; i < idleStopWindowCalls; i++ {
		s.ObserveResult("Read", read, false)
	}
	if block, msg := s.ObserveCall(); !block || !strings.Contains(msg, "没有产生新进展") {
		t.Fatalf("nudge verdict changed: %v %q", block, msg)
	}
	if s.Frozen() {
		t.Fatal("nudge phase must not freeze")
	}
	for i := 0; i < idleStopWindowCalls; i++ {
		s.ObserveResult("Read", read, false)
	}
	if block, msg := s.ObserveCall(); !block || !strings.Contains(msg, "冻结") {
		t.Fatalf("freeze verdict changed: %v %q", block, msg)
	}
	for i := 0; i < 2; i++ {
		if block, msg := s.ObserveCall(); !block || !strings.Contains(msg, "不再执行新工具调用") {
			t.Fatalf("frozen repeat verdict changed: %v %q", block, msg)
		}
	}

	after := gateMetricsMap()
	assertGateDelta(t, before, after, gateLabelIdleStop, idleActionAllow, 1)
	assertGateDelta(t, before, after, gateLabelIdleStop, idleActionNudge, 1)
	assertGateDelta(t, before, after, gateLabelIdleStop, idleActionFreeze, 1)
	assertGateDelta(t, before, after, gateLabelIdleStop, idleActionFrozenRepeat, 2)
}

func TestGateMetricsFindingGateBranches(t *testing.T) {
	longEvidence := "接口响应返回了管理员手机号与内部配置内容，可稳定复现该信息泄露。"

	// gate_pass
	before := gateMetricsMap()
	res := CheckFindingGate(longEvidence, "OA系统-/api/config-信息泄露", "确认该接口向未授权用户返回敏感配置", "info_disclosure")
	if !res.Pass || res.Code != "" {
		t.Fatalf("gate pass verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionGatePass, 1)

	// evidence_too_short
	before = gateMetricsMap()
	res = CheckFindingGate("太短", "OA系统-/api/config-信息泄露", "确认该接口向未授权用户返回敏感配置", "info_disclosure")
	if res.Pass || res.Code != "evidence_too_short" {
		t.Fatalf("evidence_too_short verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionEvidenceTooShort, 1)

	// self_negation
	before = gateMetricsMap()
	res = CheckFindingGate(longEvidence, "OA系统-/api/config-信息泄露", "这不是漏洞，只是配置差异", "info_disclosure")
	if res.Pass || res.Code != "self_negation" {
		t.Fatalf("self_negation verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionSelfNegation, 1)

	// exploit_not_proven
	probeEvidence := "GET /api/config HTTP/1.1 200 OK response body 中包含硬编码凭据 app_key=DEMO_VALUE"
	before = gateMetricsMap()
	res = CheckFindingGate(probeEvidence, "OA系统-/api/config-硬编码凭据泄露", "配置接口响应中含硬编码凭据", "hardcoded_credential")
	if res.Pass || res.Code != "exploit_not_proven" {
		t.Fatalf("exploit_not_proven verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionExploitNotProven, 1)
}

func TestGateMetricsFindingNameBranches(t *testing.T) {
	before := gateMetricsMap()
	res := CheckFindingName("OA系统-/api/user-越权查询")
	if !res.Pass {
		t.Fatalf("name pass verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionNamePass, 1)

	before = gateMetricsMap()
	res = CheckFindingName("越权查询漏洞")
	if res.Pass || res.Code != "name_invalid" {
		t.Fatalf("name_invalid verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionNameInvalid, 1)
}

func TestGateMetricsFindingAuthorityBranches(t *testing.T) {
	// 非越权类：直接放行 → authority_pass。
	before := gateMetricsMap()
	res := CheckFindingAuthority("sql_injection", "OA系统-/api/query-SQL注入", "执行身份：普通用户 user_b")
	if !res.Pass {
		t.Fatalf("authority non-auth-class verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionAuthorityPass, 1)

	// 越权类 + 已声明执行身份 → authority_pass。
	before = gateMetricsMap()
	res = CheckFindingAuthority("越权", "OA系统-/api/user-越权查询", "执行身份：普通用户 user_b，使用其会话复测")
	if !res.Pass {
		t.Fatalf("authority declared verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionAuthorityPass, 1)

	// 越权类 + 未声明执行身份 → authority_identity_missing。
	before = gateMetricsMap()
	res = CheckFindingAuthority("越权", "OA系统-/api/user-越权查询", "响应返回了另一用户的订单数据，可稳定复现。")
	if res.Pass || res.Code != "authority_identity_missing" {
		t.Fatalf("authority missing verdict changed: %+v", res)
	}
	assertGateDelta(t, before, gateMetricsMap(), gateLabelFinding, findingActionAuthorityIdentityMissing, 1)
}

func TestGateMetricsFindingUnknownCodeFallsBackToOther(t *testing.T) {
	if got := findingGateActionLabel(findingActionGatePass, ""); got != findingActionGatePass {
		t.Fatalf("empty code label = %q, want %q", got, findingActionGatePass)
	}
	if got := findingGateActionLabel(findingActionGatePass, "evidence_too_short"); got != findingActionEvidenceTooShort {
		t.Fatalf("known code label = %q", got)
	}
	if got := findingGateActionLabel(findingActionGatePass, "future_free_text_code"); got != findingActionOther {
		t.Fatalf("unknown code label = %q, want %q", got, findingActionOther)
	}

	before := gateMetricsMap()
	recordFindingGateResult(findingActionGatePass, FindingGateResult{Code: "future_free_text_code"})
	after := gateMetricsMap()
	assertGateDelta(t, before, after, gateLabelFinding, findingActionOther, 1)
	if _, ok := after[gateLabelFinding+"/future_free_text_code"]; ok {
		t.Fatal("unknown code must not appear as a metric label")
	}

	// 白名单之外的动作标签同样兜底归 other。
	before = gateMetricsMap()
	gateCounters.findingByAction("not_a_whitelisted_action").Add(1)
	after = gateMetricsMap()
	assertGateDelta(t, before, after, gateLabelFinding, findingActionOther, 1)
}

func TestGateMetricsDecisionsUnchangedOnRepeatedCalls(t *testing.T) {
	ev := "接口响应返回了管理员手机号与内部配置内容，可稳定复现该信息泄露。"
	summary := "确认该接口向未授权用户返回敏感配置"
	first := CheckFindingGate(ev, "OA系统-/api/config-信息泄露", summary, "info_disclosure")
	second := CheckFindingGate(ev, "OA系统-/api/config-信息泄露", summary, "info_disclosure")
	if first != second {
		t.Fatalf("CheckFindingGate result changed under instrumentation: %+v vs %+v", first, second)
	}

	n1 := CheckFindingName("OA系统-/api/user-越权查询")
	n2 := CheckFindingName("OA系统-/api/user-越权查询")
	if n1 != n2 {
		t.Fatalf("CheckFindingName result changed under instrumentation: %+v vs %+v", n1, n2)
	}

	a1 := CheckFindingAuthority("越权", "OA系统-/api/user-越权查询", "响应返回了另一用户的订单数据，可稳定复现。")
	a2 := CheckFindingAuthority("越权", "OA系统-/api/user-越权查询", "响应返回了另一用户的订单数据，可稳定复现。")
	if a1 != a2 {
		t.Fatalf("CheckFindingAuthority result changed under instrumentation: %+v vs %+v", a1, a2)
	}
}

func TestGateMetricsConcurrentIncrementsNoLoss(t *testing.T) {
	const goroutines = 16
	const iters = 25
	const total = goroutines * iters
	before := gateMetricsMap()
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				guard := NewLoopGuard()
				if v := guard.Observe("Bash", []byte(`{"command":"probe-concurrent"}`)); v.Block || v.Warn {
					t.Errorf("fresh guard verdict changed: %+v", v)
				}
				stop := NewIdleStop()
				if block, msg := stop.ObserveCall(); block || msg != "" {
					t.Errorf("fresh idlestop verdict changed: %v %q", block, msg)
				}
				if res := CheckFindingName("OA系统-/api/user-越权查询"); !res.Pass {
					t.Errorf("name gate verdict changed: %+v", res)
				}
			}
		}()
	}
	wg.Wait()
	after := gateMetricsMap()
	assertGateDelta(t, before, after, gateLabelLoopGuard, loopActionAllow, total)
	assertGateDelta(t, before, after, gateLabelIdleStop, idleActionAllow, total)
	assertGateDelta(t, before, after, gateLabelFinding, findingActionNamePass, total)
}

func TestGateMetricsSnapshotReadOnlyAndMonotonic(t *testing.T) {
	snap1 := GateMetricsSnapshot()
	if len(snap1) != 17 {
		t.Fatalf("snapshot size = %d, want 17", len(snap1))
	}
	allowedGates := map[string]map[string]bool{
		gateLabelLoopGuard: {
			loopActionAllow: true, loopActionWarn: true, loopActionBlock: true, loopActionEscalate: true,
		},
		gateLabelIdleStop: {
			idleActionAllow: true, idleActionNudge: true, idleActionFreeze: true, idleActionFrozenRepeat: true,
		},
		gateLabelFinding: {
			findingActionGatePass: true, findingActionAuthorityPass: true, findingActionNamePass: true,
			findingActionEvidenceTooShort: true, findingActionSelfNegation: true,
			findingActionExploitNotProven: true, findingActionAuthorityIdentityMissing: true,
			findingActionNameInvalid: true, findingActionOther: true,
		},
	}
	seen := map[string]bool{}
	for _, s := range snap1 {
		key := s.Gate + "/" + s.Action
		if seen[key] {
			t.Fatalf("duplicate snapshot key %s", key)
		}
		seen[key] = true
		actions, ok := allowedGates[s.Gate]
		if !ok || !actions[s.Action] {
			t.Fatalf("snapshot label outside whitelist: %q/%q", s.Gate, s.Action)
		}
		if s.Value < 0 {
			t.Fatalf("counter %s negative: %d", key, s.Value)
		}
	}

	// 触发一次放行计数：计数单调不减且至少一项严格增长。
	if v := NewLoopGuard().Observe("Bash", []byte(`{"command":"probe-monotonic"}`)); v.Block || v.Warn {
		t.Fatalf("fresh guard verdict changed: %+v", v)
	}
	snap2 := GateMetricsSnapshot()
	strictlyGreater := false
	vals2 := make(map[string]int64, len(snap2))
	for i, s2 := range snap2 {
		key := s2.Gate + "/" + s2.Action
		vals2[key] = s2.Value
		if s2.Value < snap1[i].Value {
			t.Fatalf("counter %s decreased: %d -> %d", key, snap1[i].Value, s2.Value)
		}
		if s2.Value > snap1[i].Value {
			strictlyGreater = true
		}
	}
	if !strictlyGreater {
		t.Fatal("expected at least one counter to increase after gate call")
	}

	// 快照返回副本：改写快照不污染内部计数。
	for i := range snap2 {
		snap2[i].Gate = "tampered"
		snap2[i].Action = "tampered"
		snap2[i].Value = -999
	}
	snap3 := GateMetricsSnapshot()
	for _, s := range snap3 {
		key := s.Gate + "/" + s.Action
		if s.Gate == "tampered" || s.Action == "tampered" || s.Value < 0 {
			t.Fatalf("snapshot mutation leaked into counters: %+v", s)
		}
		if s.Value < vals2[key] {
			t.Fatalf("counter %s dropped after mutating returned slice: %d < %d", key, s.Value, vals2[key])
		}
	}
}
