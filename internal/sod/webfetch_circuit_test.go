package sod

// WEBFETCH-HEALTH-1：WebFetch 的网络/目标类失败不喂工具健康熔断；成功、内部
// 故障与其它工具的行为不变。

import "testing"

// wfMetaResult builds a WebFetch result carrying a [WF_META] class.
func wfMetaResult(class string) []byte {
	return []byte("body\n[WF_META] {\"class\":\"" + class + "\",\"status\":0,\"attempts\":1,\"ms\":1,\"bytes\":0,\"truncated\":false}")
}

// TestWebFetchCircuitIgnoresNetworkFailures pins that network/target/scope
// failures do not count toward the circuit.
func TestWebFetchCircuitIgnoresNetworkFailures(t *testing.T) {
	for _, class := range []string{
		"WF_DNS", "WF_CONNECT", "WF_TLS", "WF_PROXY", "WF_PROXY_DENIED",
		"WF_EGRESS_DENY", "WF_TIMEOUT", "WF_CANCELED", "WF_REDIRECT",
		"WF_HTTP_STATUS", "WF_READ",
	} {
		if countsTowardToolCircuit("WebFetch", wfMetaResult(class), true) {
			t.Errorf("%s 是网络/目标事实，不该喂熔断", class)
		}
	}
}

// TestWebFetchCircuitIgnoresHarnessAndGovernance pins the text-level buckets:
// harness failures, permission denial, hook blocks and SoD denials are not
// tool-health failures.
func TestWebFetchCircuitIgnoresHarnessAndGovernance(t *testing.T) {
	cases := map[string]string{
		"harness_unknown_tool": "unknown tool: \"Nope\"",
		"harness_bad_input":    "invalid argument: url",
		"permission_denied":    "permission denied",
		"hook_blocked":         "hook blocked this call",
		"sod_<code>":           "[SoD] 拒绝执行：reason_code=out_of_scope\n工具：WebFetch",
	}
	for want, text := range cases {
		if countsTowardToolCircuit("WebFetch", []byte(text), true) {
			t.Errorf("%s 不该喂熔断（文本：%q）", want, text)
		}
	}
}

// TestWebFetchCircuitCountsInternalFailure pins that a genuine tool-side
// failure still counts (otherwise a broken WebFetch would never trip).
func TestWebFetchCircuitCountsInternalFailure(t *testing.T) {
	if !countsTowardToolCircuit("WebFetch", wfMetaResult("WF_INTERNAL"), true) {
		t.Error("WF_INTERNAL 是工具自身故障，必须计数")
	}
	if !countsTowardToolCircuit("WebFetch", []byte("some unclassified failure"), true) {
		t.Error("无法归类的失败按工具故障处理，必须计数")
	}
}

// TestWebFetchCircuitSuccessCounts pins that a successful call still records a
// healthy outcome (it resets the fail counter).
func TestWebFetchCircuitSuccessCounts(t *testing.T) {
	if !countsTowardToolCircuit("WebFetch", wfMetaResult("ok"), false) {
		t.Error("成功必须计数（清零失败计数）")
	}
}

// TestOtherToolsCircuitUnchanged pins that the WebFetch special case does not
// leak to other tools: an HTTP-ish failure on Bash still counts.
func TestOtherToolsCircuitUnchanged(t *testing.T) {
	for _, name := range []string{"Bash", "curl", "nmap"} {
		if !countsTowardToolCircuit(name, wfMetaResult("WF_HTTP_STATUS"), true) {
			t.Errorf("%s 的行为不该被 WebFetch 的特例改变", name)
		}
	}
	if !countsTowardToolCircuit("Bash", []byte("permission denied"), true) {
		t.Error("其它工具的失败一律计数")
	}
}
