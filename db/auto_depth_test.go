package db

import (
	"strings"
	"testing"
)

// TestExecutionDepthSpecsContract 钉住四档规格的精确集合与固定顺序
// （quick→standard→deep→comprehensive，顺序即升级路径）；每档三段业务
// 文本非空，且 Depth 必须过 AUTO-01 的白名单校验（两卡契约互锁）。
func TestExecutionDepthSpecsContract(t *testing.T) {
	specs := ExecutionDepthSpecs()
	if len(specs) != 4 {
		t.Fatalf("深度档数 = %d, want 4", len(specs))
	}
	wantOrder := []string{
		TaskExecutionDepthQuick, TaskExecutionDepthStandard,
		TaskExecutionDepthDeep, TaskExecutionDepthComprehensive,
	}
	for i, s := range specs {
		if s.Depth != wantOrder[i] {
			t.Fatalf("第 %d 档 = %q, want %q（顺序即升级路径，不得乱序）", i, s.Depth, wantOrder[i])
		}
		if !ValidTaskExecutionDepth(s.Depth) {
			t.Fatalf("规格档 %q 不过 AUTO-01 白名单——两卡契约脱钩", s.Depth)
		}
		for field, name := range map[string]string{
			s.ApplyTo: "适用目标", s.MinimumWork: "至少要做什么", s.ExitBars: "收尾标准",
		} {
			if strings.TrimSpace(field) == "" {
				t.Fatalf("档 %q 的「%s」为空——规格缩水", s.Depth, name)
			}
		}
	}
}

// TestExecutionDepthSpecOfLookup 钉住单档查询：四值全可查、与白名单一致；
// 空串/TI-07 废弃值/未知值一律 false 不猜默认。
func TestExecutionDepthSpecOfLookup(t *testing.T) {
	for _, d := range []string{
		TaskExecutionDepthQuick, TaskExecutionDepthStandard,
		TaskExecutionDepthDeep, TaskExecutionDepthComprehensive,
	} {
		if _, ok := ExecutionDepthSpecOf(d); !ok {
			t.Fatalf("合法深度 %q 查不到规格", d)
		}
	}
	for _, bad := range []string{"", "exhaustive", "standard ", "deep\n"} {
		if _, ok := ExecutionDepthSpecOf(bad); ok {
			t.Fatalf("非法深度 %q 查到了规格", bad)
		}
	}
}

// TestComprehensiveNotAbsolute 钉住 comprehensive 语义红线：收尾标准必须
// 携带覆盖矩阵四态与「不得把未测试写成无漏洞」的禁令文本——这是卡面
// 原文，展示面（AUTO-07）与报告面都以此为准，不允许被改写成绝对承诺。
func TestComprehensiveNotAbsolute(t *testing.T) {
	s, ok := ExecutionDepthSpecOf(TaskExecutionDepthComprehensive)
	if !ok {
		t.Fatal("comprehensive 规格缺失")
	}
	for _, phrase := range []string{"tested", "not_applicable", "blocked", "not_tested", "无漏洞"} {
		if !strings.Contains(s.ExitBars, phrase) {
			t.Fatalf("comprehensive 收尾标准缺关键短语 %q： %s", phrase, s.ExitBars)
		}
	}
}
