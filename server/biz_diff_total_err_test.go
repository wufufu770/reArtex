package server

// BIZ-DIFF-TOTAL-ERR-1：差异清单 total / suggest_close 读失败不得伪 0 锁死翻页。

import (
	"os"
	"strings"
	"testing"
)

func TestBizDiffTotalErrorsPropagate(t *testing.T) {
	b, err := os.ReadFile("biz_api.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "统计业务差异总数失败") || !strings.Contains(src, "统计业务差异建议关闭失败") {
		t.Fatal("total / suggest_close 读失败必须 500 上抛")
	}
	dbSrc, err := os.ReadFile("../db/business_graph.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(dbSrc), "if err := rows.Scan(&id, &suggest); err != nil {\n\t\t\tcontinue") {
		t.Fatal("BizDiffSuggestCloseByTask 不得吞掉 Scan 错误")
	}
}
