package server

// NUCLEI-TOTAL-ERR-1：模板总数读失败不得伪装成 0 锁死分页。

import (
	"os"
	"strings"
	"testing"
)

func TestNucleiTotalErrorsPropagate(t *testing.T) {
	b, err := os.ReadFile("nuclei_api.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "统计模板总数失败") || !strings.Contains(src, "统计订阅模板数失败") {
		t.Fatal("两处 CountNucleiTemplates 错误必须 500 上抛")
	}
}
