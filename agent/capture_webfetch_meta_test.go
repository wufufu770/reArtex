package agent

// WEBFETCH-HEALTH-1：工具结果元信息的纯函数回归（meta 行解析、坏 JSON 容错、
// SoD 文本兜底、未知工具兜底）。

import (
	"encoding/json"
	"testing"
)

func decodeMeta(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("元信息为空，期望一段 JSON")
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("元信息不是合法 JSON: %s (%v)", raw, err)
	}
	return m
}

// TestWebFetchResultMetaParsesMetaLine pins the primary path: the [WF_META]
// trailer is extracted as-is.
func TestWebFetchResultMetaParsesMetaLine(t *testing.T) {
	out := "页面正文\n[WF_META] {\"class\":\"WF_TIMEOUT\",\"status\":0,\"attempts\":1,\"ms\":12,\"bytes\":0,\"truncated\":false}"
	m := decodeMeta(t, webFetchResultMeta("WebFetch", out, true))
	if m["class"] != "WF_TIMEOUT" {
		t.Fatalf("class=%v，期望 WF_TIMEOUT", m["class"])
	}
	if m["attempts"] != float64(1) {
		t.Fatalf("attempts=%v，期望 1", m["attempts"])
	}
}

// TestWebFetchResultMetaBadJSONFallsBack pins tolerance: a malformed meta line
// is treated as absent and the text fallback still produces metadata.
func TestWebFetchResultMetaBadJSONFallsBack(t *testing.T) {
	out := "Error fetching URL [WF_DNS]: boom\n[WF_META] {not-json"
	m := decodeMeta(t, webFetchResultMeta("WebFetch", out, true))
	if m["source"] != "text" {
		t.Fatalf("坏 meta 应走文本兜底，实际 %v", m)
	}
	if m["class"] != "unclassified" {
		t.Fatalf("class=%v，期望 unclassified", m["class"])
	}
}

// TestWebFetchResultMetaSodText pins the SoD fallback: reason_code becomes
// sod_<code>.
func TestWebFetchResultMetaSodText(t *testing.T) {
	out := "[SoD] 拒绝执行：reason_code=out_of_scope\n工具：WebFetch\n判定：目标不在授权范围"
	m := decodeMeta(t, webFetchResultMeta("WebFetch", out, true))
	if m["class"] != "sod_out_of_scope" {
		t.Fatalf("class=%v，期望 sod_out_of_scope", m["class"])
	}
}

// TestWebFetchResultMetaUnknownTool pins the harness fallback bucket.
func TestWebFetchResultMetaUnknownTool(t *testing.T) {
	m := decodeMeta(t, webFetchResultMeta("NoSuchTool", "unknown tool: \"NoSuchTool\"", true))
	if m["class"] != "harness_unknown_tool" {
		t.Fatalf("class=%v，期望 harness_unknown_tool", m["class"])
	}
	if m["tool"] != "NoSuchTool" {
		t.Fatalf("tool=%v，期望保留工具名", m["tool"])
	}
}

// TestWebFetchResultMetaPermissionAndHook pins the remaining fallback buckets.
func TestWebFetchResultMetaPermissionAndHook(t *testing.T) {
	if m := decodeMeta(t, webFetchResultMeta("Bash", "permission denied by policy", true)); m["class"] != "permission_denied" {
		t.Fatalf("class=%v，期望 permission_denied", m["class"])
	}
	if m := decodeMeta(t, webFetchResultMeta("Bash", "hook blocked this call", true)); m["class"] != "hook_blocked" {
		t.Fatalf("class=%v，期望 hook_blocked", m["class"])
	}
}

// TestWebFetchResultMetaSuccessWithoutMetaIsNil pins that healthy results do
// not grow metadata out of nowhere.
func TestWebFetchResultMetaSuccessWithoutMetaIsNil(t *testing.T) {
	if got := webFetchResultMeta("WebFetch", "plain ok body", false); got != nil {
		t.Fatalf("成功且无 meta 行时应为 nil，实际 %s", got)
	}
}
