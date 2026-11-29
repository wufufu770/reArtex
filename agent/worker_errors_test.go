package agent

import (
	"fmt"
	"testing"

	"github.com/Autumn-27/norma/harness"
)

// D-04-W1（0.15.133）：标准错误分类器真值表。
// 纯函数测试——无 IO、无 LLM、无 DB。

// TestClassifyWorkerFailureSevenClasses：验收要求的七类各一例（模型 500、429、
// 超时、工具报错、scope 拒绝、证据不足、未知），Kind/Retryable/Next 与真值表一致。
func TestClassifyWorkerFailureSevenClasses(t *testing.T) {
	cases := []struct {
		name      string
		reason    harness.TerminalReason
		err       error
		timedOut  bool
		wantKind  WorkerErrorKind
		wantRetry bool
		wantNext  string
	}{
		{"模型 500", harness.ReasonModelError, fmt.Errorf("provider error: status 500 upstream"), false,
			ErrModelError, true, NextRetryOtherModel},
		{"瞬时限流 429", harness.ReasonModelError, fmt.Errorf("provider error: status 429 too many requests"), false,
			ErrRateLimited, true, NextRetryOtherModel},
		{"墙钟超时", harness.ReasonTimeout, nil, false,
			ErrTimeout, true, NextRetryCheckpoint},
		{"工具报错（钩子停止）", harness.ReasonHookStopped, nil, false,
			ErrToolError, false, NextFail},
		{"scope 拒绝", harness.ReasonCompleted, fmt.Errorf("资产拦截: %w", ErrWorkerScopeDenied), false,
			ErrScopeDenied, false, NextFail},
		{"证据不足", harness.ReasonCompleted, fmt.Errorf("finding_gate: %w", ErrWorkerEvidenceWeak), false,
			ErrEvidenceWeak, false, NextVerifyQueue},
		{"未知形态", harness.TerminalReason("something_new"), nil, false,
			ErrUnknown, false, NextEscalate},
	}
	for _, tc := range cases {
		got := ClassifyWorkerFailure(tc.reason, tc.err, tc.timedOut)
		if got.Kind != tc.wantKind || got.Retryable != tc.wantRetry || got.Next != tc.wantNext {
			t.Errorf("%s: got {%s %v %s}, want {%s %v %s}",
				tc.name, got.Kind, got.Retryable, got.Next, tc.wantKind, tc.wantRetry, tc.wantNext)
		}
	}
}

// TestClassifyWorkerFailureTerminalReasonMatrix：终端原因全枚举 × 无错误的
// 分类矩阵——任何 Reason 值都不 panic、都落在七类之内。
func TestClassifyWorkerFailureTerminalReasonMatrix(t *testing.T) {
	all := []harness.TerminalReason{
		harness.ReasonCompleted,
		harness.ReasonBlockingLimit,
		harness.ReasonImageError,
		harness.ReasonModelError,
		harness.ReasonAbortedStreaming,
		harness.ReasonAbortedTools,
		harness.ReasonPromptTooLong,
		harness.ReasonStopHookPrevented,
		harness.ReasonHookStopped,
		harness.ReasonMaxTurns,
		harness.ReasonTimeout,
	}
	valid := map[WorkerErrorKind]bool{
		ErrModelError: true, ErrRateLimited: true, ErrTimeout: true,
		ErrToolError: true, ErrScopeDenied: true, ErrEvidenceWeak: true,
		ErrUnknown: true,
	}
	for _, reason := range all {
		got := ClassifyWorkerFailure(reason, nil, false)
		if !valid[got.Kind] {
			t.Errorf("reason %q 落在七类之外: %+v", reason, got)
		}
	}
}

// TestClassifyWorkerFailurePriority：多信号叠加的优先级——SCOPE_DENIED >
// RATE_LIMITED > 超时（卡面明示）；0.15.133 实现顺序与之一致。
func TestClassifyWorkerFailurePriority(t *testing.T) {
	// SCOPE_DENIED > RATE_LIMITED：错误同时携带哨兵与 429 → scope 赢。
	got := ClassifyWorkerFailure(harness.ReasonModelError,
		fmt.Errorf("status 429 then: %w", ErrWorkerScopeDenied), false)
	if got.Kind != ErrScopeDenied {
		t.Fatalf("scope 哨兵应压过 429: %+v", got)
	}
	// RATE_LIMITED > 超时：429 错误 + 显式超时参数 → 限流赢（429 是原因，超时
	// 是伴随）。
	got = ClassifyWorkerFailure(harness.ReasonModelError,
		fmt.Errorf("provider error: status 429"), true)
	if got.Kind != ErrRateLimited || got.Next != NextRetryOtherModel {
		t.Fatalf("429 应压过超时参数: %+v", got)
	}
}

// TestClassifyWorkerFailureModelHardSoft：模型面的硬/软分界——401/402/403/404
// 与 400/形态问题硬失败不重试；5xx/传输/408 软失败换模型。
func TestClassifyWorkerFailureModelHardSoft(t *testing.T) {
	hard := []string{"status 401 unauthorized", "status 402 payment", "status 403 forbidden", "status 404 missing", "status 400 malformed"}
	for _, body := range hard {
		got := ClassifyWorkerFailure(harness.ReasonModelError, fmt.Errorf("provider error: %s", body), false)
		if got.Kind != ErrModelError || got.Retryable || got.Next != NextFail {
			t.Errorf("%q 应为 MODEL_ERROR 硬失败: %+v", body, got)
		}
	}
	soft := []string{"status 500 upstream", "status 503 unavailable", "connection reset", "status 408 timeout"}
	for _, body := range soft {
		got := ClassifyWorkerFailure(harness.ReasonModelError, fmt.Errorf("provider error: %s", body), false)
		if got.Kind != ErrModelError || !got.Retryable || got.Next != NextRetryOtherModel {
			t.Errorf("%q 应为 MODEL_ERROR 软失败换模型: %+v", body, got)
		}
	}
}

// TestClassifyWorkerFailureTimeoutSources：三类超时信号同归 TIMEOUT——显式
// timedOut 参数、ReasonTimeout、ReasonMaxTurns（预算墙的检查点续跑语义相同）。
func TestClassifyWorkerFailureTimeoutSources(t *testing.T) {
	cases := []struct {
		reason   harness.TerminalReason
		timedOut bool
	}{
		{harness.ReasonTimeout, false},
		{harness.ReasonTimeout, true},
		{harness.ReasonCompleted, true}, // 显式参数压过正常完成的 reason
		{harness.ReasonMaxTurns, false},
	}
	for _, tc := range cases {
		got := ClassifyWorkerFailure(tc.reason, nil, tc.timedOut)
		if got.Kind != ErrTimeout || got.Next != NextRetryCheckpoint {
			t.Errorf("reason=%q timedOut=%v 应归 TIMEOUT: %+v", tc.reason, tc.timedOut, got)
		}
	}
}

// TestClassifyWorkerFailureAbortIsNotAutoRetried：用户主动取消不自动重试——
// UNKNOWN/fail，重试决策归用户（对抗：绝不把 aborted 当软失败换模型重跑）。
func TestClassifyWorkerFailureAbortIsNotAutoRetried(t *testing.T) {
	for _, reason := range []harness.TerminalReason{harness.ReasonAbortedStreaming, harness.ReasonAbortedTools} {
		got := ClassifyWorkerFailure(reason, nil, false)
		if got.Kind != ErrUnknown || got.Retryable || got.Next != NextFail {
			t.Errorf("取消 %q 不得自动重试: %+v", reason, got)
		}
	}
}

// TestClassifyWorkerFailureDeterministic：同一输入重算结果一致（卡面「同一任务
// 重算结果一致」的分类器版本）。
func TestClassifyWorkerFailureDeterministic(t *testing.T) {
	a := ClassifyWorkerFailure(harness.ReasonModelError, fmt.Errorf("status 500"), false)
	b := ClassifyWorkerFailure(harness.ReasonModelError, fmt.Errorf("status 500"), false)
	if a != b {
		t.Fatalf("同输入应同输出: %+v vs %+v", a, b)
	}
}
