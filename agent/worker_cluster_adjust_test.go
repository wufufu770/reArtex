package agent

import "testing"

// TestWorkerClusterAdjustSelfCheck 钉住 AUTO-19（6.4 D-04 Worker Cluster
// 调整）：五条调整投影完备、缺行自检必红、普通 TOOL_ERROR 不转人工审批。
func TestWorkerClusterAdjustSelfCheck(t *testing.T) {
	if err := WorkerClusterAdjustSelfCheck(); err != nil {
		t.Fatalf("AUTO-19 调整自检应通过: %v", err)
	}
	// 普通工具错误不得默认转人工审批（第 4 条红线）。
	for _, kind := range []WorkerErrorKind{
		ErrToolError,
		ErrTimeout,
		ErrRateLimited,
		ErrModelError,
		ErrUnknown,
	} {
		if WorkerErrorRequiresHumanApproval(kind) {
			t.Fatalf("错误类型 %q 不应默认转人工审批（应走自动恢复/换模型/重试/收尾）", kind)
		}
	}
	// 负面：删掉一条调整行 → 自检必红。
	orig := workerClusterAdjustments
	defer func() { workerClusterAdjustments = orig }()
	workerClusterAdjustments = workerClusterAdjustments[:4]
	if err := WorkerClusterAdjustSelfCheck(); err == nil {
		t.Fatal("调整条款缺行时自检应报错")
	}
}
