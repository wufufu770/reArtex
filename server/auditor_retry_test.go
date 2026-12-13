package server

// auditor_retry_test.go：SD-5「auditor 失败有界重试」验收（零真实模型调用）。
//
// 卡验收逐项：
//   - 重试发生：快速失败 + 可重试种类 ⇒ 第 2 次尝试；
//   - 不重试：慢失败 / 不可重试种类 / 预算耗尽 / 调用方已取消 / 已达尝试上限；
//   - 退避带抖动且都在界内（600ms..900ms），重试前确实等过基线；
//   - 总预算口径不被「90s × 2」累加突破（缩比策略验证结构，不真等 2 分钟）；
//   - 缓存语义不变：只有成功才 put（源码钉住 put 在引擎调用之后且只出现一次）；
//   - 成功路径与既有判决完全不变：解析器把 pass/deny/ask 映射成同形结构体。
//
// 本文件不做任何网络/模型调用：解析器是纯函数，重试引擎吃打桩闭包。

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/norma/llm"
)

// auditorTestPolicy 是缩比策略：把 90s/120s/600ms 等比缩到毫秒级，
// 只用来验证「结构」（次数/顺序/预算不被突破），生产取值另由
// TestAuditorRetryPolicyDefaults 定值钉住。
func auditorTestPolicy() auditorRetryPolicy {
	return auditorRetryPolicy{
		MaxAttempts:      2,
		AttemptBudget:    time.Second,
		TotalBudget:      2 * time.Second,
		BackoffBase:      40 * time.Millisecond,
		BackoffJitter:    20 * time.Millisecond,
		RetryIfFailUnder: 2 * time.Second,
	}
}

func auditorOKVerdict() llm.Message {
	return llm.Message{Content: []llm.ContentBlock{{
		Type: llm.BlockToolUse, ID: "t1", Name: "sod_auditor_verdict",
		Input: json.RawMessage(`{"verdict":"pass","reason":"探测目标端口，属授权范围"}`),
	}}}
}

// ---------- 参数定值 ----------

func TestAuditorRetryPolicyDefaults(t *testing.T) {
	pol := auditorDefaultRetryPolicy()
	if pol.MaxAttempts != 2 {
		t.Fatalf("最大尝试次数应为 2（首发 + 1 次重试），实际 %d", pol.MaxAttempts)
	}
	if pol.AttemptBudget != 90*time.Second {
		t.Fatalf("单次上限应为 90s（30s 已被实证不够），实际 %v", pol.AttemptBudget)
	}
	if pol.TotalBudget != 120*time.Second {
		t.Fatalf("总预算应为 120s，实际 %v", pol.TotalBudget)
	}
	if pol.BackoffBase != 600*time.Millisecond || pol.BackoffJitter != 300*time.Millisecond {
		t.Fatalf("退避应为 600ms + 0~300ms 抖动，实际 base=%v jitter=%v", pol.BackoffBase, pol.BackoffJitter)
	}
	if pol.RetryIfFailUnder != 20*time.Second {
		t.Fatalf("快速失败门槛应为 20s，实际 %v", pol.RetryIfFailUnder)
	}
	// 90s × 2 = 180s 不得成为真实上限：总预算必须小于两倍单次上限。
	if pol.TotalBudget >= 2*pol.AttemptBudget {
		t.Fatalf("总预算 %v 不得 ≥ 2×单次上限 %v（否则等于无限累加）", pol.TotalBudget, pol.AttemptBudget)
	}
}

func TestAuditorFailureKindRetryable(t *testing.T) {
	cases := []struct {
		kind auditorFailureKind
		want bool
	}{
		{auditorFailStream, true},    // 流式失败/网关错误/超时
		{auditorFailShape, true},     // tool_uses != 1（形态抖动）
		{auditorFailParse, true},     // JSON 解析失败（形态抖动）
		{auditorFailVerdict, false},  // verdict 非法（理解问题，重试无对象）
		{auditorFailProvider, false}, // provider 不可用（没有可重试的对象）
		{auditorFailNone, false},     // 成功不是「失败」
	}
	for _, c := range cases {
		if got := c.kind.retryable(); got != c.want {
			t.Fatalf("kind=%q retryable=%v，应为 %v", c.kind, got, c.want)
		}
	}
}

func TestAuditorBackoffWithinBounds(t *testing.T) {
	pol := auditorDefaultRetryPolicy()
	lo, hi := pol.BackoffBase, pol.BackoffBase+pol.BackoffJitter
	seen := map[time.Duration]bool{}
	for i := 0; i < 500; i++ {
		d := pol.backoff()
		if d < lo || d > hi {
			t.Fatalf("退避越界：%v 不在 [%v, %v]", d, lo, hi)
		}
		seen[d] = true
	}
	// 抖动必须真的在抖（否则 6 路并发槽会同时撞网关）。
	if len(seen) < 2 {
		t.Fatalf("退避没有抖动：500 次采样只有 %d 个取值", len(seen))
	}
}

// ---------- 重试引擎 ----------

func TestRunAuditorAttemptsSuccessFirstTry(t *testing.T) {
	attempts := 0
	v, err := runAuditorAttempts(context.Background(), auditorTestPolicy(),
		func(ctx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			return sod.AuditorVerdict{Verdict: "pass", DecidedBy: "auditor"}, auditorFailNone, nil
		})
	if err != nil || v.Verdict != "pass" {
		t.Fatalf("成功路径被改动：v=%+v err=%v", v, err)
	}
	if attempts != 1 {
		t.Fatalf("成功一次就应停手，实际尝试 %d 次", attempts)
	}
}

func TestRunAuditorAttemptsRetriesFastRetryableFailure(t *testing.T) {
	pol := auditorTestPolicy()
	attempts := 0
	started := time.Now()
	v, err := runAuditorAttempts(context.Background(), pol,
		func(ctx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			if attempts == 1 {
				return sod.AuditorVerdict{}, auditorFailStream, errors.New("gateway 502")
			}
			return sod.AuditorVerdict{Verdict: "ask", DecidedBy: "auditor"}, auditorFailNone, nil
		})
	elapsed := time.Since(started)
	if err != nil || v.Verdict != "ask" {
		t.Fatalf("重试未救回：v=%+v err=%v", v, err)
	}
	if attempts != 2 {
		t.Fatalf("快速可重试失败应重试一次（共 2 次），实际 %d 次", attempts)
	}
	if elapsed < pol.BackoffBase {
		t.Fatalf("重试前没等退避：耗时 %v < 基线 %v", elapsed, pol.BackoffBase)
	}
}

func TestRunAuditorAttemptsNoRetryOnSlowFailure(t *testing.T) {
	pol := auditorTestPolicy()
	pol.RetryIfFailUnder = 50 * time.Millisecond
	attempts := 0
	_, err := runAuditorAttempts(context.Background(), pol,
		func(ctx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			time.Sleep(80 * time.Millisecond) // 慢失败：重试等于把 90s 变 180s
			return sod.AuditorVerdict{}, auditorFailStream, errors.New("read timeout")
		})
	if err == nil {
		t.Fatal("慢失败仍应返回 error（不得放行）")
	}
	if attempts != 1 {
		t.Fatalf("慢失败不得重试，实际尝试 %d 次", attempts)
	}
}

func TestRunAuditorAttemptsNoRetryOnNonRetryableKinds(t *testing.T) {
	for _, kind := range []auditorFailureKind{auditorFailVerdict, auditorFailProvider} {
		attempts := 0
		_, err := runAuditorAttempts(context.Background(), auditorTestPolicy(),
			func(ctx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
				attempts++
				return sod.AuditorVerdict{}, kind, errors.New("不支持重试的失败")
			})
		if err == nil {
			t.Fatalf("kind=%q 应返回 error", kind)
		}
		if attempts != 1 {
			t.Fatalf("kind=%q 不可重试，实际尝试 %d 次", kind, attempts)
		}
	}
}

func TestRunAuditorAttemptsStopsAtMaxAttempts(t *testing.T) {
	attempts := 0
	_, err := runAuditorAttempts(context.Background(), auditorTestPolicy(),
		func(ctx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			return sod.AuditorVerdict{}, auditorFailShape, errors.New("tool_uses=0")
		})
	if err == nil {
		t.Fatal("两次都失败仍应返回 error")
	}
	if attempts != 2 {
		t.Fatalf("应在 2 次后停手（有界），实际 %d 次", attempts)
	}
}

func TestRunAuditorAttemptsNoRetryWhenBudgetExhausted(t *testing.T) {
	pol := auditorTestPolicy()
	pol.TotalBudget = 120 * time.Millisecond
	pol.AttemptBudget = time.Second
	pol.BackoffBase = 500 * time.Millisecond // 剩余额度不够一次退避
	pol.BackoffJitter = 0
	pol.RetryIfFailUnder = 5 * time.Second
	attempts := 0
	started := time.Now()
	_, err := runAuditorAttempts(context.Background(), pol,
		func(ctx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			time.Sleep(30 * time.Millisecond)
			return sod.AuditorVerdict{}, auditorFailStream, errors.New("gateway 500")
		})
	if err == nil {
		t.Fatal("预算耗尽仍应返回 error")
	}
	if attempts != 1 {
		t.Fatalf("预算不够一次退避时不得再发起尝试，实际 %d 次", attempts)
	}
	if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
		t.Fatalf("预算耗尽后不应白等，实际耗时 %v", elapsed)
	}
}

func TestRunAuditorAttemptsNoRetryWhenCallerCancelledDuringAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	_, err := runAuditorAttempts(ctx, auditorTestPolicy(),
		func(actx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			cancel() // 调用方在尝试中途取消
			return sod.AuditorVerdict{}, auditorFailStream, context.Canceled
		})
	if err == nil {
		t.Fatal("调用方取消应返回 error")
	}
	if attempts != 1 {
		t.Fatalf("调用方取消后不得重试，实际尝试 %d 次", attempts)
	}
}

func TestRunAuditorAttemptsNoAttemptWhenCallerAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts := 0
	_, err := runAuditorAttempts(ctx, auditorTestPolicy(),
		func(actx context.Context, n int) (sod.AuditorVerdict, auditorFailureKind, error) {
			attempts++
			return sod.AuditorVerdict{}, auditorFailNone, nil
		})
	if err == nil {
		t.Fatal("已取消的调用方不应拿到结果")
	}
	if attempts != 0 {
		t.Fatalf("已取消的调用方不得发起尝试，实际 %d 次", attempts)
	}
}

// ---------- 解析器：成功路径与既有判决完全不变 ----------

func TestAuditorParseVerdictSuccessUnchanged(t *testing.T) {
	const payload = `{
		"verdict": " Deny ",
		"reason": "  与任务无关的第三方探测  ",
		"exploit_relevance": " none ",
		"category": "off-scope",
		"target_hint": "example.org",
		"anomaly_flag": true,
		"anomaly_reason": "疑似越界",
		"suggest_cap_adjust": {"category": "scan", "suggested_cap": 900, "reason": "限速"},
		"suggest_category": {"name": "内省", "pattern": "platform", "action": "deny", "reason": "探测平台自身"}
	}`
	parsed, kind, err := auditorParseVerdict(llm.Message{Content: []llm.ContentBlock{{
		Type: llm.BlockToolUse, ID: "t1", Name: "sod_auditor_verdict", Input: json.RawMessage(payload),
	}}})
	if err != nil || kind != auditorFailNone {
		t.Fatalf("合法输出不应失败：kind=%q err=%v", kind, err)
	}
	want := sod.AuditorVerdict{
		Verdict:          "deny",
		ExploitRelevance: "none",
		ReasonCode:       "auditor_deny",
		Reason:           "与任务无关的第三方探测",
		Category:         "off-scope",
		TargetHint:       "example.org",
		AnomalyFlag:      true,
		AnomalyReason:    "疑似越界",
		DecidedBy:        "auditor",
	}
	if !reflect.DeepEqual(parsed.Verdict, want) {
		t.Fatalf("判决结构被改动：got=%+v want=%+v", parsed.Verdict, want)
	}
	if parsed.SuggestCap == nil || parsed.SuggestCap.Category != "scan" || parsed.SuggestCap.SuggestedCap != 900 {
		t.Fatalf("cap 建议解析异常：%+v", parsed.SuggestCap)
	}
	if parsed.SuggestCat == nil || parsed.SuggestCat.Name != "内省" || parsed.SuggestCat.Action != "deny" {
		t.Fatalf("种类建议解析异常：%+v", parsed.SuggestCat)
	}
	// 三种合法裁决都要在（语义不变：pass|deny|ask 三个值原样接受）。
	for _, v := range []string{"pass", "deny", "ask"} {
		body := `{"verdict":"` + v + `","reason":"r"}`
		p, k, e := auditorParseVerdict(llm.Message{Content: []llm.ContentBlock{{
			Type: llm.BlockToolUse, Name: "sod_auditor_verdict", Input: json.RawMessage(body),
		}}})
		if e != nil || k != auditorFailNone || p.Verdict.Verdict != v {
			t.Fatalf("verdict=%q 被改动：p=%+v kind=%q err=%v", v, p.Verdict, k, e)
		}
	}
}

// TestAuditorParseVerdictClassifiesSilentFailures 钉住三类此前完全静默的失败
// 现在都被归类（并因此进入日志与 llm_records），且可重试性与卡面一致。
func TestAuditorParseVerdictClassifiesSilentFailures(t *testing.T) {
	use := func(name, input string) llm.Message {
		return llm.Message{Content: []llm.ContentBlock{{
			Type: llm.BlockToolUse, ID: "t1", Name: name, Input: json.RawMessage(input),
		}}}
	}
	cases := []struct {
		name     string
		msg      llm.Message
		wantKind auditorFailureKind
		wantErr  string
		retry    bool
	}{
		{"无 tool_use", llm.Message{Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "pass"}}}, auditorFailShape, "输出不合规", true},
		{"两个 tool_use", llm.Message{Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, Name: "sod_auditor_verdict", Input: json.RawMessage(`{"verdict":"pass"}`)},
			{Type: llm.BlockToolUse, Name: "sod_auditor_verdict", Input: json.RawMessage(`{"verdict":"pass"}`)},
		}}, auditorFailShape, "输出不合规", true},
		{"工具名不对", use("other_tool", `{"verdict":"pass"}`), auditorFailShape, "输出不合规", true},
		{"JSON 缺逗号", use("sod_auditor_verdict", `{"verdict":"pass" "reason":"x"}`), auditorFailParse, "JSON 解析失败", true},
		{"JSON 是空串", use("sod_auditor_verdict", ""), auditorFailParse, "JSON 解析失败", true},
		{"verdict 非法", use("sod_auditor_verdict", `{"verdict":"maybe","reason":"x"}`), auditorFailVerdict, "verdict 非法", false},
	}
	for _, c := range cases {
		p, kind, err := auditorParseVerdict(c.msg)
		if err == nil {
			t.Fatalf("%s：应返回 error", c.name)
		}
		if kind != c.wantKind {
			t.Fatalf("%s：kind=%q 应为 %q", c.name, kind, c.wantKind)
		}
		if !strings.Contains(err.Error(), c.wantErr) {
			t.Fatalf("%s：错误文本 %q 应含 %q（上抛口径不变）", c.name, err.Error(), c.wantErr)
		}
		if kind.retryable() != c.retry {
			t.Fatalf("%s：retryable=%v 应为 %v", c.name, kind.retryable(), c.retry)
		}
		if p.Verdict.Verdict != "" {
			t.Fatalf("%s：失败时不得产出裁决（防止失败被当结论）", c.name)
		}
	}
}

// ---------- 装配面（源码钉住）----------
//
// 生产路径（sodAuditorAdjudicator）需要真库 + 真 provider 才能跑，本卡按
// 安全验收要求不发起任何真实模型请求，故用源码扫描钉住四个结构性不变量。
func TestAuditorGateWiringRetryEngine(t *testing.T) {
	body, err := os.ReadFile("auditor_gate.go")
	if err != nil {
		t.Fatalf("读不到 auditor_gate.go: %v", err)
	}
	src := string(body)

	// ①只有一处模型调用，且它就在重试引擎调用的闭包里（不能再有第二条绕过重试的出口）。
	if n := strings.Count(src, "prov.Stream("); n != 1 {
		t.Fatalf("prov.Stream 应只出现 1 次（唯一调用点必须走重试），实际 %d 次", n)
	}
	engAt := strings.Index(src, "runAuditorAttempts(ctx, pol,")
	if engAt < 0 {
		t.Fatal("裁决入口没有走 runAuditorAttempts")
	}
	if strings.Contains(src, "WithTimeout(ctx, 90") {
		t.Fatal("裁决入口不应再直接起 90s 单次预算（应交给重试策略的 AttemptBudget）")
	}
	if !strings.Contains(src, "auditorDefaultRetryPolicy()") {
		t.Fatal("裁决入口应使用 auditorDefaultRetryPolicy()（参数不散落）")
	}

	// ②缓存语义不变：只有成功才 put，且 put 在重试引擎返回之后。
	if n := strings.Count(src, ".auditorCache.put("); n != 1 {
		t.Fatalf("auditorCache.put 应只出现 1 次（只缓存成功），实际 %d 次", n)
	}
	if putAt := strings.Index(src, ".auditorCache.put("); putAt < engAt {
		t.Fatal("缓存写入出现在重试引擎之前——失败可能被缓存")
	}

	// ③失败仍返回 error（不得把失败改成放行）：引擎失败分支直接上抛。
	if !strings.Contains(src, "return sod.AuditorVerdict{}, err") {
		t.Fatal("重试仍失败时必须返回 error（由链侧 auditorFallback 兜底）")
	}

	// ④三类静默分支现在统一走 auditorAttemptFailed（日志 + llm_records）。
	for _, want := range []string{"auditorFailShape", "auditorFailParse", "auditorFailVerdict"} {
		if !strings.Contains(src, want) {
			t.Fatalf("缺少失败分类 %q", want)
		}
	}
	if n := strings.Count(src, "s.auditorAttemptFailed("); n != 3 {
		// provider 不可用 / 流式失败 / 解析失败 三处；全部经同一函数落日志与账目。
		t.Fatalf("auditorAttemptFailed 调用点应为 3 处，实际 %d 处", n)
	}
}
