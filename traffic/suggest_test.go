package traffic

// TF-5 / REPRO-TOKEN-1 纯函数定向测试（无 DB、无 PG）。
// 覆盖：有界 transcript 截断（保留首段证明片段）、只读候选 top-N、歧义 abstain、
// 候选只读零写纪律。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBoundedPreviewKeepsFirstProofSegment(t *testing.T) {
	// 单步 response 预览 ≤2000B，首段证明片段（状态行 + 首段响应体）必须保留。
	body := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("PROOF-FIRST-SEGMENT-", 300)
	preview, cut := BoundedPreview(body, StepResponsePreviewMaxBytes)
	if !cut || len(preview) > StepResponsePreviewMaxBytes {
		t.Fatalf("超限预览应截断且 ≤%dB，实际 %dB cut=%t", StepResponsePreviewMaxBytes, len(preview), cut)
	}
	if !strings.HasPrefix(preview, "HTTP/1.1 200 OK") || !strings.Contains(preview, "PROOF-FIRST-SEGMENT-") {
		t.Fatalf("截断必须保留首段证明片段: %q", preview[:min(160, len(preview))])
	}
	if !strings.Contains(preview, "保留首段证明片段") {
		t.Fatalf("截断标记应可见: %q", preview[len(preview)-80:])
	}

	// 有界总量 22000B：与报告侧同一有界收敛规则逐段追加，绝不超过预算且标注省略。
	budget := TranscriptMaxBytes
	used := 0
	var b strings.Builder
	truncated := false
	for i := 0; i < 40; i++ {
		step, _ := BoundedPreview(strings.Repeat("X", StepResponsePreviewMaxBytes), StepResponsePreviewMaxBytes)
		remaining := budget - used
		if remaining <= 0 {
			truncated = true
			break
		}
		if len(step) > remaining {
			step, _ = BoundedPreview(step, remaining)
			truncated = true
		}
		b.WriteString(step)
		used += len(step)
		if truncated {
			break
		}
	}
	if used > budget || len(b.String()) > budget || !truncated {
		t.Fatalf("总 transcript 应 ≤%dB 并标注截断，实际 used=%d len=%d truncated=%t", budget, used, len(b.String()), truncated)
	}

	// 不切断多字节 UTF-8 字符，且返回长度仍 ≤ 上限。
	cjk := strings.Repeat("证明片段", 1000)
	p, cut := BoundedPreview(cjk, 101)
	if !cut || len(p) > 101 || !utf8.ValidString(p) {
		t.Fatalf("CJK 截断应有效 UTF-8 且 ≤101B，实际 %dB valid=%t", len(p), utf8.ValidString(p))
	}
}

func sampleRepro() json.RawMessage {
	return json.RawMessage(`{"entry_point":"https://example.test/login","steps":[
		{"request":"POST /api/users/42/orders?debug=1 HTTP/1.1\r\nHost: example.test\r\n\r\nid=42","response":"HTTP/1.1 200 OK\r\nX-Proof: idor-confirmed","expected":"200 OK","proves":"越权读取他人订单"},
		{"request":"GET /api/admin/panel HTTP/1.1\r\nHost: example.test","response":"HTTP/1.1 403 Forbidden"}
	]}`)
}

func TestSelectStepSuggestionsTopNAndAbstain(t *testing.T) {
	targets := parseSuggestTargets(sampleRepro())
	if len(targets) != 2 {
		t.Fatalf("应解析出 2 个 HTTP 步骤，得到 %d", len(targets))
	}
	if targets[0].Method != "POST" || targets[0].Path != "/api/users/42/orders" || targets[0].Query != "debug=1" {
		t.Fatalf("步骤 1 解析不符: %+v", targets[0])
	}

	metas := []ExchangeMeta{
		{ID: "ex-1", TS: 100, Host: "example.test", Method: "POST", URL: "https://example.test/api/users/42/orders?debug=1", URLTemplate: "/api/users/42/orders", Status: 200, Path: "/api/users/42/orders"},
		{ID: "ex-2", TS: 200, Host: "example.test", Method: "GET", URL: "https://example.test/api/admin/panel", URLTemplate: "/api/admin/panel", Status: 403, Path: "/api/admin/panel"},
		{ID: "ex-3", TS: 300, Host: "example.test", Method: "POST", URL: "https://example.test/other", Status: 200},
	}
	got := selectStepSuggestions(targets, metas, nil, 5)
	if len(got) != 2 || got[0].ExchangeID != "ex-1" || got[1].ExchangeID != "ex-2" {
		t.Fatalf("应按顺序游标返回 ex-1/ex-2 两条候选，得到 %+v", got)
	}
	// 返回项只允许 {exchange_id, reason, score}，不得夹带正文。
	raw, err := json.Marshal(got[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 3 || fields["exchange_id"] == nil || fields["reason"] == nil || fields["score"] == nil {
		t.Fatalf("候选字段必须仅为 {exchange_id, reason, score}：%s", raw)
	}
	if strings.Contains(string(raw), "idor-confirmed") || strings.Contains(string(raw), "X-Proof") {
		t.Fatalf("候选不得包含正文：%s", raw)
	}

	// 歧义：两条完全同分的强候选 → abstain（nil），不猜测。
	ambiguous := []ExchangeMeta{
		{ID: "tie-a", TS: 100, Host: "example.test", Method: "POST", URL: "https://example.test/api/users/42/orders?debug=1", Status: 200},
		{ID: "tie-b", TS: 101, Host: "example.test", Method: "POST", URL: "https://example.test/api/users/42/orders?debug=1", Status: 200},
	}
	if got := selectStepSuggestions(targets[:1], ambiguous, nil, 5); got != nil {
		t.Fatalf("同分歧义必须 abstain，得到 %+v", got)
	}

	// 弱匹配（仅方法一致）低于阈值 → abstain。
	weak := []ExchangeMeta{
		{ID: "weak", TS: 100, Host: "example.test", Method: "POST", URL: "https://example.test/unrelated", Status: 500},
	}
	if got := selectStepSuggestions(targets[:1], weak, nil, 5); got != nil {
		t.Fatalf("弱匹配必须 abstain，得到 %+v", got)
	}

	// 非 HTTP / 非法 / 缺省 reproduction → abstain，零解析结果。
	for _, bad := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`{invalid`), json.RawMessage(`{"steps":[{"request":"curl https://example.test"}]}`)} {
		if tgts := parseSuggestTargets(bad); len(tgts) != 0 {
			t.Fatalf("非法/非 HTTP reproduction 应 abstain，得到 %+v", tgts)
		}
	}
}

func TestSuggestStepsReadOnlyNoDB(t *testing.T) {
	// nil receiver + 非空候选 → 不触库直接 abstain（纯只读、零写）。
	var tr *Traffic
	got, err := tr.SuggestSteps([]string{"ex-1"}, sampleRepro(), 5)
	if err != nil || got != nil {
		t.Fatalf("无 DB 时应 abstain 且无错误，得到 %+v %v", got, err)
	}
	got, err = tr.SuggestSteps(nil, sampleRepro(), 5)
	if err != nil || got != nil {
		t.Fatalf("空候选时应 abstain，得到 %+v %v", got, err)
	}

	// 源码级零写断言：TF-5 段落不得出现 Exec / Bind / INSERT / UPDATE / DELETE。
	src, err := os.ReadFile("traffic.go")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(src), "// ── REPRO-TOKEN-1 / RC-5")
	if start < 0 {
		t.Fatal("缺少 REPRO-TOKEN-1 / RC-5 段落")
	}
	section := string(src)[start:]
	var code []string
	for _, line := range strings.Split(section, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		code = append(code, line)
	}
	clean := strings.Join(code, "\n")
	for _, forbidden := range []string{".Exec(", "Bind(", "INSERT INTO", "UPDATE ", "DELETE FROM", "finding_traffic_bindings", "finding_gate"} {
		if strings.Contains(clean, forbidden) {
			t.Fatalf("TF-5 只读段落出现写路径/门控符号 %q", forbidden)
		}
	}
}
