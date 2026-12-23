package db

// RETEST-OBS-1（0.18.123）：空 verdict 的固定文案可带诊断后缀，失败分类不变。
// 纯函数用例，不需要数据库；独立新文件，不改既有测试。

import (
	"strings"
	"testing"
)

func TestRetestFailureClassNoVerdictWithSuffix(t *testing.T) {
	for _, errText := range []string{
		FindingRetestNoVerdictReason,
		FindingRetestNoVerdictReason + "｜最后错误: context deadline exceeded",
	} {
		r := &FindingRetest{Status: "failed", Verdict: "", Error: errText}
		code, detail := RetestFailureClass(r)
		if code != "retest_no_verdict" || detail == "" {
			t.Fatalf("err=%q 应归 retest_no_verdict，实际 code=%s detail=%s", errText, code, detail)
		}
	}
	// 其它错误不受影响。
	r := &FindingRetest{Status: "failed", Verdict: "", Error: "模型调用失败"}
	if code, _ := RetestFailureClass(r); code != "retest_execution_failed" {
		t.Fatalf("其它错误应归 retest_execution_failed，实际 %s", code)
	}
	// 前缀判定不得吞掉不同原因。
	r2 := &FindingRetest{Status: "failed", Verdict: "", Error: "执行器拒绝：" + FindingRetestNoVerdictReason}
	if code, _ := RetestFailureClass(r2); code != "retest_execution_failed" {
		t.Fatalf("非前缀形态不得归 no_verdict，实际 %s", code)
	}
	if !strings.HasPrefix(FindingRetestNoVerdictReason, "Agent 未保存复测结论") {
		t.Fatalf("固定文案前缀被改动：%q", FindingRetestNoVerdictReason)
	}
}
